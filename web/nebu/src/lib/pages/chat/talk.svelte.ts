import { failure } from '#lib/api/gateway.js';
import { base64Of, bytesOf, floats, loudness, Microphone, PcmPlayer } from '#lib/audio/pcm.js';
import { formatLoadProgress, tinyasr, TINYASR_SAMPLE_RATE, type TinyAsrStream } from '#lib/audio/tinyasr.js';

// The rate a server-transcribed call's audio crosses at, both ways, and how much of the microphone one event carries
const rate = 24_000;
const frameMs = 100;
const localFrameMs = 40;

// Names the events that cut an answer back, so a refusal of one is known for what it is
const cutEvent = 'cut';

export type CallPhase = 'connecting' | 'listening' | 'hearing' | 'thinking' | 'speaking';

export const phaseLabel: Record<CallPhase, string> = {
	connecting: 'Connecting',
	listening: 'Listening',
	hearing: 'Listening',
	thinking: 'Thinking',
	speaking: 'Speaking'
};

export type CallToolEvent = {
	id: string;
	name: string;
	arguments: string;
	status: 'running' | 'approval_required' | 'completed' | 'denied' | 'failed';
	result?: string;
	error?: string;
	tookMs?: number;
};

export type CallArtifact = {
	streamId: string;
	channel: string;
	mimeType: string;
	name?: string;
	url?: string;
	data?: string;
	encoding?: string;
	meta?: Record<string, unknown>;
};

export type CallMetrics = {
	unit_ms?: number;
	pending_units?: number;
	ttfb_ms?: number;
	[key: string]: number | string | undefined;
};

export type CallSetup = {
	model: string;
	// Each empty for the gateway's own pick: the voice answers are spoken in, the route that speaks them, the route
	// that writes out what is said, and what the model is told before the conversation
	voice: string;
	speak: string;
	listen: string;
	// Optional WebSocket subprotocols negotiated with native realtime routes; defaults to ['realtime']
	subprotocols?: string[];
	// Whether spoken audio output is enabled (true by default; false asks for text-only replies)
	spoken?: boolean;
	// When true, sends camera/screen frames using framed binary WebSocket messages ([uint16 headerLen][JSON][bytes])
	binaryFrames?: boolean;
	// Frame rate and resolution bounds for live camera / screen-share streaming
	videoFps?: number;
	maxVideoDim?: number;
	videoQuality?: number;
	// When true, transcribes microphone speech locally in the browser with tinyasr instead of sending audio to the server
	browserListen?: boolean;
	// Language code or 'auto' for browser tinyasr transcription
	language?: string;
	instructions: string;
	// What was said before the call, so the model carries on from it
	history: { role: 'user' | 'assistant'; text: string }[];
	// When true, instructs the gateway to keep no trace or log for this call
	ghost?: boolean;
};

// What a call tells the page it is part of
export type CallHooks = {
	// What the person was heard to say
	heard: (text: string) => void;
	// The words of the answer being spoken so far, by the item they belong to
	words: (item: string, text: string) => void;
	// An answer as it stands once it ended, said again when it is cut back to what was heard of it
	settled: (item: string, text: string) => void;
	// Non-text artifact emitted via universal output_stream.* events
	artifact?: (artifact: CallArtifact) => void;
	// Live non-blocking tool event emitted by a realtime runtime
	toolEvent?: (ev: CallToolEvent) => void;
	failed: (message: string) => void;
	ended: () => void;
};

type Event = {
	type: string;
	delta?: string;
	transcript?: string;
	item_id?: string;
	item?: { id: string; content?: { transcript?: string; text?: string }[] };
	error?: { message?: string; code?: string; event_id?: string };
	response?: { status?: string; status_details?: { reason?: string; error?: { message?: string } } };
	// Universal stream & tool fields
	stream_id?: string;
	channel?: string;
	mime_type?: string;
	encoding?: string;
	data?: string;
	uri?: string;
	name?: string;
	meta?: Record<string, unknown>;
	call_id?: string;
	arguments?: string | Record<string, unknown>;
	result?: string | Record<string, unknown>;
	failed?: boolean;
	took_ms?: number;
	metrics?: CallMetrics;
	unit_ms?: number;
	pending_units?: number;
	ttfb_ms?: number;
};

function resolveArtifactUri(uri: string): string {
	if (uri.startsWith('nebu-blob://')) {
		const id = uri.slice('nebu-blob://'.length).replace(/^\/+/, '');
		return `/v1/blobs/${encodeURIComponent(id)}`;
	}
	return uri;
}

function stringifyPayload(v: unknown): string {
	if (v === undefined || v === null) return '';
	if (typeof v === 'string') return v;
	try {
		return JSON.stringify(v);
	} catch {
		return String(v);
	}
}

const textEncoder = new TextEncoder();
const textDecoder = new TextDecoder();

// Encodes a universal binary stream frame: [2-byte BE headerLen][UTF-8 JSON header][raw payload bytes].
export function encodeStreamFrame(header: Record<string, unknown>, payload: Uint8Array): ArrayBuffer {
	const headBytes = textEncoder.encode(JSON.stringify(header));
	if (headBytes.length > 0xffff) throw new Error('binary stream header exceeds 65535 bytes');
	const out = new Uint8Array(2 + headBytes.length + payload.byteLength);
	const view = new DataView(out.buffer);
	view.setUint16(0, headBytes.length, false);
	out.set(headBytes, 2);
	out.set(payload, 2 + headBytes.length);
	return out.buffer;
}

// Decodes a universal binary stream frame ([2-byte BE headerLen][UTF-8 JSON header][raw payload bytes]).
export function decodeStreamFrame(buf: ArrayBuffer): { header: Event; payload: Uint8Array } | null {
	if (buf.byteLength < 4) return null;
	const view = new DataView(buf);
	const headLen = view.getUint16(0, false);
	if (headLen === 0 || 2 + headLen > buf.byteLength) return null;
	try {
		const rawHead = textDecoder.decode(new Uint8Array(buf, 2, headLen));
		const parsed = JSON.parse(rawHead) as Event;
		if (!parsed || typeof parsed.type !== 'string') return null;
		return { header: parsed, payload: new Uint8Array(buf, 2 + headLen) };
	} catch {
		return null;
	}
}

function concatBytes(chunks: Uint8Array[]): Uint8Array {
	const total = chunks.reduce((n, c) => n + c.byteLength, 0);
	const out = new Uint8Array(total);
	let offset = 0;
	for (const c of chunks) {
		out.set(c, offset);
		offset += c.byteLength;
	}
	return out;
}

// A spoken and omnimodal conversation with a model over the gateway's realtime path: browser tinyasr or server/native
// audio in, optional camera/screen video frames in, spoken answers, artifacts, and live tool calls out
export class Call {
	on = $state(false);
	phase = $state<CallPhase>('connecting');
	muted = $state(false);
	spoken = $state(true);
	cameraOn = $state(false);
	screenOn = $state(false);
	videoStream = $state<MediaStream | null>(null);
	metrics = $state<CallMetrics | null>(null);
	toolCalls = $state<CallToolEvent[]>([]);
	loadingNote = $state('');
	liveTranscript = $state('');
	// How loud whoever is making sound is, from nothing to one
	level = $state(0);
	seconds = $state(0);
	#ws: WebSocket | undefined;
	#ctx: AudioContext | undefined;
	#mic = new Microphone();
	#asr: TinyAsrStream | undefined;
	#abort: AbortController | undefined;
	#player: PcmPlayer | undefined;
	#hooks: CallHooks | undefined;
	// The answer being spoken: its item, its words so far, whether the model is still making it
	#item = '';
	#words = '';
	#answering = false;
	// The item whose words are being fetched again after it was cut short, and how many seconds of the answer's audio
	// have arrived
	#cut = '';
	#cutWords = '';
	#arrived = 0;
	#voice = 0;
	#timer: ReturnType<typeof setInterval> | undefined;
	#frame = 0;
	#wasMuted = false;
	// Live video (camera or screen) capture state
	#videoChannel: 'camera' | 'screen' | '' = '';
	#videoEl: HTMLVideoElement | undefined;
	#videoCanvas: HTMLCanvasElement | undefined;
	#videoTimer: ReturnType<typeof setInterval> | undefined;
	#videoFps = 1;
	#maxVideoDim = 768;
	#videoQuality = 0.78;
	#binaryFrames = false;
	// Incremental buffers for text and binary output_stream.delta chunks
	#streams = new Map<string, { channel: string; mimeType: string; encoding: string; name?: string; chunks: string[]; binChunks: Uint8Array[]; meta?: Record<string, unknown> }>();

	async start(setup: CallSetup, hooks: CallHooks): Promise<void> {
		if (this.on) return;
		this.on = true;
		this.phase = 'connecting';
		this.muted = false;
		this.spoken = setup.spoken !== false;
		this.cameraOn = false;
		this.screenOn = false;
		this.videoStream = null;
		this.metrics = null;
		this.toolCalls = [];
		this.loadingNote = '';
		this.liveTranscript = '';
		this.seconds = 0;
		this.#videoFps = setup.videoFps && setup.videoFps > 0 ? setup.videoFps : 1;
		this.#maxVideoDim = setup.maxVideoDim && setup.maxVideoDim > 0 ? setup.maxVideoDim : 768;
		this.#videoQuality = setup.videoQuality && setup.videoQuality > 0 ? setup.videoQuality : 0.78;
		this.#binaryFrames = setup.binaryFrames === true;
		this.#streams.clear();
		this.#hooks = hooks;
		const abort = new AbortController();
		this.#abort = abort;
		try {
			// The context is made inside the press that started the call, which is when a browser lets one sound
			if (setup.browserListen) {
				this.#ctx = new AudioContext({ latencyHint: 'interactive' });
			} else {
				try {
					this.#ctx = new AudioContext({ sampleRate: rate, latencyHint: 'interactive' });
				} catch {
					this.#ctx = new AudioContext({ latencyHint: 'interactive' });
				}
			}
			const params = new URLSearchParams({ model: setup.model });
			if (setup.ghost) params.set('ghost', '1');
			const path = `/v1/realtime?${params.toString()}`;
			// A socket that fails to open says nothing of why, so the path is asked plainly first: it answers that it
			// wants a socket when all is well, and with the reason when it is not
			const probe = await fetch(path, { credentials: 'same-origin', signal: abort.signal, headers: setup.ghost ? { 'X-Nebu-Ghost': '1' } : undefined });
			if (probe.status !== 426) throw await failure(probe, '', setup.ghost);
			if (abort.signal.aborted) throw new DOMException('Aborted', 'AbortError');
			if (setup.browserListen) {
				await this.#mic.openFloat(this.#ctx, TINYASR_SAMPLE_RATE, localFrameMs, (frame) => this.#sendLocal(frame));
				if (abort.signal.aborted) throw new DOMException('Aborted', 'AbortError');
				this.#asr = await tinyasr.openStream(
					{
						language: setup.language,
						ghost: setup.ghost,
						signal: abort.signal,
						onProgress: (p) => {
							if (this.on && !abort.signal.aborted) this.loadingNote = formatLoadProgress(p);
						}
					},
					{
						speechStart: () => {
							if (!this.on || this.muted) return;
							this.#silence();
							this.phase = 'hearing';
						},
						partial: (text) => {
							if (!this.on) return;
							this.liveTranscript = text;
							if (!text && this.phase === 'hearing' && !this.#answering) this.#rest();
						},
						turn: (text) => {
							if (!this.on) return;
							this.liveTranscript = '';
							this.#silence();
							this.#hooks?.heard(text);
							this.#event({ type: 'conversation.item.create', item: { type: 'message', role: 'user', content: [{ type: 'input_text', text }] } });
							this.#event({ type: 'response.create' });
							this.phase = 'thinking';
						},
						error: (message) => {
							if (this.on) this.#hooks?.failed(`Transcription failed: ${message}`);
						}
					}
				);
				this.loadingNote = '';
				if (abort.signal.aborted) throw new DOMException('Aborted', 'AbortError');
			} else {
				await this.#mic.open(this.#ctx, rate, frameMs, (frame) => this.#send(frame));
				if (abort.signal.aborted) throw new DOMException('Aborted', 'AbortError');
			}
			if (this.#ctx.state === 'suspended') await this.#ctx.resume();
			this.#player = new PcmPlayer(this.#ctx);
			await this.#open(path, setup);
		} catch (err) {
			this.#close();
			throw err;
		}
		this.phase = 'listening';
		this.#timer = setInterval(() => this.seconds++, 1000);
		const meter = () => {
			this.level = Math.max(this.#player?.level ?? 0, this.#voice);
			this.#voice *= 0.85;
			this.#frame = requestAnimationFrame(meter);
		};
		this.#frame = requestAnimationFrame(meter);
	}

	#open(path: string, setup: CallSetup): Promise<void> {
		return new Promise((opened, refused) => {
			const subprotocols = setup.subprotocols?.length ? setup.subprotocols : ['realtime'];
			const ws = new WebSocket(`${location.protocol === 'https:' ? 'wss' : 'ws'}://${location.host}${path}`, subprotocols);
			ws.binaryType = 'arraybuffer';
			this.#ws = ws;
			let live = false;
			ws.onopen = () => {
				live = true;
				const input = setup.browserListen ? { turn_detection: null } : setup.listen ? { transcription: { model: setup.listen } } : {};
				const output: Record<string, string> = {};
				if (setup.voice) output['voice'] = setup.voice;
				if (setup.speak) output['model'] = setup.speak;
				const session: Record<string, unknown> = {
					instructions: setup.instructions || undefined,
					output_modalities: this.spoken ? ['audio'] : ['text'],
					audio: { input, output }
				};
				this.#event({ type: 'session.update', session });
				for (const turn of setup.history) {
					this.#event({ type: 'conversation.item.create', item: { type: 'message', role: turn.role, content: [{ type: turn.role === 'user' ? 'input_text' : 'output_text', text: turn.text }] } });
				}
				opened();
			};
			ws.onmessage = (e) => {
				if (typeof e.data === 'string') {
					this.#take(JSON.parse(e.data) as Event);
				} else if (e.data instanceof ArrayBuffer) {
					this.#takeBinary(e.data);
				} else if (e.data instanceof Blob) {
					void e.data.arrayBuffer().then((ab) => this.#takeBinary(ab));
				}
			};
			ws.onerror = () => {
				if (!live) refused(new Error('could not start the call. The gateway may have reached its concurrent call limit.'));
			};
			ws.onclose = (e) => {
				if (!live || !this.on) return;
				if (e.code !== 1000) this.#hooks?.failed(e.code === 1012 ? 'The gateway restarted and the call ended' : e.reason ? `The call ended: ${e.reason}` : 'The call was cut off');
				this.end();
			};
		});
	}

	#event(event: Record<string, unknown>): void {
		if (this.#ws?.readyState === WebSocket.OPEN) this.#ws.send(JSON.stringify(event));
	}

	// Switches between spoken audio replies and text-only replies mid-call
	setSpoken(on: boolean): void {
		this.spoken = on;
		if (!on) this.#player?.flush();
		this.#event({ type: 'session.update', session: { output_modalities: on ? ['audio'] : ['text'] } });
	}

	// Generic outbound stream event for future modalities (sensors, telemetry, MIDI, spatial data, etc.)
	sendStreamEvent(channel: string, mimeType: string, data: string, encoding: 'base64' | 'utf8' | 'json' | 'uri' = 'utf8', meta?: Record<string, unknown>): void {
		if (!this.on) return;
		this.#event({
			type: 'input_stream.append',
			channel,
			mime_type: mimeType,
			encoding,
			timestamp_ms: Date.now(),
			data,
			meta
		});
	}

	// Zero-base64 framed binary stream event ([2-byte BE headerLen][JSON header][raw payload bytes])
	sendBinaryStream(channel: string, mimeType: string, payload: Uint8Array, meta?: Record<string, unknown>): void {
		if (!this.on || this.#ws?.readyState !== WebSocket.OPEN) return;
		const frame = encodeStreamFrame(
			{
				type: 'input_stream.append',
				channel,
				mime_type: mimeType,
				encoding: 'binary',
				timestamp_ms: Date.now(),
				meta
			},
			payload
		);
		this.#ws.send(frame);
	}

	// Approves or denies a pending tool call requested by a realtime runtime
	approveTool(callId: string, approved: boolean): void {
		this.#event({ type: 'tool_call.approval', call_id: callId, approved });
		this.toolCalls = this.toolCalls.map((tc) => (tc.id === callId ? { ...tc, status: approved ? 'running' : 'denied' } : tc));
	}

	async toggleCamera(): Promise<void> {
		if (!this.on) return;
		if (this.cameraOn) {
			this.#stopVideo();
			return;
		}
		this.#stopVideo();
		if (!navigator.mediaDevices?.getUserMedia) throw new Error('Camera access requires HTTPS or localhost');
		const stream = await navigator.mediaDevices.getUserMedia({ video: { facingMode: 'user' }, audio: false });
		await this.#startVideo('camera', stream);
	}

	async toggleScreen(): Promise<void> {
		if (!this.on) return;
		if (this.screenOn) {
			this.#stopVideo();
			return;
		}
		this.#stopVideo();
		if (!navigator.mediaDevices?.getDisplayMedia) throw new Error('Screen sharing is unavailable in this browser');
		const stream = await navigator.mediaDevices.getDisplayMedia({ video: true, audio: false });
		await this.#startVideo('screen', stream);
	}

	async #startVideo(channel: 'camera' | 'screen', stream: MediaStream): Promise<void> {
		const video = document.createElement('video');
		video.muted = true;
		video.playsInline = true;
		video.srcObject = stream;
		const track = stream.getVideoTracks()[0];
		if (track) {
			track.addEventListener('ended', () => {
				if (this.videoStream === stream) this.#stopVideo();
			});
		}
		try {
			await video.play();
		} catch {
			// Some browsers require waiting for loadedmetadata before play resolves
		}
		if (!this.on) {
			stream.getTracks().forEach((t) => t.stop());
			return;
		}
		this.#videoChannel = channel;
		this.#videoEl = video;
		this.#videoCanvas = document.createElement('canvas');
		this.videoStream = stream;
		this.cameraOn = channel === 'camera';
		this.screenOn = channel === 'screen';
		this.#event({ type: 'input_stream.start', channel, mime_type: 'image/jpeg', fps: this.#videoFps });
		const grab = () => this.#captureVideoFrame();
		grab();
		this.#videoTimer = setInterval(grab, Math.max(100, Math.round(1000 / this.#videoFps)));
	}

	#captureVideoFrame(): void {
		const video = this.#videoEl;
		const canvas = this.#videoCanvas;
		const channel = this.#videoChannel;
		if (!this.on || !video || !canvas || !channel || video.readyState < 2) return;
		const vw = video.videoWidth;
		const vh = video.videoHeight;
		if (!vw || !vh) return;
		const scale = Math.min(1, this.#maxVideoDim / Math.max(vw, vh));
		const width = Math.max(1, Math.round(vw * scale));
		const height = Math.max(1, Math.round(vh * scale));
		if (canvas.width !== width) canvas.width = width;
		if (canvas.height !== height) canvas.height = height;
		const ctx = canvas.getContext('2d');
		if (!ctx) return;
		ctx.drawImage(video, 0, 0, width, height);
		if (this.#binaryFrames) {
			canvas.toBlob(
				(blob) => {
					if (!blob || !this.on) return;
					void blob.arrayBuffer().then((ab) => this.sendBinaryStream(channel, 'image/jpeg', new Uint8Array(ab), { width, height }));
				},
				'image/jpeg',
				this.#videoQuality
			);
			return;
		}
		const url = canvas.toDataURL('image/jpeg', this.#videoQuality);
		const comma = url.indexOf(',');
		if (comma < 0) return;
		this.#event({
			type: 'input_stream.append',
			channel,
			mime_type: 'image/jpeg',
			encoding: 'base64',
			timestamp_ms: Date.now(),
			data: url.slice(comma + 1),
			meta: { width, height }
		});
	}

	#stopVideo(): void {
		const channel = this.#videoChannel;
		this.#videoChannel = '';
		clearInterval(this.#videoTimer);
		this.#videoTimer = undefined;
		if (this.videoStream) {
			this.videoStream.getTracks().forEach((t) => t.stop());
			this.videoStream = null;
		}
		if (this.#videoEl) {
			this.#videoEl.srcObject = null;
			this.#videoEl = undefined;
		}
		this.#videoCanvas = undefined;
		this.cameraOn = false;
		this.screenOn = false;
		if (channel) this.#event({ type: 'input_stream.stop', channel });
	}

	#send(frame: Int16Array): void {
		if (this.muted || this.phase === 'connecting') return;
		this.#voice = Math.max(this.#voice, loudness(frame));
		this.#event({ type: 'input_audio_buffer.append', audio: base64Of(new Uint8Array(frame.buffer, frame.byteOffset, frame.byteLength)) });
	}

	#sendLocal(frame: Float32Array): void {
		if (this.phase === 'connecting') return;
		if (this.muted) {
			if (!this.#wasMuted) {
				this.#wasMuted = true;
				this.#asr?.reset();
				this.liveTranscript = '';
				if (this.phase === 'hearing' && !this.#answering) this.#rest();
			}
			return;
		}
		this.#wasMuted = false;
		this.#voice = Math.max(this.#voice, loudness(frame));
		this.#asr?.push(frame);
	}

	#upsertTool(ev: CallToolEvent): void {
		const i = this.toolCalls.findIndex((t) => t.id === ev.id);
		if (i >= 0) {
			const next = [...this.toolCalls];
			next[i] = { ...next[i]!, ...ev };
			this.toolCalls = next;
		} else {
			this.toolCalls = [...this.toolCalls.slice(-11), ev];
		}
		this.#hooks?.toolEvent?.(ev);
	}

	#take(ev: Event): void {
		const hooks = this.#hooks;
		if (!hooks) return;
		switch (ev.type) {
			case 'input_audio_buffer.speech_started':
				// Speaking while it speaks stops it there, the conversation keeping what was heard of the answer
				this.#silence();
				this.phase = 'hearing';
				break;
			case 'input_audio_buffer.speech_stopped':
				this.phase = 'thinking';
				break;
			case 'conversation.item.input_audio_transcription.completed':
				if (ev.transcript?.trim()) hooks.heard(ev.transcript.trim());
				break;
			case 'conversation.item.input_audio_transcription.failed':
				hooks.failed(`Transcription failed: ${ev.error?.message ?? 'no reason given'}`);
				this.#rest();
				break;
			case 'conversation.item.deleted':
				// A turn in which nothing was said is no turn
				if (this.phase === 'thinking' && !this.#answering) this.#rest();
				break;
			case 'response.created':
				this.#answering = true;
				this.#item = '';
				this.#words = '';
				this.#arrived = 0;
				this.phase = 'thinking';
				break;
			case 'response.output_item.added':
				if (ev.item?.id && !this.#item && ev.item.id !== this.#cut) this.#item = ev.item.id;
				break;
			case 'response.output_audio_transcript.delta':
			case 'response.output_text.delta':
				if (!this.#answering) {
					// Tolerate proactive speech/text frames sent without a preceding response.created
					this.#answering = true;
					this.#words = '';
					this.#arrived = 0;
				}
				this.#item = ev.item_id ?? (this.#item || `live_${Date.now()}`);
				this.#words += ev.delta ?? '';
				hooks.words(this.#item, this.#words);
				break;
			case 'response.output_audio.delta':
				if (!this.#answering) {
					this.#answering = true;
					this.#arrived = 0;
				}
				if (!this.#item && this.#answering && ev.item_id && ev.item_id !== this.#cut) {
					this.#item = ev.item_id;
				}
				if (this.spoken && ev.delta && (!ev.item_id || ev.item_id === this.#item)) {
					const samples = floats(bytesOf(ev.delta));
					this.#arrived += samples.length / rate;
					this.#player?.push(samples, rate);
					this.phase = 'speaking';
				}
				break;
			case 'response.done': {
				this.#answering = false;
				if (this.#words && this.#item !== this.#cut) hooks.settled(this.#item, this.#words);
				if (ev.response?.status === 'failed') hooks.failed(ev.response.status_details?.error?.message ?? 'The answer failed');
				this.#rest();
				break;
			}
			case 'conversation.item.retrieved':
				if (ev.item?.id === this.#cut) {
					hooks.settled(this.#cut, ev.item.content?.[0]?.transcript ?? ev.item.content?.[0]?.text ?? '');
					this.#cut = '';
				}
				break;
			case 'output_stream.delta': {
				const sid = ev.stream_id || ev.channel || 'default';
				const cur = this.#streams.get(sid) ?? {
					channel: ev.channel || 'artifact',
					mimeType: ev.mime_type || 'application/octet-stream',
					encoding: ev.encoding || 'base64',
					name: ev.name,
					chunks: [],
					binChunks: [],
					meta: ev.meta
				};
				if (ev.mime_type) cur.mimeType = ev.mime_type;
				if (ev.encoding) cur.encoding = ev.encoding;
				if (ev.name) cur.name = ev.name;
				if (ev.meta) cur.meta = { ...(cur.meta ?? {}), ...ev.meta };
				if (ev.delta) cur.chunks.push(ev.delta);
				else if (ev.data) cur.chunks.push(ev.data);
				this.#streams.set(sid, cur);
				break;
			}
			case 'output_stream.done': {
				const sid = ev.stream_id || ev.channel || `stream_${Date.now()}`;
				const buf = this.#streams.get(sid);
				this.#streams.delete(sid);
				const channel = ev.channel || buf?.channel || 'artifact';
				const mimeType = ev.mime_type || buf?.mimeType || 'application/octet-stream';
				const encoding = ev.encoding || buf?.encoding || (ev.uri ? 'uri' : 'base64');
				const name = ev.name || buf?.name;
				const meta = { ...(buf?.meta ?? {}), ...(ev.meta ?? {}) };
				if (buf?.binChunks.length) {
					const merged = concatBytes(buf.binChunks);
					const url = merged.byteLength <= 256 * 1024 ? `data:${mimeType};base64,${base64Of(merged)}` : URL.createObjectURL(new Blob([merged as BlobPart], { type: mimeType }));
					hooks.artifact?.({ streamId: sid, channel, mimeType, name, url, encoding: 'binary', meta: Object.keys(meta).length ? meta : undefined });
					break;
				}
				const raw = ev.data ?? (buf ? buf.chunks.join('') : '');
				let url = ev.uri ? resolveArtifactUri(ev.uri) : undefined;
				if (!url && encoding === 'uri' && raw) url = resolveArtifactUri(raw);
				if (!url && encoding === 'base64' && raw) url = `data:${mimeType};base64,${raw}`;
				hooks.artifact?.({
					streamId: sid,
					channel,
					mimeType,
					name,
					url,
					data: raw || undefined,
					encoding,
					meta: Object.keys(meta).length ? meta : undefined
				});
				break;
			}
			case 'tool_call.started':
			case 'tool_call.approval_required': {
				const id = ev.call_id || `tool_${Date.now()}`;
				this.#upsertTool({
					id,
					name: ev.name || 'tool',
					arguments: stringifyPayload(ev.arguments),
					status: ev.type === 'tool_call.approval_required' ? 'approval_required' : 'running'
				});
				break;
			}
			case 'tool_call.completed': {
				const id = ev.call_id || `tool_${Date.now()}`;
				const existing = this.toolCalls.find((t) => t.id === id);
				this.#upsertTool({
					id,
					name: ev.name || existing?.name || 'tool',
					arguments: ev.arguments !== undefined ? stringifyPayload(ev.arguments) : (existing?.arguments ?? ''),
					status: ev.failed || ev.error ? 'failed' : 'completed',
					result: stringifyPayload(ev.result),
					error: ev.error?.message,
					tookMs: ev.took_ms
				});
				break;
			}
			case 'session.metrics': {
				const next: CallMetrics = { ...(this.metrics ?? {}), ...(ev.metrics ?? {}) };
				if (ev.unit_ms !== undefined) next.unit_ms = ev.unit_ms;
				if (ev.pending_units !== undefined) next.pending_units = ev.pending_units;
				if (ev.ttfb_ms !== undefined) next.ttfb_ms = ev.ttfb_ms;
				this.metrics = next;
				break;
			}
			case 'error':
				// Cutting an answer back is tried whenever it is talked over, and an answer of which nothing was kept (or a
				// native duplex runtime that does not implement conversation.item.truncate) may refuse it
				if (ev.error?.event_id === cutEvent || ev.error?.code === 'invalid_event' || ev.error?.code === 'unsupported_event') {
					if (this.#cut) hooks.settled(this.#cut, this.#cutWords);
					this.#cut = '';
				} else if (ev.error?.code !== 'response_cancel_not_active') {
					hooks.failed(ev.error?.message ?? 'Call error');
				}
				break;
		}
	}

	// Handles framed binary WebSocket messages ([2-byte BE headerLen][UTF-8 JSON header][raw payload bytes])
	#takeBinary(buf: ArrayBuffer): void {
		const hooks = this.#hooks;
		if (!hooks) return;
		const frame = decodeStreamFrame(buf);
		if (!frame) return;
		const { header: ev, payload } = frame;
		switch (ev.type) {
			case 'response.output_audio.delta': {
				if (!this.#answering) {
					this.#answering = true;
					this.#arrived = 0;
				}
				if (!this.#item && this.#answering && ev.item_id && ev.item_id !== this.#cut) {
					this.#item = ev.item_id;
				}
				if (this.spoken && payload.byteLength >= 2 && (!ev.item_id || ev.item_id === this.#item)) {
					const sampleRate = typeof ev.meta?.['sample_rate'] === 'number' ? Number(ev.meta['sample_rate']) : rate;
					const samples = floats(payload);
					this.#arrived += samples.length / sampleRate;
					this.#player?.push(samples, sampleRate);
					this.phase = 'speaking';
				}
				break;
			}
			case 'output_stream.delta': {
				const sid = ev.stream_id || ev.channel || 'default';
				const cur = this.#streams.get(sid) ?? {
					channel: ev.channel || 'artifact',
					mimeType: ev.mime_type || 'application/octet-stream',
					encoding: 'binary',
					name: ev.name,
					chunks: [],
					binChunks: [],
					meta: ev.meta
				};
				if (ev.mime_type) cur.mimeType = ev.mime_type;
				if (ev.name) cur.name = ev.name;
				if (ev.meta) cur.meta = { ...(cur.meta ?? {}), ...ev.meta };
				if (payload.byteLength > 0) cur.binChunks.push(new Uint8Array(payload));
				this.#streams.set(sid, cur);
				break;
			}
			case 'output_stream.done': {
				const sid = ev.stream_id || ev.channel || `stream_${Date.now()}`;
				const prev = this.#streams.get(sid);
				this.#streams.delete(sid);
				const channel = ev.channel || prev?.channel || 'artifact';
				const mimeType = ev.mime_type || prev?.mimeType || 'application/octet-stream';
				const name = ev.name || prev?.name;
				const meta = { ...(prev?.meta ?? {}), ...(ev.meta ?? {}) };
				const chunks = [...(prev?.binChunks ?? [])];
				if (payload.byteLength > 0) chunks.push(new Uint8Array(payload));
				const merged = concatBytes(chunks);
				const url = merged.byteLength <= 256 * 1024 ? `data:${mimeType};base64,${base64Of(merged)}` : URL.createObjectURL(new Blob([merged as BlobPart], { type: mimeType }));
				hooks.artifact?.({
					streamId: sid,
					channel,
					mimeType,
					name,
					url,
					encoding: 'binary',
					meta: Object.keys(meta).length ? meta : undefined
				});
				break;
			}
			default:
				this.#take(ev);
				break;
		}
	}

	// Goes back to listening once what is left of the answer has sounded
	#rest(): void {
		const player = this.#player;
		if (!player?.sounding) {
			if (this.phase !== 'hearing') this.phase = 'listening';
			return;
		}
		void player.idle().then(() => {
			if (this.on && this.phase === 'speaking' && !this.#answering) this.phase = 'listening';
		});
	}

	// Stops the answer where it is and cuts it back, in the conversation, to what had sounded of it
	#silence(): void {
		const player = this.#player;
		if (!player || (!player.sounding && !this.#answering)) return;
		// What sounded of the answer is what arrived of it less what was still waiting to
		const played = Math.max(0, this.#arrived - player.pending);
		player.flush();
		if (this.#answering) this.#event({ type: 'response.cancel' });
		if (!this.#item) return;
		this.#cut = this.#item;
		this.#cutWords = this.#words;
		this.#event({ type: 'conversation.item.truncate', event_id: cutEvent, item_id: this.#item, content_index: 0, audio_end_ms: Math.floor(played * 1000) });
		this.#event({ type: 'conversation.item.retrieve', event_id: cutEvent, item_id: this.#item });
	}

	// Stops the answer being spoken, as talking over it does
	interrupt(): void {
		this.#silence();
		if (this.phase === 'speaking' || this.phase === 'thinking') this.phase = 'listening';
	}

	// Says something typed, answered aloud as something spoken is
	say(text: string): void {
		this.#silence();
		this.#asr?.reset();
		this.liveTranscript = '';
		this.#event({ type: 'conversation.item.create', item: { type: 'message', role: 'user', content: [{ type: 'input_text', text }] } });
		this.#event({ type: 'response.create' });
		this.phase = 'thinking';
	}

	end(): void {
		if (!this.on) return;
		const hooks = this.#hooks;
		this.#close();
		hooks?.ended();
	}

	#close(): void {
		this.on = false;
		this.#stopVideo();
		this.#abort?.abort();
		this.#abort = undefined;
		clearInterval(this.#timer);
		cancelAnimationFrame(this.#frame);
		this.#mic.close();
		this.#asr?.close();
		this.#asr = undefined;
		this.#player?.stop();
		this.#player = undefined;
		const ws = this.#ws;
		this.#ws = undefined;
		if (ws) {
			ws.onclose = ws.onerror = ws.onmessage = null;
			if (ws.readyState === WebSocket.OPEN || ws.readyState === WebSocket.CONNECTING) ws.close(1000);
		}
		void this.#ctx?.close();
		this.#ctx = undefined;
		this.#hooks = undefined;
		this.#item = this.#words = this.#cut = this.#cutWords = '';
		this.#answering = false;
		this.#wasMuted = false;
		this.#streams.clear();
		this.loadingNote = '';
		this.liveTranscript = '';
		this.metrics = null;
		this.toolCalls = [];
		this.level = 0;
	}
}

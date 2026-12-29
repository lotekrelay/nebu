import type { TinyAsrEvent, TinyAsrWord } from '#lib/audio/tinyasr-models.js';

type TinyAsrExports = {
	memory: WebAssembly.Memory;
	tinyasr_alloc: (n: number) => number;
	tinyasr_dealloc: (p: number, n: number) => void;
	tinyasr_clock: () => number;
	tinyasr_load: (asr: number, asrLen: number, vad: number, vadLen: number, err: number, errLen: number) => number;
	tinyasr_session_new: (m: number, lang: number, clock: number, beam: number, lowCpu: number, err: number, errLen: number) => number;
	tinyasr_session_push: (s: number, pcm: number, n: number) => number;
	tinyasr_session_finish: (s: number) => number;
	tinyasr_session_free: (s: number) => void;
	tinyasr_file_new: (m: number, lang: number, beam: number, err: number, errLen: number) => number;
	tinyasr_file_push: (f: number, pcm: number, n: number) => void;
	tinyasr_file_finish: (f: number) => void;
	tinyasr_file_next: (f: number) => number;
	tinyasr_file_free: (f: number) => void;
	tinylid_alloc: (n: number) => number;
	tinylid_dealloc: (p: number, n: number) => void;
	tinylid_load: (model: number, len: number) => number;
	tinylid_set_vad: (m: number, vad: number, len: number) => number;
	tinylid_detect: (m: number, pcm: number, n: number, candidates: number, langOut: number, langLen: number, pOut: number) => number;
};

export type WorkerRequest =
	| { type: 'init'; id: number; wasm: ArrayBuffer; vad: ArrayBuffer }
	| { type: 'initLid'; id: number; model: ArrayBuffer }
	| { type: 'loadModel'; id: number; file: string; buf: ArrayBuffer }
	| { type: 'detectLang'; id: number; pcm: Float32Array; candidates: string }
	| { type: 'transcribeFile'; id: number; file: string; lang: string; pcm: Float32Array }
	| { type: 'sessionStart'; id: number; sessionId: number; file: string; lang: string }
	| { type: 'sessionPush'; sessionId: number; pcm: Float32Array }
	| { type: 'sessionReplay'; sessionId: number; file: string; lang: string; chunks: Float32Array[] }
	| { type: 'sessionFinish'; id: number; sessionId: number }
	| { type: 'sessionStop'; sessionId: number };

export type WorkerResponse =
	| { type: 'ok'; id: number }
	| { type: 'detected'; id: number; lang: string; prob: number }
	| { type: 'fileResult'; id: number; words: TinyAsrWord[] }
	| { type: 'sessionEvents'; sessionId: number; events: TinyAsrEvent[]; reset?: boolean }
	| { type: 'sessionFinished'; id: number; sessionId: number; events: TinyAsrEvent[] }
	| { type: 'error'; id?: number; sessionId?: number; message: string };

const scope = globalThis as unknown as {
	onmessage: ((ev: MessageEvent<WorkerRequest>) => void) | null;
	postMessage: (msg: WorkerResponse) => void;
};

const encoder = new TextEncoder();
const decoder = new TextDecoder();

let wasm: TinyAsrExports | null = null;
let vadBytes: Uint8Array | null = null;
let lidHandle = 0;
const models = new Map<string, number>();

let activeSession = 0;
let activeSessionId = 0;

function exportsOrThrow(): TinyAsrExports {
	if (!wasm) throw new Error('tinyasr worker is not initialized');
	return wasm;
}

function readCString(x: TinyAsrExports, ptr: number): string {
	if (!ptr) return '';
	const bytes = new Uint8Array(x.memory.buffer);
	let end = ptr;
	while (end < bytes.length && bytes[end] !== 0) end++;
	return decoder.decode(bytes.subarray(ptr, end));
}

function allocBytes(x: TinyAsrExports, data: Uint8Array): [number, number] {
	const len = data.byteLength;
	const ptr = x.tinyasr_alloc(len);
	if (len > 0) new Uint8Array(x.memory.buffer, ptr, len).set(data);
	return [ptr, len];
}

function allocCString(x: TinyAsrExports, text: string): [number, number] {
	return allocBytes(x, encoder.encode(text + '\0'));
}

function withPcm<T>(x: TinyAsrExports, pcm: Float32Array, fn: (ptr: number) => T): T {
	const byteLen = pcm.length * 4;
	const ptr = x.tinyasr_alloc(byteLen);
	try {
		if (pcm.length > 0) new Float32Array(x.memory.buffer, ptr, pcm.length).set(pcm);
		return fn(ptr);
	} finally {
		x.tinyasr_dealloc(ptr, byteLen);
	}
}

function loadModel(x: TinyAsrExports, file: string, buf: ArrayBuffer): void {
	if (models.has(file)) return;
	if (!vadBytes) throw new Error('Silero VAD is not loaded');
	const asr = allocBytes(x, new Uint8Array(buf));
	const vad = allocBytes(x, vadBytes);
	const errPtr = x.tinyasr_alloc(256);
	try {
		new Uint8Array(x.memory.buffer)[errPtr] = 0;
		const handle = x.tinyasr_load(asr[0], asr[1], vad[0], vad[1], errPtr, 256);
		if (!handle) {
			const msg = readCString(x, errPtr);
			throw new Error(msg || `Could not load ${file}`);
		}
		models.set(file, handle);
	} finally {
		x.tinyasr_dealloc(asr[0], asr[1]);
		x.tinyasr_dealloc(vad[0], vad[1]);
		x.tinyasr_dealloc(errPtr, 256);
	}
}

function initLid(x: TinyAsrExports, buf: ArrayBuffer): void {
	if (lidHandle) return;
	const raw = new Uint8Array(buf);
	const ptr = x.tinylid_alloc(raw.byteLength);
	try {
		new Uint8Array(x.memory.buffer, ptr, raw.byteLength).set(raw);
		const handle = x.tinylid_load(ptr, raw.byteLength);
		if (!handle) throw new Error('Could not load language identification model');
		lidHandle = handle;
	} finally {
		x.tinylid_dealloc(ptr, raw.byteLength);
	}
	if (vadBytes) {
		const vp = x.tinylid_alloc(vadBytes.byteLength);
		try {
			new Uint8Array(x.memory.buffer, vp, vadBytes.byteLength).set(vadBytes);
			x.tinylid_set_vad(lidHandle, vp, vadBytes.byteLength);
		} finally {
			x.tinylid_dealloc(vp, vadBytes.byteLength);
		}
	}
}

function detectLang(x: TinyAsrExports, pcm: Float32Array, candidates: string): { lang: string; prob: number } {
	if (!lidHandle || pcm.length === 0) return { lang: '', prob: 0 };
	const pcmBytes = pcm.length * 4;
	const candBytes = encoder.encode(candidates + '\0');
	const pcmPtr = x.tinylid_alloc(pcmBytes);
	const candPtr = x.tinylid_alloc(candBytes.byteLength);
	const outPtr = x.tinylid_alloc(64);
	const probPtr = x.tinylid_alloc(4);
	try {
		new Float32Array(x.memory.buffer, pcmPtr, pcm.length).set(pcm);
		new Uint8Array(x.memory.buffer, candPtr, candBytes.byteLength).set(candBytes);
		new Uint8Array(x.memory.buffer)[outPtr] = 0;
		const rc = x.tinylid_detect(lidHandle, pcmPtr, pcm.length, candPtr, outPtr, 64, probPtr);
		if (rc !== 1) return { lang: '', prob: 0 };
		const lang = readCString(x, outPtr);
		const prob = new DataView(x.memory.buffer).getFloat32(probPtr, true);
		return { lang, prob };
	} finally {
		x.tinylid_dealloc(pcmPtr, pcmBytes);
		x.tinylid_dealloc(candPtr, candBytes.byteLength);
		x.tinylid_dealloc(outPtr, 64);
		x.tinylid_dealloc(probPtr, 4);
	}
}

function createSession(x: TinyAsrExports, file: string, lang: string): number {
	const model = models.get(file);
	if (!model) throw new Error(`Speech model ${file} is not loaded`);
	const langBuf = allocCString(x, lang);
	const errPtr = x.tinyasr_alloc(512);
	try {
		new Uint8Array(x.memory.buffer)[errPtr] = 0;
		const session = x.tinyasr_session_new(model, langBuf[0], x.tinyasr_clock(), 1, 0, errPtr, 512);
		if (!session) {
			const msg = readCString(x, errPtr);
			throw new Error(msg || `Could not start session for ${lang}`);
		}
		return session;
	} finally {
		x.tinyasr_dealloc(langBuf[0], langBuf[1]);
		x.tinyasr_dealloc(errPtr, 512);
	}
}

function freeActiveSession(x: TinyAsrExports): void {
	if (!activeSession) return;
	x.tinyasr_session_free(activeSession);
	activeSession = 0;
	activeSessionId = 0;
}

function transcribeFile(x: TinyAsrExports, file: string, lang: string, pcm: Float32Array): TinyAsrWord[] {
	const model = models.get(file);
	if (!model) throw new Error(`Speech model ${file} is not loaded`);
	if (pcm.length === 0) return [];
	const langBuf = allocCString(x, lang);
	const errPtr = x.tinyasr_alloc(512);
	let handle = 0;
	try {
		new Uint8Array(x.memory.buffer)[errPtr] = 0;
		handle = x.tinyasr_file_new(model, langBuf[0], 0, errPtr, 512);
		if (!handle) {
			const msg = readCString(x, errPtr);
			throw new Error(msg || `Could not start transcription for ${lang}`);
		}
	} finally {
		x.tinyasr_dealloc(langBuf[0], langBuf[1]);
		x.tinyasr_dealloc(errPtr, 512);
	}
	const words: TinyAsrWord[] = [];
	const drain = () => {
		for (;;) {
			const ptr = x.tinyasr_file_next(handle);
			if (!ptr) break;
			const piece = JSON.parse(readCString(x, ptr)) as TinyAsrWord[];
			words.push(...piece);
		}
	};
	try {
		const chunkSize = 80_000;
		for (let offset = 0; offset < pcm.length; offset += chunkSize) {
			const slice = pcm.subarray(offset, Math.min(offset + chunkSize, pcm.length));
			withPcm(x, slice, (ptr) => x.tinyasr_file_push(handle, ptr, slice.length));
			drain();
		}
		x.tinyasr_file_finish(handle);
		drain();
		return words;
	} finally {
		x.tinyasr_file_free(handle);
	}
}

scope.onmessage = (ev: MessageEvent<WorkerRequest>) => {
	const msg = ev.data;
	try {
		switch (msg.type) {
			case 'init': {
				vadBytes = new Uint8Array(msg.vad);
				const mod = new WebAssembly.Module(msg.wasm);
				const inst = new WebAssembly.Instance(mod, { env: { now: () => performance.now() / 1000 } });
				wasm = inst.exports as unknown as TinyAsrExports;
				scope.postMessage({ type: 'ok', id: msg.id });
				break;
			}
			case 'initLid': {
				initLid(exportsOrThrow(), msg.model);
				scope.postMessage({ type: 'ok', id: msg.id });
				break;
			}
			case 'loadModel': {
				loadModel(exportsOrThrow(), msg.file, msg.buf);
				scope.postMessage({ type: 'ok', id: msg.id });
				break;
			}
			case 'detectLang': {
				const res = detectLang(exportsOrThrow(), msg.pcm, msg.candidates);
				scope.postMessage({ type: 'detected', id: msg.id, lang: res.lang, prob: res.prob });
				break;
			}
			case 'transcribeFile': {
				const words = transcribeFile(exportsOrThrow(), msg.file, msg.lang, msg.pcm);
				scope.postMessage({ type: 'fileResult', id: msg.id, words });
				break;
			}
			case 'sessionStart': {
				const x = exportsOrThrow();
				freeActiveSession(x);
				activeSession = createSession(x, msg.file, msg.lang);
				activeSessionId = msg.sessionId;
				scope.postMessage({ type: 'ok', id: msg.id });
				break;
			}
			case 'sessionPush': {
				const x = exportsOrThrow();
				if (!activeSession || activeSessionId !== msg.sessionId || msg.pcm.length === 0) break;
				const json = withPcm(x, msg.pcm, (ptr) => readCString(x, x.tinyasr_session_push(activeSession, ptr, msg.pcm.length)));
				const events = json ? (JSON.parse(json) as TinyAsrEvent[]) : [];
				if (events.length) scope.postMessage({ type: 'sessionEvents', sessionId: msg.sessionId, events });
				break;
			}
			case 'sessionReplay': {
				const x = exportsOrThrow();
				if (activeSessionId !== msg.sessionId) break;
				freeActiveSession(x);
				activeSession = createSession(x, msg.file, msg.lang);
				activeSessionId = msg.sessionId;
				const events: TinyAsrEvent[] = [];
				for (const chunk of msg.chunks) {
					if (!chunk.length) continue;
					const json = withPcm(x, chunk, (ptr) => readCString(x, x.tinyasr_session_push(activeSession, ptr, chunk.length)));
					if (json) events.push(...(JSON.parse(json) as TinyAsrEvent[]));
				}
				scope.postMessage({ type: 'sessionEvents', sessionId: msg.sessionId, events, reset: true });
				break;
			}
			case 'sessionFinish': {
				const x = exportsOrThrow();
				if (!activeSession || activeSessionId !== msg.sessionId) {
					scope.postMessage({ type: 'sessionFinished', id: msg.id, sessionId: msg.sessionId, events: [] });
					break;
				}
				const json = readCString(x, x.tinyasr_session_finish(activeSession));
				const events = json ? (JSON.parse(json) as TinyAsrEvent[]) : [];
				freeActiveSession(x);
				scope.postMessage({ type: 'sessionFinished', id: msg.id, sessionId: msg.sessionId, events });
				break;
			}
			case 'sessionStop': {
				if (activeSession && activeSessionId === msg.sessionId) freeActiveSession(exportsOrThrow());
				break;
			}
		}
	} catch (err) {
		scope.postMessage({
			type: 'error',
			id: 'id' in msg ? msg.id : undefined,
			sessionId: 'sessionId' in msg ? msg.sessionId : undefined,
			message: err instanceof Error ? err.message : String(err)
		});
	}
};

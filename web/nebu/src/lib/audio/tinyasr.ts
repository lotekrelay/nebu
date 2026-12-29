import { clearTinyasrCache as clearCacheStorage, fetchCachedAsset, gunzip, onTinyasrCacheChange, tinyasrCacheBytes } from '#lib/audio/tinyasr-cache.js';
import {
	defaultBrowserLang,
	joinTinyAsrWords,
	languageLabel,
	resolveTinyAsrTarget,
	TINYASR_LID_CANDIDATES,
	TINYASR_SAMPLE_RATE,
	tinyAsrLanguageOptions,
	type TinyAsrEvent,
	type TinyAsrModel,
	type TinyAsrWord
} from '#lib/audio/tinyasr-models.js';
import type { WorkerRequest, WorkerResponse } from '#lib/audio/tinyasr.worker.js';

export { defaultBrowserLang, languageLabel, onTinyasrCacheChange, TINYASR_SAMPLE_RATE, tinyAsrLanguageOptions, tinyasrCacheBytes };

export type LoadProgress = {
	stage: 'wasm' | 'vad' | 'lid' | 'model' | 'init';
	label: string;
	loaded: number;
	total: number;
	cached: boolean;
};

export type TranscribeOptions = {
	language?: string;
	ghost?: boolean;
	signal?: AbortSignal;
	onProgress?: (p: LoadProgress) => void;
};

export type TinyAsrStreamHooks = {
	speechStart?: () => void;
	partial?: (text: string) => void;
	turn: (text: string) => void;
	error?: (message: string) => void;
};

export function formatLoadProgress(p: LoadProgress): string {
	if (p.cached || p.stage === 'init') return `Loading ${p.label}…`;
	if (p.total > 0) {
		const got = (p.loaded / 1e6).toFixed(1);
		const all = (p.total / 1e6).toFixed(1);
		return `Downloading ${p.label} (${got} / ${all} MB)…`;
	}
	return `Downloading ${p.label}…`;
}

type PendingCall = {
	resolve: (res: WorkerResponse) => void;
	reject: (err: Error) => void;
};

const lastLangKey = 'nebu.tinyasr.lastLang';

function readLastLang(): string {
	try {
		return localStorage.getItem(lastLangKey) || '';
	} catch {
		return '';
	}
}

function saveLastLang(lang: string, ghost?: boolean): void {
	if (ghost || !lang) return;
	try {
		localStorage.setItem(lastLangKey, lang);
	} catch {
		return;
	}
}

type LoadTask = {
	promise: Promise<void>;
	listeners: Set<(p: LoadProgress) => void>;
	last?: LoadProgress;
};

function awaitTask(task: LoadTask, opts: TranscribeOptions): Promise<void> {
	if (opts.signal?.aborted) return Promise.reject(new DOMException('Aborted', 'AbortError'));
	if (opts.onProgress) {
		task.listeners.add(opts.onProgress);
		if (task.last) opts.onProgress(task.last);
	}
	const cleanup = () => {
		if (opts.onProgress) task.listeners.delete(opts.onProgress);
	};
	if (!opts.signal) return task.promise.finally(cleanup);
	const signal = opts.signal;
	return new Promise<void>((resolve, reject) => {
		const onAbort = () => {
			cleanup();
			reject(new DOMException('Aborted', 'AbortError'));
		};
		signal.addEventListener('abort', onAbort, { once: true });
		task.promise.then(
			() => {
				signal.removeEventListener('abort', onAbort);
				cleanup();
				resolve();
			},
			(err) => {
				signal.removeEventListener('abort', onAbort);
				cleanup();
				reject(err);
			}
		);
	});
}

class TinyAsrEngine {
	#worker: Worker | undefined;
	#initTask: LoadTask | undefined;
	#initReady = false;
	#lidTask: LoadTask | undefined;
	#lidReady = false;
	#loadedModels = new Set<string>();
	#modelTasks = new Map<string, LoadTask>();
	#seq = 0;
	#sessionSeq = 0;
	#pending = new Map<number, PendingCall>();
	#sessions = new Map<number, { onEvents: (events: TinyAsrEvent[], reset?: boolean) => void; onError: (msg: string) => void }>();

	#ensureWorker(): Worker {
		if (this.#worker) return this.#worker;
		const worker = new Worker(new URL('./tinyasr.worker.ts', import.meta.url), { type: 'module' });
		worker.onmessage = (ev: MessageEvent<WorkerResponse>) => this.#handle(ev.data);
		worker.onerror = (ev) => {
			const err = new Error(ev.message || 'Speech recognition worker crashed');
			for (const p of this.#pending.values()) p.reject(err);
			this.#pending.clear();
			for (const s of this.#sessions.values()) s.onError(err.message);
			this.#resetWorker();
		};
		this.#worker = worker;
		return worker;
	}

	#resetWorker(): void {
		this.#worker?.terminate();
		this.#worker = undefined;
		this.#initTask = undefined;
		this.#initReady = false;
		this.#lidTask = undefined;
		this.#lidReady = false;
		this.#loadedModels.clear();
		this.#modelTasks.clear();
	}

	#handle(msg: WorkerResponse): void {
		if (msg.type === 'sessionEvents') {
			this.#sessions.get(msg.sessionId)?.onEvents(msg.events, msg.reset);
			return;
		}
		if (msg.type === 'error' && msg.id === undefined) {
			if (msg.sessionId !== undefined) this.#sessions.get(msg.sessionId)?.onError(msg.message);
			return;
		}
		if ('id' in msg && msg.id !== undefined) {
			const call = this.#pending.get(msg.id);
			if (!call) return;
			this.#pending.delete(msg.id);
			if (msg.type === 'error') call.reject(new Error(msg.message));
			else call.resolve(msg);
		}
	}

	#call(req: WorkerRequest, transfer: Transferable[] = []): Promise<WorkerResponse> {
		const worker = this.#ensureWorker();
		const id = 'id' in req ? req.id : 0;
		return new Promise((resolve, reject) => {
			this.#pending.set(id, { resolve, reject });
			worker.postMessage(req, transfer);
		});
	}

	async #pickWasm(opts: TranscribeOptions): Promise<ArrayBuffer> {
		try {
			const relaxed = await fetchCachedAsset('web/tinyasr-relaxed.wasm', {
				ghost: opts.ghost,
				fallbackBytes: 900_000,
				signal: opts.signal,
				onProgress: (loaded, total, cached) => opts.onProgress?.({ stage: 'wasm', label: 'speech engine', loaded, total, cached })
			});
			if (WebAssembly.validate(relaxed)) return relaxed;
		} catch (err) {
			if (opts.signal?.aborted) throw err;
		}
		return fetchCachedAsset('web/tinyasr.wasm', {
			ghost: opts.ghost,
			fallbackBytes: 900_000,
			signal: opts.signal,
			onProgress: (loaded, total, cached) => opts.onProgress?.({ stage: 'wasm', label: 'speech engine', loaded, total, cached })
		});
	}

	async #ensureInit(opts: TranscribeOptions): Promise<void> {
		if (this.#initReady) return;
		if (this.#initTask) return awaitTask(this.#initTask, opts);
		const listeners = new Set<(p: LoadProgress) => void>();
		const emit = (p: LoadProgress) => {
			task.last = p;
			for (const fn of listeners) fn(p);
		};
		const task: LoadTask = {
			listeners,
			promise: Promise.resolve()
		};
		task.promise = (async () => {
			const loadOpts: TranscribeOptions = { ghost: opts.ghost, signal: opts.signal, onProgress: emit };
			const [wasmBuf, vadRaw] = await Promise.all([
				this.#pickWasm(loadOpts),
				fetchCachedAsset('models/silero_vad.onnx.gz', {
					ghost: opts.ghost,
					fallbackBytes: 2_000_000,
					signal: opts.signal,
					onProgress: (loaded, total, cached) => emit({ stage: 'vad', label: 'voice detector', loaded, total, cached })
				})
			]);
			emit({ stage: 'init', label: 'speech engine', loaded: 1, total: 1, cached: true });
			const vad = await gunzip(vadRaw);
			const id = ++this.#seq;
			await this.#call({ type: 'init', id, wasm: wasmBuf, vad }, [wasmBuf, vad]);
			this.#initReady = true;
		})().finally(() => {
			if (this.#initTask === task) this.#initTask = undefined;
		});
		this.#initTask = task;
		return awaitTask(task, opts);
	}

	async #ensureLid(opts: TranscribeOptions): Promise<void> {
		if (this.#lidReady) return;
		if (this.#lidTask) return awaitTask(this.#lidTask, opts);
		const listeners = new Set<(p: LoadProgress) => void>();
		const emit = (p: LoadProgress) => {
			task.last = p;
			for (const fn of listeners) fn(p);
		};
		const task: LoadTask = {
			listeners,
			promise: Promise.resolve()
		};
		task.promise = (async () => {
			await this.#ensureInit({ ghost: opts.ghost, signal: opts.signal, onProgress: emit });
			const raw = await fetchCachedAsset('models/tinylid.bin.gz', {
				ghost: opts.ghost,
				fallbackBytes: 3_900_000,
				signal: opts.signal,
				onProgress: (loaded, total, cached) => emit({ stage: 'lid', label: 'language detector', loaded, total, cached })
			});
			const model = await gunzip(raw);
			const id = ++this.#seq;
			await this.#call({ type: 'initLid', id, model }, [model]);
			this.#lidReady = true;
		})().finally(() => {
			if (this.#lidTask === task) this.#lidTask = undefined;
		});
		this.#lidTask = task;
		return awaitTask(task, opts);
	}

	async #ensureModel(model: TinyAsrModel, opts: TranscribeOptions): Promise<void> {
		if (this.#loadedModels.has(model.file)) return;
		const existing = this.#modelTasks.get(model.file);
		if (existing) return awaitTask(existing, opts);
		const listeners = new Set<(p: LoadProgress) => void>();
		const emit = (p: LoadProgress) => {
			task.last = p;
			for (const fn of listeners) fn(p);
		};
		const task: LoadTask = {
			listeners,
			promise: Promise.resolve()
		};
		task.promise = (async () => {
			await this.#ensureInit({ ghost: opts.ghost, signal: opts.signal, onProgress: emit });
			const raw = await fetchCachedAsset(`models/${model.file}.gz`, {
				ghost: opts.ghost,
				fallbackBytes: Math.round(model.mb * 1e6),
				signal: opts.signal,
				onProgress: (loaded, total, cached) => emit({ stage: 'model', label: `${model.name} model`, loaded, total, cached })
			});
			emit({ stage: 'init', label: `${model.name} model`, loaded: 1, total: 1, cached: true });
			const buf = await gunzip(raw);
			const id = ++this.#seq;
			await this.#call({ type: 'loadModel', id, file: model.file, buf }, [buf]);
			this.#loadedModels.add(model.file);
		})().finally(() => {
			if (this.#modelTasks.get(model.file) === task) this.#modelTasks.delete(model.file);
		});
		this.#modelTasks.set(model.file, task);
		return awaitTask(task, opts);
	}

	async preload(opts: TranscribeOptions = {}): Promise<void> {
		const wantAuto = opts.language?.trim().toLowerCase() === 'auto';
		const initial = resolveTinyAsrTarget(wantAuto ? readLastLang() || defaultBrowserLang() : opts.language || defaultBrowserLang());
		const tasks: Promise<void>[] = [this.#ensureModel(initial.model, opts)];
		if (wantAuto) tasks.push(this.#ensureLid(opts));
		await Promise.all(tasks);
	}

	async detectLanguage(pcm16k: Float32Array, opts: TranscribeOptions = {}): Promise<{ lang: string; prob: number }> {
		await this.#ensureLid(opts);
		const copy = pcm16k.slice();
		const id = ++this.#seq;
		const res = await this.#call({ type: 'detectLang', id, pcm: copy, candidates: TINYASR_LID_CANDIDATES }, [copy.buffer]);
		if (res.type !== 'detected') return { lang: '', prob: 0 };
		return { lang: res.lang, prob: res.prob };
	}

	async transcribePcm(pcm16k: Float32Array, opts: TranscribeOptions = {}): Promise<string> {
		if (pcm16k.length === 0) return '';
		if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
		const wantAuto = opts.language?.trim().toLowerCase() === 'auto';
		let target = resolveTinyAsrTarget(wantAuto ? readLastLang() || defaultBrowserLang() : opts.language || defaultBrowserLang());
		if (wantAuto) {
			const detected = await this.detectLanguage(pcm16k, opts);
			if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
			if (detected.lang && detected.prob >= 0.4) {
				target = resolveTinyAsrTarget(detected.lang);
				saveLastLang(target.lang, opts.ghost);
			}
		}
		await this.#ensureModel(target.model, opts);
		if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
		const copy = pcm16k.slice();
		const id = ++this.#seq;
		const res = await this.#call({ type: 'transcribeFile', id, file: target.model.file, lang: target.lang, pcm: copy }, [copy.buffer]);
		if (res.type !== 'fileResult') return '';
		return joinTinyAsrWords(res.words);
	}

	async openStream(opts: TranscribeOptions, hooks: TinyAsrStreamHooks): Promise<TinyAsrStream> {
		if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
		const wantAuto = opts.language?.trim().toLowerCase() === 'auto';
		let target = resolveTinyAsrTarget(wantAuto ? readLastLang() || defaultBrowserLang() : opts.language || defaultBrowserLang());
		await this.#ensureModel(target.model, opts);
		if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
		if (wantAuto) void this.#ensureLid(opts).catch(() => undefined);

		const sessionId = ++this.#sessionSeq;
		const startId = ++this.#seq;
		await this.#call({ type: 'sessionStart', id: startId, sessionId, file: target.model.file, lang: target.lang });
		if (opts.signal?.aborted) {
			this.#worker?.postMessage({ type: 'sessionStop', sessionId } satisfies WorkerRequest);
			throw new DOMException('Aborted', 'AbortError');
		}

		let closed = false;
		let speaking = false;
		let turnWords: TinyAsrWord[] = [];
		let openWords: TinyAsrWord[] = [];
		let tailWords: TinyAsrWord[] = [];
		// Audio chunks of the current utterance when auto-detecting language
		let turnChunks: Float32Array[] = [];
		let turnSamples = 0;
		let lidChecked = false;
		let lidBusy = false;

		const emitPartial = () => {
			const live = joinTinyAsrWords([...turnWords, ...openWords, ...tailWords]);
			hooks.partial?.(live);
		};

		const handleEvents = (events: TinyAsrEvent[], reset?: boolean) => {
			if (closed) return;
			if (reset) {
				turnWords = [];
				openWords = [];
				tailWords = [];
			}
			for (const ev of events) {
				if (ev.type === 'commit') {
					turnWords.push(...ev.words);
					openWords = [];
					tailWords = [];
					if (!speaking && ev.words.length > 0) {
						speaking = true;
						hooks.speechStart?.();
					}
				} else if (ev.type === 'replace') {
					turnWords = [...ev.words];
					openWords = [];
					tailWords = [];
				} else if (ev.type === 'partial') {
					openWords = ev.open;
					tailWords = ev.tail;
					if (!speaking && (openWords.length > 0 || tailWords.length > 0)) {
						speaking = true;
						hooks.speechStart?.();
					}
				}
			}
			const hasOpen = openWords.length > 0 || tailWords.length > 0;
			if (turnWords.length > 0 && !hasOpen) {
				const text = joinTinyAsrWords(turnWords);
				turnWords = [];
				turnChunks = [];
				turnSamples = 0;
				speaking = false;
				hooks.partial?.('');
				if (text) hooks.turn(text);
				return;
			}
			if (!hasOpen && turnWords.length === 0) {
				speaking = false;
				hooks.partial?.('');
				return;
			}
			emitPartial();
		};

		this.#sessions.set(sessionId, {
			onEvents: handleEvents,
			onError: (message) => {
				if (!closed) hooks.error?.(message);
			}
		});

		const maybeDetect = () => {
			if (!wantAuto || lidChecked || lidBusy || !this.#lidReady || closed) return;
			if (turnSamples < TINYASR_SAMPLE_RATE * 2) return;
			lidBusy = true;
			const merged = new Float32Array(turnSamples);
			let offset = 0;
			for (const c of turnChunks) {
				merged.set(c, offset);
				offset += c.length;
			}
			void this.detectLanguage(merged, opts)
				.then(async (res) => {
					lidBusy = false;
					if (closed) return;
					if (!res.lang || res.prob < 0.75) {
						if (turnSamples >= TINYASR_SAMPLE_RATE * 5) lidChecked = true;
						return;
					}
					lidChecked = true;
					const next = resolveTinyAsrTarget(res.lang);
					saveLastLang(next.lang, opts.ghost);
					if (next.model.file === target.model.file && next.lang === target.lang) return;
					await this.#ensureModel(next.model, opts);
					if (closed) return;
					target = next;
					const replay = turnChunks.map((c) => c.slice());
					this.#worker?.postMessage(
						{ type: 'sessionReplay', sessionId, file: target.model.file, lang: target.lang, chunks: replay } satisfies WorkerRequest,
						replay.map((c) => c.buffer)
					);
				})
				.catch(() => {
					lidBusy = false;
				});
		};

		return {
			push: (pcm16k: Float32Array) => {
				if (closed || pcm16k.length === 0) return;
				if (wantAuto && !lidChecked) {
					turnChunks.push(pcm16k.slice());
					turnSamples += pcm16k.length;
					if (turnSamples > TINYASR_SAMPLE_RATE * 10) {
						const drop = turnChunks.shift();
						if (drop) turnSamples -= drop.length;
					}
					maybeDetect();
				}
				const copy = pcm16k.slice();
				this.#worker?.postMessage({ type: 'sessionPush', sessionId, pcm: copy } satisfies WorkerRequest, [copy.buffer]);
			},
			reset: () => {
				if (closed) return;
				turnWords = [];
				openWords = [];
				tailWords = [];
				turnChunks = [];
				turnSamples = 0;
				speaking = false;
				hooks.partial?.('');
				const id = ++this.#seq;
				void this.#call({ type: 'sessionStart', id, sessionId, file: target.model.file, lang: target.lang }).catch(() => undefined);
			},
			close: () => {
				if (closed) return;
				closed = true;
				this.#sessions.delete(sessionId);
				this.#worker?.postMessage({ type: 'sessionStop', sessionId } satisfies WorkerRequest);
			}
		};
	}

	async clearCache(): Promise<void> {
		this.#resetWorker();
		await clearCacheStorage();
	}
}

export type TinyAsrStream = {
	push: (pcm16k: Float32Array) => void;
	reset: () => void;
	close: () => void;
};

export const tinyasr = new TinyAsrEngine();

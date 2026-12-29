import { TINYASR_REF, TINYASR_SOURCES } from '#lib/audio/tinyasr-models.js';

const dbName = 'nebu-tinyasr';
const storeName = 'files';
const dbVersion = 1;
const keyPrefix = `${TINYASR_REF.slice(0, 12)}/`;

type CacheRecord = {
	data: ArrayBuffer;
	size: number;
	cachedAt: number;
};

type ProgressFn = (loaded: number, total: number, cached: boolean) => void;

type InflightAsset = {
	promise: Promise<ArrayBuffer>;
	listeners: Set<ProgressFn>;
	last?: [number, number];
};

// Session memory cache so ghost mode and private browsing still avoid re-fetching within a tab
const memoryCache = new Map<string, ArrayBuffer>();
const inflight = new Map<string, InflightAsset>();
const cacheListeners = new Set<() => void>();

export function onTinyasrCacheChange(fn: () => void): () => void {
	cacheListeners.add(fn);
	return () => cacheListeners.delete(fn);
}

function notifyCacheChange(): void {
	for (const fn of cacheListeners) fn();
}

function openDB(): Promise<IDBDatabase | undefined> {
	if (typeof indexedDB === 'undefined') return Promise.resolve(undefined);
	return new Promise((resolve) => {
		try {
			const req = indexedDB.open(dbName, dbVersion);
			req.onupgradeneeded = () => {
				const db = req.result;
				if (!db.objectStoreNames.contains(storeName)) db.createObjectStore(storeName);
			};
			req.onsuccess = () => resolve(req.result);
			req.onerror = () => resolve(undefined);
		} catch {
			resolve(undefined);
		}
	});
}

export async function readCached(path: string): Promise<ArrayBuffer | undefined> {
	const key = keyPrefix + path;
	const mem = memoryCache.get(key);
	if (mem) return mem.slice(0);
	const db = await openDB();
	if (!db) return undefined;
	return new Promise((resolve) => {
		try {
			const tx = db.transaction(storeName, 'readonly');
			const req = tx.objectStore(storeName).get(key);
			req.onsuccess = () => {
				const rec = req.result as CacheRecord | undefined;
				if (rec?.data instanceof ArrayBuffer) {
					memoryCache.set(key, rec.data);
					resolve(rec.data.slice(0));
				} else {
					resolve(undefined);
				}
			};
			req.onerror = () => resolve(undefined);
			tx.oncomplete = () => db.close();
			tx.onabort = () => db.close();
		} catch {
			db.close();
			resolve(undefined);
		}
	});
}

export async function writeCached(path: string, data: ArrayBuffer): Promise<void> {
	const key = keyPrefix + path;
	memoryCache.set(key, data.slice(0));
	const db = await openDB();
	if (!db) return;
	return new Promise((resolve) => {
		try {
			const tx = db.transaction(storeName, 'readwrite');
			const rec: CacheRecord = { data: data.slice(0), size: data.byteLength, cachedAt: Date.now() };
			tx.objectStore(storeName).put(rec, key);
			tx.oncomplete = () => {
				db.close();
				notifyCacheChange();
				resolve();
			};
			tx.onerror = tx.onabort = () => {
				db.close();
				resolve();
			};
		} catch {
			db.close();
			resolve();
		}
	});
}

export async function tinyasrCacheBytes(): Promise<number> {
	const db = await openDB();
	if (!db) return 0;
	return new Promise((resolve) => {
		try {
			const tx = db.transaction(storeName, 'readonly');
			const req = tx.objectStore(storeName).getAll();
			req.onsuccess = () => {
				const rows = (req.result as CacheRecord[] | undefined) ?? [];
				resolve(rows.reduce((sum, r) => sum + (r?.size ?? r?.data?.byteLength ?? 0), 0));
			};
			req.onerror = () => resolve(0);
			tx.oncomplete = () => db.close();
			tx.onabort = () => db.close();
		} catch {
			db.close();
			resolve(0);
		}
	});
}

export async function clearTinyasrCache(): Promise<void> {
	memoryCache.clear();
	const db = await openDB();
	if (!db) {
		notifyCacheChange();
		return;
	}
	return new Promise((resolve) => {
		try {
			const tx = db.transaction(storeName, 'readwrite');
			tx.objectStore(storeName).clear();
			tx.oncomplete = () => {
				db.close();
				notifyCacheChange();
				resolve();
			};
			tx.onerror = tx.onabort = () => {
				db.close();
				resolve();
			};
		} catch {
			db.close();
			resolve();
		}
	});
}

export async function gunzip(buf: ArrayBuffer): Promise<ArrayBuffer> {
	const head = new Uint8Array(buf, 0, Math.min(2, buf.byteLength));
	if (head[0] !== 0x1f || head[1] !== 0x8b) return buf;
	return new Response(new Blob([buf]).stream().pipeThrough(new DecompressionStream('gzip'))).arrayBuffer();
}

export type FetchAssetOptions = {
	ghost?: boolean;
	fallbackBytes?: number;
	signal?: AbortSignal;
	onProgress?: (loaded: number, total: number, cached: boolean) => void;
};

async function downloadFromSources(path: string, opts: FetchAssetOptions): Promise<ArrayBuffer> {
	let lastError: unknown;
	for (const base of TINYASR_SOURCES) {
		const url = `${base}/${path}`;
		try {
			const res = await fetch(url, { signal: opts.signal, mode: 'cors' });
			if (!res.ok) {
				lastError = new Error(`${path}: HTTP ${res.status}`);
				continue;
			}
			const total = Number(res.headers.get('content-length')) || opts.fallbackBytes || 0;
			if (!res.body) {
				const buf = await res.arrayBuffer();
				opts.onProgress?.(buf.byteLength, total || buf.byteLength, false);
				return buf;
			}
			const reader = res.body.getReader();
			const chunks: Uint8Array<ArrayBuffer>[] = [];
			let loaded = 0;
			opts.onProgress?.(0, total, false);
			for (;;) {
				const { done, value } = await reader.read();
				if (done) break;
				chunks.push(value);
				loaded += value.byteLength;
				opts.onProgress?.(loaded, total || loaded, false);
			}
			const merged = new Uint8Array(loaded);
			let offset = 0;
			for (const chunk of chunks) {
				merged.set(chunk, offset);
				offset += chunk.byteLength;
			}
			return merged.buffer;
		} catch (err) {
			if (opts.signal?.aborted) throw err;
			lastError = err;
		}
	}
	throw lastError instanceof Error ? lastError : new Error(`Failed to download ${path}`);
}

function raceAbort<T>(promise: Promise<T>, signal?: AbortSignal): Promise<T> {
	if (!signal) return promise;
	if (signal.aborted) return Promise.reject(new DOMException('Aborted', 'AbortError'));
	return new Promise<T>((resolve, reject) => {
		const onAbort = () => reject(new DOMException('Aborted', 'AbortError'));
		signal.addEventListener('abort', onAbort, { once: true });
		promise.then(
			(v) => {
				signal.removeEventListener('abort', onAbort);
				resolve(v);
			},
			(err) => {
				signal.removeEventListener('abort', onAbort);
				reject(err);
			}
		);
	});
}

export async function fetchCachedAsset(path: string, opts: FetchAssetOptions = {}): Promise<ArrayBuffer> {
	if (opts.signal?.aborted) throw new DOMException('Aborted', 'AbortError');
	const cached = await readCached(path);
	if (cached) {
		opts.onProgress?.(cached.byteLength, cached.byteLength, true);
		return cached;
	}
	const key = keyPrefix + path;
	const existing = inflight.get(key);
	if (existing) {
		if (opts.onProgress) {
			existing.listeners.add(opts.onProgress);
			if (existing.last) opts.onProgress(existing.last[0], existing.last[1], false);
		}
		try {
			return (await raceAbort(existing.promise, opts.signal)).slice(0);
		} finally {
			if (opts.onProgress) existing.listeners.delete(opts.onProgress);
		}
	}
	const listeners = new Set<ProgressFn>();
	if (opts.onProgress) listeners.add(opts.onProgress);
	const entry: InflightAsset = {
		listeners,
		promise: Promise.resolve(new ArrayBuffer(0))
	};
	entry.promise = (async () => {
		const raw = await downloadFromSources(path, {
			...opts,
			onProgress: (loaded, total, cached) => {
				entry.last = [loaded, total];
				for (const fn of entry.listeners) fn(loaded, total, cached);
			}
		});
		if (opts.ghost) memoryCache.set(key, raw.slice(0));
		else await writeCached(path, raw);
		return raw;
	})();
	inflight.set(key, entry);
	try {
		return (await entry.promise).slice(0);
	} finally {
		inflight.delete(key);
	}
}

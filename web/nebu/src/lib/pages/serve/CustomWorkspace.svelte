<script lang="ts">
	import { Code } from '@connectrpc/connect';
	import { NeoButton } from '#lib/neo/buttons/index.js';
	import { NeoInput } from '#lib/neo/inputs/index.js';
	import { isCancel, isCode, reason, rpc } from '#lib/api/transport.js';
	import { bytes, num, plural } from '#lib/format.js';
	import type { CustomRuntimeFile } from '#lib/proto/nebu/v1/custom_pb.js';
	import { toast } from '#lib/shell/notify.svelte.js';
	import CopyButton from '#lib/ui/CopyButton.svelte';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import Stack from '#lib/ui/layout/Stack.svelte';
	import ArrowClockwiseIcon from 'phosphor-svelte/lib/ArrowClockwiseIcon';
	import ArrowUpIcon from 'phosphor-svelte/lib/ArrowUpIcon';
	import CaretRightIcon from 'phosphor-svelte/lib/CaretRightIcon';
	import DownloadSimpleIcon from 'phosphor-svelte/lib/DownloadSimpleIcon';
	import FileCodeIcon from 'phosphor-svelte/lib/FileCodeIcon';
	import FileIcon from 'phosphor-svelte/lib/FileIcon';
	import FilesIcon from 'phosphor-svelte/lib/FilesIcon';
	import FolderIcon from 'phosphor-svelte/lib/FolderIcon';
	import PlusIcon from 'phosphor-svelte/lib/PlusIcon';
	import TrashIcon from 'phosphor-svelte/lib/TrashIcon';
	import UploadSimpleIcon from 'phosphor-svelte/lib/UploadSimpleIcon';

	const PAGE_SIZE = 200;
	const EDITOR_MAX_BYTES = 512 * 1024;
	const DOWNLOAD_MAX_BYTES = 64 * 1024 * 1024;
	const UPLOAD_MAX_BYTES = 256 * 1024 * 1024;
	const CODE_EXTS = new Set(['sh', 'bash', 'zsh', 'py', 'js', 'ts', 'json', 'yaml', 'yml', 'toml', 'ini', 'cfg', 'conf', 'env', 'go', 'rs', 'c', 'h', 'cpp', 'md', 'txt', 'xml', 'html', 'css', 'sql', 'properties']);

	let {
		kind,
		targetId,
		readOnly = false
	}: {
		kind: 'runtime' | 'slot';
		targetId: string;
		readOnly?: boolean;
	} = $props();

	let root = $state('');
	let currentDir = $state('');
	let query = $state('');
	let searchAll = $state(false);
	let files = $state.raw<CustomRuntimeFile[]>([]);
	let nextCursor = $state('');
	let total = $state(0);
	let truncated = $state(false);
	let loading = $state(false);
	let loadingMore = $state(false);
	let errText = $state('');
	let reloadNonce = $state(0);

	let editingPath = $state('');
	let editingText = $state('');
	let editingSavedText = $state('');
	let editingExec = $state(false);
	let editingSavedExec = $state(false);
	let editingBinary = $state(false);
	let editingTruncated = $state(false);
	let editingTotalBytes = $state(0n);
	let loadingFile = $state(false);
	let saving = $state(false);

	let newPath = $state('');
	let uploading = $state(false);
	let fileInput = $state<HTMLInputElement | undefined>(undefined);
	let downloadingPath = $state('');

	let deleteTarget = $state<CustomRuntimeFile | undefined>(undefined);
	let deleteOpen = $state(false);
	let deleting = $state(false);

	let listCtrl: AbortController | undefined;
	let listSeq = 0;
	let readCtrl: AbortController | undefined;
	let readSeq = 0;
	let scopeKey = '';

	const crumbs = $derived(currentDir ? currentDir.split('/').filter(Boolean) : []);
	const effectiveRecursive = $derived(searchAll && query.trim() !== '');
	const editorDirty = $derived(!editingBinary && !editingTruncated && (editingText !== editingSavedText || editingExec !== editingSavedExec));
	const summaryText = $derived.by(() => {
		if (loading && files.length === 0) return '';
		if (files.length === 0) return '';
		if (total > 0 && total > files.length) return `Showing ${num(files.length)} of ${num(total)} items`;
		if (nextCursor) return `Showing ${num(files.length)}+ items`;
		return plural(files.length, 'item');
	});

	function decodeUtf8(data: Uint8Array, isTruncated: boolean): string | null {
		for (let i = 0; i < data.length; i++) {
			if (data[i] === 0) return null;
		}
		let slice = data;
		if (isTruncated && slice.length > 0) {
			// Drop any partial UTF-8 sequence split at the byte cap boundary.
			let end = slice.length;
			let cont = 0;
			while (end > 0 && cont < 3 && (slice[end - 1]! & 0xc0) === 0x80) {
				end--;
				cont++;
			}
			if (end > 0) {
				const lead = slice[end - 1]!;
				const need = lead >= 0xf0 ? 4 : lead >= 0xe0 ? 3 : lead >= 0xc0 ? 2 : 1;
				if (need > 1 && cont + 1 < need) end--;
			}
			slice = slice.subarray(0, end);
		}
		try {
			return new TextDecoder('utf-8', { fatal: true }).decode(slice);
		} catch {
			return null;
		}
	}

	function isCodeFile(path: string, executable: boolean): boolean {
		if (executable) return true;
		const dot = path.lastIndexOf('.');
		if (dot < 0) return false;
		return CODE_EXTS.has(path.slice(dot + 1).toLowerCase());
	}

	function displayName(f: CustomRuntimeFile): string {
		if (effectiveRecursive) {
			if (currentDir && f.path.startsWith(`${currentDir}/`)) return f.path.slice(currentDir.length + 1);
			return f.path;
		}
		const idx = f.path.lastIndexOf('/');
		return idx >= 0 ? f.path.slice(idx + 1) : f.path;
	}

	function resolveTargetPath(raw: string): string {
		const cleaned = raw.trim().replace(/^\/+|\/+$/g, '');
		if (!cleaned) return '';
		if (!currentDir) return cleaned;
		if (cleaned === currentDir || cleaned.startsWith(`${currentDir}/`)) return cleaned;
		return `${currentDir}/${cleaned}`;
	}

	function closeEditor() {
		readCtrl?.abort();
		readCtrl = undefined;
		readSeq++;
		editingPath = '';
		editingText = '';
		editingSavedText = '';
		editingExec = false;
		editingSavedExec = false;
		editingBinary = false;
		editingTruncated = false;
		editingTotalBytes = 0n;
		loadingFile = false;
	}

	async function fetchPage(opts: {
		kind: 'runtime' | 'slot';
		targetId: string;
		prefix: string;
		query: string;
		recursive: boolean;
		cursor: string;
		append: boolean;
		signal: AbortSignal;
		seq: number;
	}) {
		if (opts.append) loadingMore = true;
		else loading = true;
		errText = '';
		try {
			const res =
				opts.kind === 'runtime'
					? await rpc.custom.listRuntimeFiles(
							{
								runtimeId: opts.targetId,
								prefix: opts.prefix,
								query: opts.query,
								recursive: opts.recursive,
								cursor: opts.cursor,
								limit: PAGE_SIZE
							},
							{ signal: opts.signal }
						)
					: await rpc.custom.listSlotFiles(
							{
								slotId: opts.targetId,
								prefix: opts.prefix,
								query: opts.query,
								recursive: opts.recursive,
								cursor: opts.cursor,
								limit: PAGE_SIZE
							},
							{ signal: opts.signal }
						);
			if (opts.seq !== listSeq) return;
			root = res.root;
			files = opts.append ? [...files, ...res.files] : res.files;
			nextCursor = res.nextCursor;
			total = res.total;
			truncated = res.truncated;
		} catch (err) {
			if (opts.seq !== listSeq || isCancel(err)) return;
			if (!opts.append) {
				files = [];
				nextCursor = '';
				total = 0;
				truncated = false;
			}
			errText = isCode(err, Code.NotFound) && opts.prefix ? `Directory "${opts.prefix}" no longer exists.` : reason(err);
		} finally {
			if (opts.seq === listSeq) {
				loading = false;
				loadingMore = false;
			}
		}
	}

	// Reset browser state whenever the target runtime or slot changes.
	$effect(() => {
		const key = `${kind}:${targetId}`;
		if (key === scopeKey) return;
		scopeKey = key;
		currentDir = '';
		query = '';
		searchAll = false;
		files = [];
		root = '';
		nextCursor = '';
		total = 0;
		truncated = false;
		errText = '';
		newPath = '';
		closeEditor();
	});

	// Load current directory page on navigation, filter change, or explicit refresh.
	$effect(() => {
		const k = kind;
		const id = targetId;
		const dir = currentDir;
		const q = query.trim();
		const rec = effectiveRecursive;
		void reloadNonce;
		if (!id || !k) return;

		listCtrl?.abort();
		const ctrl = new AbortController();
		listCtrl = ctrl;
		const seq = ++listSeq;

		void fetchPage({
			kind: k,
			targetId: id,
			prefix: dir,
			query: q,
			recursive: rec,
			cursor: '',
			append: false,
			signal: ctrl.signal,
			seq
		});

		return () => {
			ctrl.abort();
		};
	});

	// Cancel any in-flight list or file read when unmounting.
	$effect(() => () => {
		listCtrl?.abort();
		readCtrl?.abort();
	});

	function refresh() {
		reloadNonce++;
	}

	function navigate(dir: string) {
		if (dir === currentDir) return;
		currentDir = dir;
		if (!searchAll) query = '';
	}

	function loadMore() {
		if (!nextCursor || loading || loadingMore || !targetId) return;
		listCtrl?.abort();
		const ctrl = new AbortController();
		listCtrl = ctrl;
		const seq = ++listSeq;
		void fetchPage({
			kind,
			targetId,
			prefix: currentDir,
			query: query.trim(),
			recursive: effectiveRecursive,
			cursor: nextCursor,
			append: true,
			signal: ctrl.signal,
			seq
		});
	}

	async function openFile(f: CustomRuntimeFile) {
		if (f.dir) {
			navigate(f.path);
			return;
		}
		readCtrl?.abort();
		const ctrl = new AbortController();
		readCtrl = ctrl;
		const seq = ++readSeq;
		editingPath = f.path;
		loadingFile = true;
		editingBinary = false;
		editingTruncated = false;
		editingTotalBytes = f.sizeBytes;
		try {
			const res =
				kind === 'runtime'
					? await rpc.custom.readRuntimeFile({ runtimeId: targetId, path: f.path, maxBytes: BigInt(EDITOR_MAX_BYTES) }, { signal: ctrl.signal })
					: await rpc.custom.readSlotFile({ slotId: targetId, path: f.path, maxBytes: BigInt(EDITOR_MAX_BYTES) }, { signal: ctrl.signal });
			if (seq !== readSeq) return;
			editingPath = res.path;
			editingExec = res.executable;
			editingSavedExec = res.executable;
			editingTruncated = res.truncated;
			editingTotalBytes = res.totalBytes;
			const decoded = decodeUtf8(res.content, res.truncated);
			if (decoded === null) {
				editingText = '';
				editingSavedText = '';
				editingBinary = true;
			} else {
				editingText = decoded;
				editingSavedText = decoded;
				editingBinary = false;
			}
		} catch (err) {
			if (seq !== readSeq || isCancel(err)) return;
			closeEditor();
			toast.error('Could not read file', reason(err));
		} finally {
			if (seq === readSeq) loadingFile = false;
		}
	}

	async function saveFile() {
		const targetPath = editingPath.trim();
		if (!targetPath || readOnly || editingBinary || editingTruncated || saving) return;
		saving = true;
		try {
			const data = new TextEncoder().encode(editingText);
			if (kind === 'runtime') {
				await rpc.custom.putRuntimeFile({ runtimeId: targetId, path: targetPath, content: data, executable: editingExec });
			} else {
				await rpc.custom.putSlotFile({ slotId: targetId, path: targetPath, content: data, executable: editingExec });
			}
			editingSavedText = editingText;
			editingSavedExec = editingExec;
			editingTotalBytes = BigInt(data.byteLength);
			toast.success(`Saved ${targetPath}`);
			refresh();
		} catch (err) {
			toast.error('Save failed', reason(err));
		} finally {
			saving = false;
		}
	}

	async function downloadFile(f: CustomRuntimeFile) {
		if (f.dir || downloadingPath) return;
		if (f.sizeBytes > BigInt(DOWNLOAD_MAX_BYTES)) {
			toast.error(
				'File exceeds browser download limit',
				`${f.path} is ${bytes(f.sizeBytes)} (limit ${bytes(DOWNLOAD_MAX_BYTES)}). Read it directly on disk${root ? ` under ${root}` : ''}.`
			);
			return;
		}
		downloadingPath = f.path;
		try {
			const res =
				kind === 'runtime'
					? await rpc.custom.readRuntimeFile({ runtimeId: targetId, path: f.path, maxBytes: BigInt(DOWNLOAD_MAX_BYTES) })
					: await rpc.custom.readSlotFile({ slotId: targetId, path: f.path, maxBytes: BigInt(DOWNLOAD_MAX_BYTES) });
			if (res.truncated) {
				toast.error('Download aborted', `${f.path} exceeded the ${bytes(DOWNLOAD_MAX_BYTES)} transfer limit.`);
				return;
			}
			const copy = new Uint8Array(res.content);
			const blob = new Blob([copy]);
			const url = URL.createObjectURL(blob);
			const a = document.createElement('a');
			a.href = url;
			a.download = f.path.split('/').pop() || 'file';
			a.click();
			URL.revokeObjectURL(url);
		} catch (err) {
			toast.error('Download failed', reason(err));
		} finally {
			downloadingPath = '';
		}
	}

	function askDelete(f: CustomRuntimeFile) {
		deleteTarget = f;
		deleteOpen = true;
	}

	async function confirmDelete() {
		const target = deleteTarget;
		if (!target || deleting || readOnly) return;
		deleting = true;
		try {
			if (kind === 'runtime') {
				await rpc.custom.deleteRuntimeFile({ runtimeId: targetId, path: target.path });
			} else {
				await rpc.custom.deleteSlotFile({ slotId: targetId, path: target.path });
			}
			if (editingPath === target.path || editingPath.startsWith(`${target.path}/`)) closeEditor();
			deleteOpen = false;
			deleteTarget = undefined;
			toast.success(`Deleted ${target.path}`);
			refresh();
		} catch (err) {
			toast.error('Delete failed', reason(err));
		} finally {
			deleting = false;
		}
	}

	async function onUpload(e: Event) {
		const input = e.currentTarget as HTMLInputElement;
		const list = input.files;
		if (!list || list.length === 0 || readOnly) return;
		const chosen = Array.from(list);
		const oversize = chosen.find((file) => file.size > UPLOAD_MAX_BYTES);
		if (oversize) {
			toast.error('File too large', `${oversize.name} is ${bytes(oversize.size)} (max ${bytes(UPLOAD_MAX_BYTES)}).`);
			input.value = '';
			return;
		}
		uploading = true;
		try {
			const sub = resolveTargetPath(newPath);
			for (const file of chosen) {
				const buf = new Uint8Array(await file.arrayBuffer());
				const rel = sub ? `${sub}/${file.name}` : currentDir ? `${currentDir}/${file.name}` : file.name;
				if (kind === 'runtime') {
					await rpc.custom.putRuntimeFile({ runtimeId: targetId, path: rel, content: buf, executable: file.name.endsWith('.sh') });
				} else {
					await rpc.custom.putSlotFile({ slotId: targetId, path: rel, content: buf, executable: file.name.endsWith('.sh') });
				}
			}
			toast.success(`Uploaded ${plural(chosen.length, 'file')}`);
			input.value = '';
			refresh();
		} catch (err) {
			toast.error('Upload failed', reason(err));
		} finally {
			uploading = false;
		}
	}

	function startNewFile() {
		const p = resolveTargetPath(newPath);
		if (!p) return;
		readCtrl?.abort();
		readSeq++;
		loadingFile = false;
		editingPath = p;
		editingText = '';
		editingSavedText = '';
		editingExec = p.endsWith('.sh');
		editingSavedExec = editingExec;
		editingBinary = false;
		editingTruncated = false;
		editingTotalBytes = 0n;
		newPath = '';
	}

	function onEditorKeydown(e: KeyboardEvent) {
		if ((e.metaKey || e.ctrlKey) && e.key.toLowerCase() === 's') {
			e.preventDefault();
			void saveFile();
		}
	}
</script>

<Stack gap={12}>
	{#if root}
		<div class="root-line">
			<span class="label">Directory</span>
			<code class="root-path">{root}</code>
			<CopyButton text={root} label="Copy directory path" />
		</div>
	{/if}

	{#if !readOnly}
		<div class="toolbar dense">
			<div class="path-box">
				<NeoInput
					bind:value={newPath}
					elevation={-1}
					floating={false}
					clearable
					placeholder={currentDir ? `New file or subfolder in ${currentDir}/` : 'New file (e.g. start.sh) or upload subfolder'}
					aria-label="New file path or upload subfolder"
					onkeydown={(e: KeyboardEvent) => {
						if (e.key === 'Enter' && newPath.trim()) {
							e.preventDefault();
							startNewFile();
						}
					}}
				/>
			</div>
			<NeoButton elevation={2} onclick={startNewFile} disabled={!newPath.trim()}>
				{#snippet icon()}<PlusIcon size={15} />{/snippet}
				New file
			</NeoButton>
			<NeoButton class="primary" elevation={2} loading={uploading} onclick={() => fileInput?.click()}>
				{#snippet icon()}<UploadSimpleIcon size={15} />{/snippet}
				Upload
			</NeoButton>
			<input bind:this={fileInput} type="file" multiple style="display:none" onchange={onUpload} />
		</div>
	{/if}

	<div class="nav-bar dense">
		<div class="crumbs" aria-label="Workspace path">
			<button type="button" class="crumb" class:current={crumbs.length === 0} onclick={() => navigate('')}>
				<FolderIcon size={14} />
				<span>/</span>
			</button>
			{#each crumbs as seg, i (i)}
				<span class="sep" aria-hidden="true"><CaretRightIcon size={12} /></span>
				<button type="button" class="crumb" class:current={i === crumbs.length - 1} onclick={() => navigate(crumbs.slice(0, i + 1).join('/'))}>
					{seg}
				</button>
			{/each}
		</div>
		<div class="nav-controls">
			<SearchBox bind:value={query} label={currentDir ? `Filter ${crumbs[crumbs.length - 1]}` : 'Filter files'} width="13rem" />
			{#if query.trim() !== ''}
				<label class="scope-toggle">
					<input type="checkbox" bind:checked={searchAll} />
					<span>Subfolders</span>
				</label>
			{/if}
			<NeoButton text aria-label="Refresh directory" title="Refresh" loading={loading && files.length > 0} onclick={refresh}>
				{#snippet icon()}<ArrowClockwiseIcon size={16} />{/snippet}
			</NeoButton>
		</div>
	</div>

	{#if errText}
		<div class="error-banner">
			<p class="error-text">{errText}</p>
			{#if currentDir}
				<NeoButton text onclick={() => navigate('')}>Back to root</NeoButton>
			{/if}
		</div>
	{:else if loading && files.length === 0}
		<Skeleton rows={5} dot={false} primary="28ch" secondary={false} facts={1} menu={false} />
	{:else if files.length === 0 && !currentDir && !query.trim()}
		<Empty
			icon={FilesIcon}
			text="No files yet"
			hint={readOnly ? 'This directory is read-only.' : 'Drop files directly into the directory on disk, upload binaries, or create a file above.'}
		/>
	{:else}
		<div class="browser">
			<div class="browser-head" aria-hidden="true">
				<span class="head-name">Name</span>
				<span class="head-size">Size</span>
				<span class="head-act"></span>
			</div>
			<div class="browser-body">
				{#if currentDir && !effectiveRecursive}
					<div class="row parent-row">
						<button type="button" class="entry dir" onclick={() => navigate(crumbs.slice(0, -1).join('/'))}>
							<span class="icon"><ArrowUpIcon size={15} /></span>
							<span class="name mono">..</span>
						</button>
						<span class="size muted"></span>
						<span class="row-actions"></span>
					</div>
				{/if}
				{#if files.length === 0}
					<div class="empty-dir">
						<span class="secondary">{query.trim() ? `No matches for "${query.trim()}"` : 'This folder is empty.'}</span>
					</div>
				{:else}
					{#each files as f (f.path)}
						<div class="row" class:selected={editingPath === f.path}>
							<button type="button" class="entry" class:dir={f.dir} onclick={() => void openFile(f)}>
								<span class="icon">
									{#if f.dir}
										<FolderIcon size={16} />
									{:else if isCodeFile(f.path, f.executable)}
										<FileCodeIcon size={16} />
									{:else}
										<FileIcon size={16} />
									{/if}
								</span>
								<span class="name mono" title={f.path}>{displayName(f)}{f.dir ? '/' : ''}</span>
								{#if !f.dir && f.executable}
									<span class="exec-tag mono">+x</span>
								{/if}
							</button>
							<span class="size">{f.dir ? '—' : bytes(f.sizeBytes)}</span>
							<span class="row-actions">
								{#if !f.dir}
									<NeoButton
										text
										aria-label={`Download ${f.path}`}
										title="Download"
										loading={downloadingPath === f.path}
										disabled={downloadingPath !== '' && downloadingPath !== f.path}
										onclick={() => void downloadFile(f)}
									>
										{#snippet icon()}<DownloadSimpleIcon size={15} />{/snippet}
									</NeoButton>
								{/if}
								{#if !readOnly}
									<NeoButton text class="danger" aria-label={`Delete ${f.path}`} title="Delete" onclick={() => askDelete(f)}>
										{#snippet icon()}<TrashIcon size={15} />{/snippet}
									</NeoButton>
								{/if}
							</span>
						</div>
					{/each}
				{/if}
			</div>
			{#if summaryText || truncated}
				<div class="browser-foot">
					{#if summaryText}<span class="caption">{summaryText}</span>{/if}
					{#if truncated}
						<span class="caption warning-text">Scan capped at 50,000 entries — open a subfolder or refine your filter.</span>
					{/if}
				</div>
			{/if}
		</div>
		<LoadMore next={nextCursor} loading={loadingMore} onmore={loadMore} />
	{/if}

	{#if editingPath}
		<div class="editor">
			<div class="editor-head">
				<div class="editor-title">
					<code class="mono">{editingPath}</code>
					{#if !loadingFile && editingTotalBytes > 0n}
						<span class="caption">{bytes(editingTotalBytes)}</span>
					{/if}
					{#if editorDirty}
						<span class="caption warning-text">unsaved</span>
					{/if}
				</div>
				<div class="editor-btns">
					{#if !readOnly && !loadingFile && !editingBinary && !editingTruncated}
						<label class="exec-toggle">
							<input type="checkbox" bind:checked={editingExec} />
							<span>executable</span>
						</label>
						<NeoButton class="primary" elevation={2} loading={saving} disabled={!editorDirty} onclick={() => void saveFile()}>
							Save
						</NeoButton>
					{/if}
					<NeoButton text onclick={closeEditor}>Close</NeoButton>
				</div>
			</div>
			{#if loadingFile}
				<Skeleton kind="text" rows={4} />
			{:else if editingBinary}
				<p class="secondary">
					Binary file ({bytes(editingTotalBytes)}) — use Download to inspect or Upload to replace.
				</p>
			{:else}
				{#if editingTruncated}
					<p class="caption warning-text">
						Preview truncated to the first {bytes(EDITOR_MAX_BYTES)} of {bytes(editingTotalBytes)}. Saving is disabled so the full file is never truncated.
					</p>
				{/if}
				<textarea
					class="screen code-box"
					rows={14}
					bind:value={editingText}
					readonly={readOnly || editingTruncated}
					spellcheck="false"
					onkeydown={onEditorKeydown}
				></textarea>
			{/if}
		</div>
	{/if}
</Stack>

<Dialog
	bind:open={deleteOpen}
	title={deleteTarget?.dir ? 'Delete folder' : 'Delete file'}
	confirm="Delete"
	danger
	busy={deleting}
	onconfirm={confirmDelete}
	onclose={() => (deleteTarget = undefined)}
>
	{#if deleteTarget}
		<p class="secondary">
			Delete <code class="mono">{deleteTarget.path}</code>?
			{#if deleteTarget.dir}
				This permanently removes the folder and everything inside it.
			{/if}
		</p>
	{/if}
</Dialog>

<style>
	.root-line {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
	}
	.root-path {
		flex: 1 1 auto;
		min-width: 0;
		overflow-wrap: anywhere;
		color: var(--nebu-text-muted);
	}
	.toolbar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		flex-wrap: wrap;
	}
	.path-box {
		flex: 1 1 16rem;
		min-width: 0;
	}
	.path-box :global(.neo-input-group) {
		width: 100%;
	}
	.nav-bar {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		justify-content: space-between;
		flex-wrap: wrap;
	}
	.crumbs {
		display: flex;
		flex-wrap: wrap;
		gap: 2px;
		align-items: center;
		min-width: 0;
		font-size: var(--nebu-text-secondary);
	}
	.crumb {
		display: inline-flex;
		gap: 4px;
		align-items: center;
		padding: 3px 6px;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		background: none;
		border: 0;
		border-radius: 4px;
		cursor: pointer;
	}
	.crumb:hover {
		color: var(--neo-text-color);
		background: var(--nebu-surface-sunken);
	}
	.crumb.current {
		color: var(--neo-text-color);
		font-weight: 500;
	}
	.sep {
		display: inline-flex;
		color: var(--nebu-text-faint);
	}
	.nav-controls {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		flex-wrap: wrap;
	}
	.scope-toggle {
		display: inline-flex;
		gap: 6px;
		align-items: center;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		white-space: nowrap;
		cursor: pointer;
	}
	.error-banner {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
		justify-content: space-between;
		padding: var(--nebu-space-3);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		background: var(--nebu-surface-sunken);
	}
	.browser {
		display: flex;
		flex-direction: column;
		min-width: 0;
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		overflow: hidden;
	}
	.browser-head {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		min-height: 32px;
		padding: 0 var(--nebu-space-3);
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		background: var(--nebu-surface-sunken);
		border-bottom: 1px solid var(--nebu-border);
	}
	.head-name {
		flex: 1 1 auto;
		min-width: 0;
	}
	.head-size {
		flex: 0 0 8ch;
		text-align: right;
	}
	.head-act {
		flex: 0 0 64px;
	}
	.browser-body {
		max-height: 24rem;
		overflow-y: auto;
	}
	.row {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
		min-height: 36px;
		padding: 2px var(--nebu-space-2) 2px var(--nebu-space-3);
		border-bottom: 1px solid var(--nebu-border);
	}
	.row:last-child {
		border-bottom: 0;
	}
	.row:hover {
		background: var(--neo-background-color-hover);
	}
	.row.selected {
		background: color-mix(in srgb, var(--neo-color-primary) 9%, transparent);
	}
	.entry {
		display: flex;
		flex: 1 1 auto;
		gap: var(--nebu-space-2);
		align-items: center;
		min-width: 0;
		padding: 4px 0;
		font: inherit;
		color: inherit;
		text-align: left;
		background: none;
		border: 0;
		cursor: pointer;
	}
	.entry.dir .name {
		font-weight: 500;
	}
	.entry:hover .name {
		color: var(--neo-color-primary);
	}
	.icon {
		display: inline-flex;
		flex: 0 0 auto;
		color: var(--nebu-text-muted);
	}
	.entry.dir .icon {
		color: var(--neo-color-primary);
	}
	.name {
		flex: 0 1 auto;
		min-width: 0;
		overflow: hidden;
		text-overflow: ellipsis;
		white-space: nowrap;
	}
	.exec-tag {
		flex: 0 0 auto;
		padding: 0 4px;
		font-size: 11px;
		color: var(--neo-color-success);
		border: 1px solid color-mix(in srgb, var(--neo-color-success) 35%, transparent);
		border-radius: 4px;
	}
	.size {
		flex: 0 0 8ch;
		font-family: var(--nebu-font-mono);
		font-size: var(--nebu-text-caption);
		font-variant-numeric: tabular-nums;
		color: var(--nebu-text-muted);
		text-align: right;
		white-space: nowrap;
	}
	.row-actions {
		display: inline-flex;
		flex: 0 0 64px;
		gap: 2px;
		justify-content: flex-end;
		align-items: center;
	}
	.row-actions :global(.neo-button) {
		--neo-btn-padding-empty: 4px;
	}
	.empty-dir {
		padding: var(--nebu-space-4) var(--nebu-space-3);
		text-align: center;
	}
	.browser-foot {
		display: flex;
		gap: var(--nebu-space-3);
		align-items: center;
		justify-content: space-between;
		flex-wrap: wrap;
		padding: 6px var(--nebu-space-3);
		background: var(--nebu-surface-sunken);
		border-top: 1px solid var(--nebu-border);
	}
	.editor {
		display: flex;
		flex-direction: column;
		gap: var(--nebu-space-2);
		padding: var(--nebu-space-3);
		border: 1px solid var(--nebu-border);
		border-radius: var(--neo-border-radius);
		background: var(--nebu-surface-sunken);
	}
	.editor-head {
		display: flex;
		justify-content: space-between;
		align-items: center;
		gap: var(--nebu-space-2);
		flex-wrap: wrap;
	}
	.editor-title {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: baseline;
		min-width: 0;
		overflow-wrap: anywhere;
	}
	.editor-btns {
		display: flex;
		gap: var(--nebu-space-2);
		align-items: center;
	}
	.exec-toggle {
		display: inline-flex;
		align-items: center;
		gap: 6px;
		font-size: var(--nebu-text-caption);
		color: var(--nebu-text-muted);
		cursor: pointer;
	}
	.code-box {
		width: 100%;
		box-sizing: border-box;
		padding: var(--nebu-space-2) var(--nebu-space-3);
		resize: vertical;
	}
</style>

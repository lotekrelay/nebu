<script lang="ts">
	import { onMount } from 'svelte';
	import { goto } from '$app/navigation';
	import { page } from '$app/state';
	import { ListQuery } from '#lib/api/list.svelte.js';
	import { Code } from '@connectrpc/connect';
	import { isCode, reason, rpc } from '#lib/api/transport.js';
	import { bytes, plural } from '#lib/format.js';
	import { live, modelKey } from '#lib/live/events.svelte.js';
	import { CustomModelMode } from '#lib/proto/nebu/v1/custom_pb.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { ModelSort, type StoredModel } from '#lib/proto/nebu/v1/store_pb.js';
	import { catalog } from '#lib/state/catalog.svelte.js';
	import Dialog from '#lib/ui/Dialog.svelte';
	import Empty from '#lib/ui/Empty.svelte';
	import List from '#lib/ui/List.svelte';
	import ListRow from '#lib/ui/ListRow.svelte';
	import LoadMore from '#lib/ui/LoadMore.svelte';
	import OriginLink from '#lib/ui/OriginLink.svelte';
	import PageTabs, { type Tab } from '#lib/ui/PageTabs.svelte';
	import RowAction from '#lib/ui/RowAction.svelte';
	import SearchBox from '#lib/ui/SearchBox.svelte';
	import Skeleton from '#lib/ui/Skeleton.svelte';
	import StateWord from '#lib/ui/StateWord.svelte';
	import Str from '#lib/ui/Str.svelte';
	import MultiSelect from '#lib/ui/fields/MultiSelect.svelte';
	import Path from '#lib/ui/fields/Path.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Card from '#lib/ui/layout/Card.svelte';
	import PageHeader from '#lib/ui/layout/PageHeader.svelte';
	import PanelHeader from '#lib/ui/layout/PanelHeader.svelte';
	import Sheet from '#lib/ui/layout/Sheet.svelte';
	import { repoPath } from '#lib/pages/discover/discover.js';

	import ModelPanel from '#lib/pages/models/ModelPanel.svelte';
	import StoreCard from '#lib/pages/models/StoreCard.svelte';
	import { Contexts } from '#lib/pages/models/context.svelte.js';
	import {
		canLaunchModel,
		categoryKinds,
		exportModel,
		isComponent,
		isModelCategory,
		kindLabel,
		matchesCategory,
		modelCategoryOrder,
		modelKeyOf,
		modelLaunchHref,
		modelPath,
		modelSummary,
		removeModel,
		sameModel,
		verifyModel,
		type ModelCategory
	} from '#lib/pages/models/models.js';
	import { modelsTabs } from '#lib/pages/models/tabs.js';
	import { terminal } from '#lib/pages/serve/serve.js';
	import CloudArrowDownIcon from 'phosphor-svelte/lib/CloudArrowDownIcon';
	import CubeIcon from 'phosphor-svelte/lib/CubeIcon';
	import MagnifyingGlassIcon from 'phosphor-svelte/lib/MagnifyingGlassIcon';
	import SortAscendingIcon from 'phosphor-svelte/lib/SortAscendingIcon';
	import WarningIcon from 'phosphor-svelte/lib/WarningIcon';

	let { sourceId = '', repo = '', group = '' }: { sourceId?: string; repo?: string; group?: string } = $props();

	type Repo = { sourceId: string; repo: string; models: StoredModel[]; bytes: bigint };
	type ListParams = { query: string; category: ModelCategory; formatIds: string[]; runtimeIds: string[]; sort: ModelSort };

	const initialParams = page.url.searchParams;
	const initCat = initialParams.get('category');
	const initSort = Number(initialParams.get('sort'));
	const validSorts = new Set<ModelSort>([ModelSort.LAST_USED, ModelSort.PULLED, ModelSort.SIZE, ModelSort.NAME]);

	let query = $state(initialParams.get('q') ?? '');
	let category = $state<ModelCategory>(isModelCategory(initCat) ? initCat : 'all');
	let formatIds = $state<string[]>((initialParams.get('format') ?? '').split(',').filter(Boolean));
	let runtimeIds = $state<string[]>((initialParams.get('runtime') ?? '').split(',').filter(Boolean));
	let sort = $state<ModelSort>(validSorts.has(initSort as ModelSort) ? (initSort as ModelSort) : ModelSort.LAST_USED);
	let tab = $state('about');
	let collect = $state(true);
	let exporting = $state<StoredModel | undefined>(undefined);
	let exportOpen = $state(false);
	let exportDir = $state('');
	let exportBusy = $state(false);
	let fetched = $state<StoredModel | undefined>(undefined);
	let fetchError = $state('');
	// Whether the daemon answered that the model is not in the store, as against failing to answer
	let absent = $state(false);
	let fetchTry = $state(0);
	const contexts = new Contexts();

	onMount(() => {
		void catalog.loadRuntimes().catch(() => {});
	});

	const list = new ListQuery<StoredModel, ListParams>(
		async (p, cursor, limit, signal) => {
			const res = await rpc.store.listModels(
				{
					query: p.query,
					kinds: categoryKinds(p.category),
					formatIds: p.formatIds,
					runtimeIds: p.runtimeIds,
					sort: p.sort,
					byRepo: true,
					cursor,
					limit
				},
				{ signal }
			);
			return { items: res.models, next: res.nextCursor };
		},
		[EventKind.MODEL, EventKind.STORE, EventKind.INSTANCE, EventKind.CUSTOM_RUNTIME]
	);

	$effect(() => {
		void list.load({
			query,
			category,
			formatIds: [...formatIds],
			runtimeIds: [...runtimeIds],
			sort
		});
	});

	function filterSearch(): string {
		const sp = new URLSearchParams();
		if (category !== 'all') sp.set('category', category);
		if (query) sp.set('q', query);
		if (formatIds.length) sp.set('format', formatIds.join(','));
		if (runtimeIds.length) sp.set('runtime', runtimeIds.join(','));
		if (sort !== ModelSort.LAST_USED) sp.set('sort', String(sort));
		const s = sp.toString();
		return s ? `?${s}` : '';
	}

	// Keep collection tabs and filters in the URL so navigating to/from a model preserves the current view.
	$effect(() => {
		const want = filterSearch();
		if (want !== location.search) {
			void goto(`${location.pathname}${want}`, { replace: true, shallow: true, reset: false });
		}
	});

	// Category counts from the live store snapshot, showing only categories that have models (plus All and the active tab).
	const allStored = $derived([...live.models.values()]);
	const categoryTabs = $derived.by((): Tab[] => {
		if (!live.ready) return [];
		const out: Tab[] = [];
		for (const c of modelCategoryOrder) {
			const count = c.id === 'all' ? allStored.length : allStored.filter((m) => matchesCategory(m, c.id)).length;
			if (c.id === 'all' || count > 0 || category === c.id) {
				out.push({ id: c.id, label: c.label, count });
			}
		}
		return out;
	});

	// Formats present across stored models (plus any currently selected filter values).
	const formatOptions = $derived.by(() => {
		const set = new Set<string>(formatIds);
		for (const m of allStored) if (m.formatId) set.add(m.formatId);
		return [...set].sort().map((id) => ({ value: id, label: id }));
	});

	// Built-in runtimes with stored models plus model-accepting custom runtimes.
	const runtimeOptions = $derived.by(() => {
		let usedMask = 0;
		let hasNonComponent = false;
		for (const m of allStored) {
			usedMask |= m.runtimes;
			if (!isComponent(m)) hasNonComponent = true;
		}
		const seen = new Set<string>();
		const out: { value: string; label: string }[] = [];
		for (const rs of catalog.runtimes) {
			const rt = rs.runtime;
			if (!rt || rt.custom) continue;
			if ((rt.bit & usedMask) !== 0 || runtimeIds.includes(rt.id)) {
				seen.add(rt.id);
				out.push({ value: rt.id, label: rt.name || rt.id });
			}
		}
		for (const cr of live.customRuntimes.values()) {
			if (!cr.valid || cr.spec?.launch?.model === CustomModelMode.NONE) continue;
			if (hasNonComponent || runtimeIds.includes(cr.id)) {
				seen.add(cr.id);
				out.push({ value: cr.id, label: cr.spec?.name || cr.id });
			}
		}
		if (hasNonComponent || runtimeIds.includes('custom')) {
			if (!seen.has('custom')) out.push({ value: 'custom', label: 'Custom (Ad-hoc)' });
		}
		return out.sort((a, b) => a.label.localeCompare(b.label));
	});

	// The listed models under the repository each was pulled from, in the order the daemon answers
	const repos = $derived.by(() => {
		const out: Repo[] = [];
		for (const m of list.items) {
			const last = out[out.length - 1];
			if (last && last.sourceId === m.sourceId && last.repo === m.repo) {
				last.models.push(m);
				last.bytes += m.bytes;
			} else {
				out.push({ sourceId: m.sourceId, repo: m.repo, models: [m], bytes: m.bytes });
			}
		}
		return out;
	});

	const panelOpen = $derived(repo !== '');
	const key = $derived(modelKey({ sourceId, repo, group }));

	// The open model as GetModel answered it until the stream holds it
	$effect(() => {
		const ref = { sourceId, repo, group };
		void fetchTry;
		fetched = undefined;
		fetchError = '';
		absent = false;
		if (!ref.repo) return;
		const ac = new AbortController();
		rpc.store
			.getModel(ref, { signal: ac.signal })
			.then((res) => (fetched = res.model))
			.catch((err) => {
				if (ac.signal.aborted) return;
				absent = isCode(err, Code.NotFound);
				fetchError = reason(err);
			});
		return () => ac.abort();
	});

	const selected = $derived(panelOpen ? (live.ready ? live.models.get(key) : fetched) : undefined);
	const hasFilters = $derived(query !== '' || category !== 'all' || formatIds.length > 0 || runtimeIds.length > 0);
	const searchable = $derived(hasFilters || !live.ready || live.models.size > 0);
	const sorts = [
		{ value: ModelSort.LAST_USED, label: 'Last used' },
		{ value: ModelSort.PULLED, label: 'Pulled' },
		{ value: ModelSort.SIZE, label: 'Size' },
		{ value: ModelSort.NAME, label: 'Name' }
	];

	function runs(m: StoredModel): boolean {
		return [...live.instances.values()].some((i) => !terminal(i.state) && sameModel(i, m));
	}

	function open(m: StoredModel) {
		tab = 'about';
		void goto(`${modelPath(m)}${filterSearch()}`);
	}

	function closePanel() {
		void goto(`/models${filterSearch()}`);
	}

	function clearFilters() {
		query = '';
		category = 'all';
		formatIds = [];
		runtimeIds = [];
	}

	function startExport(m: StoredModel) {
		exporting = m;
		exportOpen = true;
	}

	async function submitExport() {
		if (!exporting) return;
		exportBusy = true;
		if (await exportModel(exporting, exportDir)) exportOpen = false;
		exportBusy = false;
	}

	async function remove(m: StoredModel) {
		if ((await removeModel(m, collect)) && selected && sameModel(selected, m)) closePanel();
	}
</script>

{#snippet collectSwitch()}
	<Switch bind:checked={collect} label="Delete its files" info="Files shared with other models are kept" compact />
{/snippet}

{#snippet sortIcon()}<SortAscendingIcon size={16} />{/snippet}

{#snippet tools()}
	<span class="search"><SearchBox bind:value={query} width="100%" /></span>
	{#if formatOptions.length > 1}
		<span class="filter"><MultiSelect bind:value={formatIds} options={formatOptions} label="Format" compact /></span>
	{/if}
	{#if runtimeOptions.length > 1}
		<span class="filter"><MultiSelect bind:value={runtimeIds} options={runtimeOptions} label="Runtime" compact /></span>
	{/if}
	<span class="sort"><Select bind:value={sort} options={sorts} icon={sortIcon} fit /></span>
{/snippet}

{#snippet storeHead()}
	<StoreCard />
{/snippet}

{#snippet modelRow(m: StoredModel)}
	{@const running = runs(m)}
	<ListRow
		lamp={running ? 'success' : 'muted'}
		shape={running ? 'filled' : 'hollow'}
		primary={m.group || m.formatId || 'model'}
		secondary={panelOpen ? undefined : modelSummary(m) || undefined}
		secondaryWidth="28ch"
		facts={[...(!panelOpen && m.formatId ? [{ value: m.formatId, mono: true }] : []), { value: bytes(m.bytes), mono: true }]}
		selected={selected !== undefined && sameModel(selected, m)}
		onclick={() => open(m)}
		menu={[
			{ label: 'Verify', onclick: () => verifyModel(m) },
			{ label: 'Export', onclick: () => startExport(m) },
			{ label: 'Remove', onclick: () => remove(m), confirm: `Remove ${m.repo} ${m.group}?`, confirmBody: collectSwitch, disabled: running, description: running ? 'running' : undefined, danger: true, divider: true }
		]}
	>
		{#snippet badges()}
			{#if category === 'all' && kindLabel(m) !== 'Language'}
				<StateWord label={kindLabel(m).toLowerCase()} lamp="muted" />
			{/if}
			{#if m.runtimes === 0 && !isComponent(m) && kindLabel(m) !== 'Custom' && kindLabel(m) !== 'Raw'}
				<StateWord label="custom" lamp="muted" />
			{/if}
		{/snippet}
		{#snippet action()}
			{#if canLaunchModel(m)}
				<RowAction
					href={modelLaunchHref(m, live.customRuntimes, live.slots.values(), live.instances.values())}
					label={m.runtimes ? 'Launch' : 'Launch with custom runtime'}
					play
				/>
			{/if}
		{/snippet}
	</ListRow>
{/snippet}

{#snippet listView()}
	<Card title="Models" flush tools={searchable ? tools : undefined}>
		{#if categoryTabs.length > 2}
			<div class="cat-tabs">
				<PageTabs tabs={categoryTabs} active={category} onchange={(id) => (category = id as ModelCategory)} />
			</div>
		{/if}
		{#if !list.settled}
			<Skeleton rows={4} primary="28ch" secondary={false} />
		{:else if list.error}
			<Empty icon={CubeIcon} text="Could not load models" hint={list.error} action="Retry" onclick={() => list.refresh()} />
		{:else if list.items.length === 0 && hasFilters}
			<Empty icon={MagnifyingGlassIcon} text="No models match" action="Clear filters" onclick={clearFilters} />
		{:else if list.items.length === 0}
			<Empty icon={CubeIcon} text="No models stored" action="Discover" href="/discover" primary />
		{:else}
			<List>
				{#each repos as r, i (`${r.sourceId}\n${r.repo}`)}
					<div class="repo" class:flush-top={categoryTabs.length > 2 && i === 0}>
						<OriginLink href={repoPath(r.sourceId, r.repo)}><Str value={r.repo} kind="repo" weight={500} /></OriginLink>
						{#if r.models.length > 1}
							<span class="repo-meta caption tabular">{plural(r.models.length, 'group')} · {bytes(r.bytes)}</span>
						{/if}
					</div>
					{#each r.models as m (modelKeyOf(m))}{@render modelRow(m)}{/each}
				{/each}
			</List>
			<LoadMore next={list.next} loading={list.loading} onmore={() => list.more()} />
		{/if}
	</Card>
{/snippet}

<PageHeader tabs={modelsTabs} active="library" />

<Sheet open={panelOpen} onclose={closePanel} head={storeHead} list={listView}>
	{#if selected}
		{#key key}
			<ModelPanel model={selected} {contexts} bind:tab onclose={closePanel} onexport={startExport} onremoved={closePanel} />
		{/key}
	{:else}
		<PanelHeader title={repo} kind="repo" subtitle={group || undefined} href={repoPath(sourceId, repo)} onclose={closePanel} />
		{#if absent || (!fetchError && live.ready)}
			<Empty icon={CloudArrowDownIcon} text="Not in the store" hint="{[repo, group].filter(Boolean).join(' ')} has not been pulled to this host" action="Find it to pull" href={repoPath(sourceId, repo)} primary />
		{:else if fetchError}
			<Empty icon={WarningIcon} text="The store did not respond" hint={fetchError} action="Retry" onclick={() => fetchTry++} />
		{:else}
			<Skeleton rows={6} kind="facts" />
		{/if}
	{/if}
</Sheet>

<Dialog bind:open={exportOpen} title="Export" confirm="Export" busy={exportBusy} needs={exportDir ? '' : 'Pick a directory'} onconfirm={submitExport}>
	{#if exporting}<Str value={exporting.repo} kind="repo" color="muted" width="100%" />{/if}
	<Path bind:value={exportDir} label="Directory" filter="directories" />
</Dialog>

<style>
	.search {
		display: inline-flex;
		width: 15rem;
		max-width: 100%;
	}
	.filter {
		display: inline-flex;
		min-width: 8.5rem;
		max-width: 12.5rem;
	}
	.sort {
		display: inline-flex;
	}
	.cat-tabs {
		padding: 0 var(--nebu-card-pad);
	}
	/* A repository heads the models pulled from it, on the band a column head would take */
	.repo {
		display: flex;
		grid-column: 1 / -1;
		gap: var(--nebu-space-3);
		align-items: center;
		justify-content: space-between;
		min-height: 36px;
		padding: var(--nebu-space-1) var(--nebu-row-inset, var(--nebu-space-2));
		background: var(--nebu-surface-sunken);
		border-top: 1px solid var(--nebu-border);
		border-bottom: 1px solid var(--nebu-border);
	}
	.repo.flush-top {
		border-top: 0;
	}
	.repo-meta {
		flex: 0 0 auto;
		white-space: nowrap;
	}
	/* The last model of a repository leaves its rule to the band that follows */
	:global(.rowwrap:has(+ .repo)) {
		border-bottom-color: transparent;
	}
</style>

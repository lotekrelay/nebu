<script lang="ts">
	import { rpc } from '#lib/api/transport.js';
	import { bytes, capitalize, num } from '#lib/format.js';
	import { live } from '#lib/live/events.svelte.js';
	import { voice } from '#lib/pages/chat/voice.svelte.js';
	import type { ParamState } from '#lib/proto/nebu/v1/estimate_pb.js';
	import { ParamList, ParamRef, ParamType, type Param } from '#lib/proto/nebu/v1/runtime_pb.js';
	import { ModelSort } from '#lib/proto/nebu/v1/store_pb.js';
	import FileList, { type FileListShape } from '#lib/ui/fields/FileList.svelte';
	import MultiSelect from '#lib/ui/fields/MultiSelect.svelte';
	import NumberField from '#lib/ui/fields/Number.svelte';
	import Part from '#lib/ui/fields/Part.svelte';
	import Path from '#lib/ui/fields/Path.svelte';
	import Picker from '#lib/ui/fields/Picker.svelte';
	import Resting from '#lib/ui/fields/Resting.svelte';
	import Secret from '#lib/ui/fields/Secret.svelte';
	import Segmented from '#lib/ui/fields/Segmented.svelte';
	import Select from '#lib/ui/fields/Select.svelte';
	import Slider from '#lib/ui/fields/Slider.svelte';
	import Switch from '#lib/ui/fields/Switch.svelte';
	import Text from '#lib/ui/fields/Text.svelte';
	import type { Named } from '#lib/ui/fields/scale.js';
	import { fieldTip } from '#lib/ui/fields/tip.js';
	import type { Option, PickerPage } from '#lib/ui/fields/types.js';
	import { deviceLabel } from '#lib/ui/memory.js';
	import { modelPhrase, partLabel, sliderSpan, storeRef } from '#lib/pages/serve/serve.js';

	// One runtime parameter as the control its type asks for, empty while unset with what it rests on written under it
	let {
		param,
		values = $bindable({}),
		supplied,
		state,
		restingWord = 'Default',
		secretValue = '',
		secretConfigured = false,
		secretCleared = false,
		onsecret,
		onclearSecret
	}: {
		param: Param;
		values?: Record<string, string>;
		supplied?: string;
		state?: ParamState;
		restingWord?: string;
		secretValue?: string;
		secretConfigured?: boolean;
		secretCleared?: boolean;
		onsecret?: (v: string) => void;
		onclearSecret?: () => void;
	} = $props();

	const p = $derived(param);
	const label = $derived(p.label || p.name);
	// Why the param takes no value under the current settings, as the runtime deciding it itself, empty while it takes one
	const locked = $derived(state?.locked ?? '');
	const fixed = $derived(locked !== '');
	const info = $derived(fieldTip(p.name, p.description.trim() || (locked ? capitalize(locked) : '')));
	// What the runtime holds by itself, and what the param rests on once a plan has worked a value out
	const own = $derived(p.default || p.placeholder || undefined);
	const planned = $derived(supplied && supplied !== 'auto' ? supplied : undefined);
	const idle = $derived(planned ?? own);
	const isSecret = $derived(p.type === ParamType.SECRET);
	const hasRef = $derived(p.ref !== ParamRef.UNSPECIFIED);
	const numeric = $derived(p.type === ParamType.INT || p.type === ParamType.FLOAT);
	const names = $derived<Named[]>(numeric ? p.names.map((n) => ({ value: Number(n.value), label: n.label })) : []);
	const idleNumber = $derived(numeric && idle !== undefined && Number.isFinite(Number(idle)) ? Number(idle) : undefined);
	const span = $derived(sliderSpan(p, state));
	const step = $derived(p.step || (p.type === ParamType.FLOAT ? 0.01 : 1));
	const current = $derived(values[p.name] ?? '');
	// The number a box shows, none for a value that is no number
	const number = $derived(current !== '' && Number.isFinite(Number(current)) ? Number(current) : undefined);

	// Load saved voices lazily whenever a voice reference picker is shown
	$effect(() => {
		if (p.ref === ParamRef.VOICE && !voice.loaded) void voice.load();
	});

	// A param of on, off and auto alone, a switch once it rests on on or off and three buttons while it rests on neither
	// The values the install offers stand over the param's own
	const choices = $derived(state?.choices.length ? state.choices : p.choices);
	const states = $derived(choices.filter((c) => c !== ''));
	const toggles = $derived(p.type === ParamType.BOOL || (states.length > 0 && states.every((c) => c === 'on' || c === 'off' || c === 'auto')));
	const yes = $derived(p.type === ParamType.BOOL ? 'true' : 'on');
	const no = $derived(p.type === ParamType.BOOL ? 'false' : 'off');
	const binary = $derived(toggles && !states.includes('auto') && (idle === yes || idle === no || p.type === ParamType.BOOL));
	const restsOn = $derived(p.type === ParamType.BOOL ? (idle === 'true' ? 'true' : 'false') : idle);
	// The states three buttons offer, the unset one first under the word for what it comes to when no state says it
	const ways = $derived([...(restsOn !== undefined && states.includes(restsOn) ? [] : [{ value: '', label: capitalize(restsOn ?? 'unset') }]), ...states.map((c) => ({ value: c, label: capitalize(c) }))]);

	// A value in words, a named number by its name, a number with its unit, a stored part by its model
	function words(v: string): string {
		if (p.type === ParamType.BOOL) return v === 'true' ? 'on' : 'off';
		if (numeric && Number.isFinite(Number(v))) return names.find((n) => n.value === Number(v))?.label ?? [Number.isInteger(Number(v)) ? num(Number(v)) : v, p.unit].filter(Boolean).join(' ');
		return p.type === ParamType.PATH ? partLabel(v) : v;
	}
	// What the param rests on while unset, the runtime's own word first when a plan has put a value to it
	const resting = $derived(idle === undefined ? '' : planned !== undefined && own !== undefined && own !== planned && !Number.isFinite(Number(own)) ? `${words(own)}, ${words(planned)}` : words(idle));
	// Named numbers a box offers as buttons, all but the one in it and the one the param rests on
	const offers = $derived(names.filter((n) => n.value !== number && n.value !== idleNumber));

	const shapes: Partial<Record<ParamList, FileListShape>> = { [ParamList.FILES]: 'files', [ParamList.SCALED]: 'scaled', [ParamList.NAMED]: 'named' };

	function matchesFilter(filter: string, tokens: string[]): boolean {
		const f = filter.trim().toLowerCase();
		if (!f) return true;
		const want = f.split(/[\s,|]+/).filter(Boolean);
		const hay = tokens.map((t) => t.toLowerCase());
		return want.some((w) => hay.some((h) => h === w || h.includes(w)));
	}

	const refOptions = $derived.by((): Option<string>[] => {
		const filter = p.refFilter;
		let opts: Option<string>[] = [];
		switch (p.ref) {
			case ParamRef.ROUTE:
				opts = [...live.routes.values()]
					.filter((r) => {
						const inv = r.status?.inventory;
						const tokens = [
							r.name,
							r.ownerKind,
							...(inv?.capabilities ?? []),
							...(inv?.modalities ?? []),
							...(inv?.inputModalities ?? []),
							...(inv?.outputModalities ?? []),
							...(inv?.audio?.capabilities ?? [])
						];
						return matchesFilter(filter, tokens);
					})
					.sort((a, b) => a.name.localeCompare(b.name))
					.map((r) => {
						const inv = r.status?.inventory;
						const desc = [inv?.capabilities.join(', ') || inv?.modalities.join(', ')].filter(Boolean).join(' · ') || undefined;
						return { value: r.name, label: r.name, description: desc };
					});
				break;
			case ParamRef.SLOT:
				opts = [...live.slots.values()]
					.filter((s) => matchesFilter(filter, [s.name, s.runtimeId, s.description]))
					.sort((a, b) => a.position - b.position || a.name.localeCompare(b.name))
					.map((s) => ({
						value: s.name,
						label: s.name,
						description: [s.runtimeId, s.description].filter(Boolean).join(' · ') || undefined
					}));
				break;
			case ParamRef.MODEL:
				opts = [...live.models.values()]
					.filter((m) => matchesFilter(filter, [m.sourceId, m.repo, m.group, m.formatId]))
					.sort((a, b) => modelPhrase(a).localeCompare(modelPhrase(b)))
					.map((m) => ({
						value: storeRef(m),
						label: modelPhrase(m),
						description: bytes(m.bytes)
					}));
				break;
			case ParamRef.VOICE:
				opts = voice.kept
					.filter((v) => matchesFilter(filter, [v.name, v.model, v.language, v.preset]))
					.sort((a, b) => a.name.localeCompare(b.name))
					.map((v) => ({
						value: v.name,
						label: v.name,
						description: [v.model, v.language].filter(Boolean).join(' · ') || undefined
					}));
				break;
			case ParamRef.TOOL_SERVER:
				opts = [...live.toolServers.values()]
					.filter((t) => matchesFilter(filter, [t.ref, t.server?.name ?? '']))
					.sort((a, b) => (a.server?.name || a.ref).localeCompare(b.server?.name || b.ref))
					.map((t) => {
						const val = t.ref || t.server?.name || '';
						return {
							value: val,
							label: t.server?.name || val,
							description: `${t.tools.length} tools`
						};
					});
				break;
			case ParamRef.RUNTIME: {
				const seen = new Map<string, Option<string>>();
				for (const cr of live.customRuntimes.values()) {
					if (!matchesFilter(filter, [cr.id, cr.spec?.name ?? '', 'custom'])) continue;
					seen.set(cr.id, { value: cr.id, label: cr.spec?.name || cr.id, description: 'custom' });
				}
				for (const inst of live.installs.values()) {
					if (seen.has(inst.runtimeId)) continue;
					if (!matchesFilter(filter, [inst.runtimeId, 'builtin'])) continue;
					seen.set(inst.runtimeId, { value: inst.runtimeId, label: inst.runtimeId, description: 'installed' });
				}
				opts = [...seen.values()].sort((a, b) => a.label.localeCompare(b.label));
				break;
			}
			case ParamRef.DEVICE:
				opts = (live.host?.devices ?? [])
					.filter((d) => matchesFilter(filter, [d.id, d.name, String(d.kind)]))
					.map((d) => ({
						value: d.id,
						label: deviceLabel(live.host, d),
						description: d.name || undefined
					}));
				break;
			default:
				return [];
		}
		// Keep currently saved values visible even if the target route/slot/device is currently stopped
		const saved = p.multi ? current.split(',').map((s) => s.trim()).filter(Boolean) : current ? [current] : [];
		for (const v of saved) {
			if (!opts.some((o) => o.value === v)) opts = [...opts, { value: v, label: v, description: 'not active' }];
		}
		return opts;
	});

	// Async paginated model picker for single-select ref: model
	async function fetchRefModels(query: string, cursor: string, limit: number, signal: AbortSignal): Promise<PickerPage<string>> {
		const res = await rpc.store.listModels({ query, cursor, limit, sort: ModelSort.LAST_USED }, { signal });
		const filtered = p.refFilter
			? res.models.filter((m) => matchesFilter(p.refFilter, [m.sourceId, m.repo, m.group, m.formatId]))
			: res.models;
		return { items: filtered.map((m) => ({ value: storeRef(m), label: modelPhrase(m), description: bytes(m.bytes) })), next: res.nextCursor };
	}

	// Every stored group, each as the reference a launch resolves to the file the param loads
	async function fetchParts(query: string, cursor: string, limit: number, signal: AbortSignal): Promise<PickerPage<string>> {
		const res = await rpc.store.listModels({ query, cursor, limit, sort: ModelSort.LAST_USED }, { signal });
		return { items: res.models.map((m) => ({ value: storeRef(m), label: modelPhrase(m), description: bytes(m.bytes) })), next: res.nextCursor };
	}

	// The param's own choices holding the typed words, then every stored group by its group name
	async function fetchNamed(query: string, cursor: string, limit: number, signal: AbortSignal): Promise<PickerPage<string>> {
		const res = await rpc.store.listModels({ query, cursor, limit, sort: ModelSort.LAST_USED }, { signal });
		const words = query.toLowerCase().split(/\s+/).filter(Boolean);
		const own = cursor ? [] : states.filter((c) => words.every((w) => c.toLowerCase().includes(w))).map((c) => ({ value: c, label: c }));
		return { items: [...own, ...res.models.map((m) => ({ value: m.group, label: m.group, description: m.repo }))], next: res.nextCursor };
	}

	// The param's choices holding the typed words, and the typed words themselves where they are none of the choices
	async function fetchChoices(query: string, cursor: string): Promise<PickerPage<string>> {
		if (cursor) return { items: [], next: '' };
		const typed = query.trim();
		const words = typed.toLowerCase().split(/\s+/).filter(Boolean);
		const items: Option<string>[] = states.filter((c) => words.every((w) => c.toLowerCase().includes(w))).map((c) => ({ value: c, label: c }));
		if (typed && !states.includes(typed)) items.unshift({ value: typed, label: typed, description: 'as typed' });
		return { items, next: '' };
	}

	function put(name: string, v: string | number | undefined) {
		if (v === undefined || v === '') delete values[name];
		else values[name] = String(v);
	}

	function set(v: string | number | undefined) {
		put(p.name, v);
	}

	// A state back at the one the param rests on leaves the parameter unset
	function state_(v: string) {
		set(v === '' || v === restsOn ? undefined : v);
	}

	// The files of a list and of the scaled list paired with it, each going to its own parameter
	function list(files: string, scaled: string) {
		set(files);
		if (p.scaledIn) put(p.scaledIn, scaled);
	}

	const multiValues = $derived(current ? current.split(',').map((s) => s.trim()).filter(Boolean) : []);
	function setMulti(arr: string[] | undefined) {
		const joined = (arr ?? []).map((s) => s.trim()).filter(Boolean).join(',');
		set(joined || undefined);
	}
</script>

<div class="param">
	{#if isSecret}
		<Secret
			bind:value={() => secretValue, (v) => onsecret?.(v)}
			set={secretConfigured && !secretCleared}
			{label}
			{info}
			disabled={fixed}
			message={secretCleared ? 'Will be cleared on save' : secretConfigured && !secretValue ? 'Stored sealed — type to replace' : undefined}
			onclear={onclearSecret}
		/>
	{:else if hasRef}
		{#if p.multi}
			<MultiSelect
				bind:value={() => multiValues, (v) => setMulti(v)}
				options={refOptions}
				{label}
				{info}
				search={refOptions.length > 6}
				disabled={fixed}
			/>
		{:else if p.ref === ParamRef.MODEL}
			<Picker
				value={current || undefined}
				fetch={fetchRefModels}
				{label}
				{info}
				current={current ? partLabel(current) : undefined}
				clearable
				disabled={fixed}
				onchange={set}
			/>
		{:else}
			<Select
				value={current || undefined}
				options={refOptions}
				{label}
				{info}
				search={refOptions.length > 6}
				clearable
				disabled={fixed}
				onchange={set}
			/>
		{/if}
	{:else if p.picks && p.type === ParamType.PATH}
		<Part value={current} fetch={fetchParts} {label} {info} current={current ? partLabel(current) : undefined} filter={p.directory ? 'directories' : 'any'} onchange={set} />
	{:else if p.picks}
		<Picker value={current || undefined} fetch={fetchNamed} {label} {info} current={current || undefined} clearable onchange={set} />
	{:else if shapes[p.list]}
		<FileList value={current} scaled={p.scaledIn ? (values[p.scaledIn] ?? '') : undefined} shape={shapes[p.list]} {label} {info} onchange={list} />
	{:else if binary}
		<Switch checked={(current === '' ? restsOn : current) === yes} {label} {info} stacked disabled={fixed} onchange={(on) => state_(on ? yes : no)} />
	{:else if toggles}
		<Segmented value={current === '' && restsOn !== undefined && states.includes(restsOn) ? restsOn : current} options={ways} {label} {info} disabled={fixed} onchange={state_} />
	{:else if states.length}
		<Picker value={current || undefined} fetch={fetchChoices} {label} {info} current={current || undefined} clearable disabled={fixed} onchange={set} />
	{:else if p.type === ParamType.PATH}
		<Path value={current} {label} {info} filter={p.directory ? 'directories' : 'any'} onchange={set} />
	{:else if span}
		<Slider value={number} min={span.min} max={span.max} step={span.step} curve={span.curve} unit={p.unit || undefined} {label} {info} resting={idle} restingText={resting} restingWord={fixed ? 'Locked' : restingWord} {names} optional bounded={false} disabled={fixed} onchange={set} />
	{:else if numeric}
		<NumberField value={number} {step} unit={p.unit || undefined} {label} {info} caption={false} fallback={idleNumber !== undefined && !names.some((n) => n.value === idleNumber) ? idleNumber : undefined} fraction={p.type === ParamType.FLOAT} {names} optional plain disabled={fixed} onchange={set} onclear={() => set(undefined)} />
	{:else}
		<Text value={current} {label} {info} disabled={fixed} onchange={set} />
	{/if}
	{#if !isSecret && !shapes[p.list] && !span}
		<Resting word={fixed ? 'Locked' : restingWord} text={fixed ? resting || locked : resting} offers={fixed ? [] : offers.map((n) => ({ label: n.label, pick: () => set(n.value) }))} set={current !== ''} about={label} onreset={() => set(undefined)} />
	{/if}
</div>

<style>
	.param {
		display: flex;
		flex-direction: column;
		gap: 2px;
		min-width: 0;
	}
</style>

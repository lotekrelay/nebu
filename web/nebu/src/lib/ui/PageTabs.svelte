<script lang="ts">
	import { goto } from '$app/navigation';
	import { num } from '#lib/format.js';
	import { NeoTab, NeoTabs } from '#lib/neo/nav/index.js';

	export type Tab = { id: string; label: string; href?: string; count?: number };

	// A strip of tabs on every width, one too long for its place scrolling sideways
	let {
		tabs,
		active,
		base,
		onchange
	}: { tabs: Tab[]; active: string; base?: string; onchange?: (id: string) => void } = $props();

	function change(id?: string) {
		if (!id || id === active) return;
		if (onchange) onchange(id);
		else if (base !== undefined) void goto(`${base}/${id}`);
	}
</script>

<NeoTabs {active} onchange={(id) => change(id as string)} line slide elevation={0} borderless tag="nav" aria-label="Tabs" class="nebu-tabs">
	{#each tabs as t (t.id)}
		<NeoTab tabId={t.id}>
			<span class="tab">
				{t.label}
				{#if t.count !== undefined}<span class="count">{num(t.count)}</span>{/if}
			</span>
		</NeoTab>
	{/each}
</NeoTabs>

<style>
	.tab {
		display: inline-flex;
		gap: 6px;
		align-items: baseline;
		white-space: nowrap;
	}
	.count {
		font-size: var(--nebu-text-caption);
		font-variant-numeric: tabular-nums;
		color: var(--nebu-text-muted);
	}
</style>

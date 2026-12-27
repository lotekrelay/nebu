import type { Component } from 'svelte';
import { reason, rpc } from '#lib/api/transport.js';
import { bytes, num, plural } from '#lib/format.js';
import { CustomModelMode, type CustomRuntime } from '#lib/proto/nebu/v1/custom_pb.js';
import { FitVerdict } from '#lib/proto/nebu/v1/estimate_pb.js';
import type { Instance } from '#lib/proto/nebu/v1/instance_pb.js';
import { ArtifactRole, ModelKind } from '#lib/proto/nebu/v1/model_pb.js';
import type { Slot } from '#lib/proto/nebu/v1/slot_pb.js';
import type { Lamp } from '#lib/ui/status.js';
import type { StoredModel } from '#lib/proto/nebu/v1/store_pb.js';
import { toast } from '#lib/shell/notify.svelte.js';

import CodeIcon from 'phosphor-svelte/lib/CodeIcon';
import CubeIcon from 'phosphor-svelte/lib/CubeIcon';
import FileIcon from 'phosphor-svelte/lib/FileIcon';
import FileTextIcon from 'phosphor-svelte/lib/FileTextIcon';
import TranslateIcon from 'phosphor-svelte/lib/TranslateIcon';

export type ModelRef = Pick<StoredModel, 'sourceId' | 'repo' | 'group'>;

export function modelPath(m: ModelRef): string {
	return `/models/${encodeURIComponent(m.sourceId)}/${encodeURIComponent(m.repo)}${m.group ? `/${encodeURIComponent(m.group)}` : ''}`;
}

export function modelKeyOf(m: ModelRef): string {
	return `${m.sourceId}/${m.repo}${m.group ? `/${m.group}` : ''}`;
}

export function launchHref(m: ModelRef, runtimeId?: string, context?: number): string {
	const q = new URLSearchParams({ model: modelKeyOf(m) });
	if (runtimeId) q.set('runtime', runtimeId);
	if (context) q.set('context', String(context));
	return `/serve/launch?${q}`;
}

export type ModelCategory = 'all' | 'language' | 'diffusion' | 'speech' | 'transcription' | 'custom' | 'components';

export const modelCategoryOrder: { id: ModelCategory; label: string; kinds: ModelKind[] }[] = [
	{ id: 'all', label: 'All', kinds: [] },
	{ id: 'language', label: 'Language', kinds: [ModelKind.LANGUAGE] },
	{ id: 'diffusion', label: 'Diffusion', kinds: [ModelKind.DIFFUSION] },
	{ id: 'speech', label: 'Speech', kinds: [ModelKind.SPEECH] },
	{ id: 'transcription', label: 'Transcription', kinds: [ModelKind.TRANSCRIPTION] },
	{ id: 'custom', label: 'Custom', kinds: [ModelKind.UNSPECIFIED] },
	{ id: 'components', label: 'Components', kinds: [ModelKind.COMPONENT] }
];

export function isModelCategory(v: string | null): v is ModelCategory {
	return modelCategoryOrder.some((c) => c.id === v);
}

export function categoryKinds(cat: ModelCategory): ModelKind[] {
	return modelCategoryOrder.find((c) => c.id === cat)?.kinds ?? [];
}

export function modelKinds(m: StoredModel): ModelKind[] {
	const d = m.descriptor;
	if (!d) return [ModelKind.UNSPECIFIED];
	return d.kinds.length > 0 ? d.kinds : [d.kind];
}

export function isComponent(m: StoredModel): boolean {
	return m.descriptor?.kind === ModelKind.COMPONENT;
}

export function matchesCategory(m: StoredModel, cat: ModelCategory): boolean {
	if (cat === 'all') return true;
	const want = categoryKinds(cat);
	return modelKinds(m).some((k) => want.includes(k));
}

// Built-in compatible models and non-component custom/raw models can both be launched.
export function canLaunchModel(m: StoredModel): boolean {
	return m.runtimes !== 0 || !isComponent(m);
}

// Picks a matching custom runtime for a model with no built-in runtime: first any slot/instance already using it,
// otherwise the sole model-accepting declarative custom runtime when only one exists.
export function preferredCustomRuntime(
	m: StoredModel,
	customRuntimes: Map<string, CustomRuntime>,
	slots: Iterable<Slot>,
	instances: Iterable<Instance>
): string | undefined {
	if (m.runtimes !== 0 || isComponent(m)) return undefined;
	const isCustomId = (id: string) => id !== '' && (id === 'custom' || customRuntimes.has(id));
	for (const inst of instances) {
		if (sameModel(inst, m) && isCustomId(inst.runtimeId)) return inst.runtimeId;
	}
	for (const slot of slots) {
		if (slot.request && sameModel(slot.request, m) && isCustomId(slot.runtimeId || slot.request.runtimeId)) {
			return slot.runtimeId || slot.request.runtimeId;
		}
	}
	const modelCapable = [...customRuntimes.values()].filter((cr) => cr.valid && cr.spec?.launch?.model !== CustomModelMode.NONE);
	return modelCapable.length === 1 ? modelCapable[0]!.id : undefined;
}

export function modelLaunchHref(
	m: StoredModel,
	customRuntimes: Map<string, CustomRuntime>,
	slots: Iterable<Slot>,
	instances: Iterable<Instance>
): string {
	return launchHref(m, preferredCustomRuntime(m, customRuntimes, slots, instances));
}

export function kindLabel(m: StoredModel): string {
	const primary = modelKinds(m)[0] ?? ModelKind.UNSPECIFIED;
	switch (primary) {
		case ModelKind.LANGUAGE:
			return 'Language';
		case ModelKind.DIFFUSION:
			return 'Diffusion';
		case ModelKind.SPEECH:
			return 'Speech';
		case ModelKind.TRANSCRIPTION:
			return 'Transcription';
		case ModelKind.COMPONENT:
			return 'Component';
		default:
			return m.formatId === 'raw' ? 'Raw' : 'Custom';
	}
}

export function modelSummary(m: StoredModel): string {
	const d = m.descriptor;
	if (d) {
		const prec = d.precision?.label || (d.bitsPerWeight > 0 ? `${d.bitsPerWeight.toFixed(1)} bpw` : '');
		return [d.architecture, paramCount(d.parameterCount), prec].filter(Boolean).join(' · ');
	}
	if (m.formatId === 'raw' && m.artifacts.length > 0) return plural(m.artifacts.length, 'file');
	return '';
}


// A parameter count as 70B or 7.2B
export function paramCount(n: bigint | number | undefined): string {
	const v = Number(n ?? 0);
	if (v <= 0) return '';
	if (v >= 1e12) return `${(v / 1e12).toFixed(1)}T`;
	if (v >= 1e9) return `${v >= 1e10 ? Math.round(v / 1e9) : (v / 1e9).toFixed(1)}B`;
	if (v >= 1e6) return `${Math.round(v / 1e6)}M`;
	return `${Math.round(v / 1e3)}K`;
}

export function paramLabel(n: bigint | number | undefined): string {
	const count = paramCount(n);
	return count ? `${count} params` : '';
}

export function contextLabel(n: number): string {
	if (n < 1024) return num(n);
	// A window counted in thousands, as a provider names its own, reads in thousands, and any other in 1024s
	if (n % 1000 === 0) return n % 1_000_000 === 0 ? `${n / 1_000_000}M` : `${n / 1000}K`;
	const k = n / 1024;
	return `${Number.isInteger(k) ? k : k.toFixed(1)}K`;
}

// A fit verdict in words, what fits, what spills to the host and what will not load
export function verdictLabel(v: FitVerdict | undefined): string {
	switch (v) {
		case FitVerdict.FITS:
			return 'Fits';
		case FitVerdict.PARTIAL:
			return 'Partly offloaded';
		case FitVerdict.NO:
			return 'Does not fit';
		default:
			return 'Not planned';
	}
}

export function verdictLamp(v: FitVerdict | undefined): Lamp {
	return v === FitVerdict.FITS ? 'success' : v === FitVerdict.PARTIAL ? 'warning' : v === FitVerdict.NO ? 'error' : 'muted';
}

export function sameModel(a: ModelRef, b: ModelRef): boolean {
	return a.sourceId === b.sourceId && a.repo === b.repo && a.group === b.group;
}

export function roleIcon(role: ArtifactRole): Component<{ size?: number }> {
	switch (role) {
		case ArtifactRole.WEIGHTS:
		case ArtifactRole.PROJECTOR:
		case ArtifactRole.DRAFT:
			return CubeIcon;
		case ArtifactRole.TOKENIZER:
			return TranslateIcon;
		case ArtifactRole.CODE:
			return CodeIcon;
		case ArtifactRole.CONFIG:
		case ArtifactRole.TEMPLATE:
		case ArtifactRole.INDEX:
			return FileTextIcon;
		default:
			return FileIcon;
	}
}

export async function verifyModel(m: StoredModel): Promise<void> {
	try {
		await rpc.store.verify({ sourceId: m.sourceId, repo: m.repo, group: m.group });
		toast.success(`Verifying ${m.repo}`);
	} catch (err) {
		toast.error('Verify failed', reason(err));
	}
}

export async function exportModel(m: StoredModel, dir: string): Promise<boolean> {
	try {
		await rpc.store.export({ sourceId: m.sourceId, repo: m.repo, group: m.group, dir });
		toast.success(`Exporting ${m.repo}`);
		return true;
	} catch (err) {
		toast.error('Export failed', reason(err));
		return false;
	}
}

export async function removeModel(m: StoredModel, gc: boolean): Promise<boolean> {
	try {
		const res = await rpc.store.removeModel({ sourceId: m.sourceId, repo: m.repo, group: m.group, gc });
		toast.success(`Removed ${m.repo}`);
		return true;
	} catch (err) {
		toast.error('Remove failed', reason(err));
		return false;
	}
}

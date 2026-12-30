<script lang="ts">
	import type { NeoNotificationStackService } from '#lib/neo/floating/notification/index.js';
	import { live } from '#lib/live/events.svelte.js';
	import { EventKind } from '#lib/proto/nebu/v1/event_pb.js';
	import { bindNotifications, toast } from './notify.svelte.js';

	let { services }: { services: ReadonlyMap<string | undefined, NeoNotificationStackService> } = $props();

	$effect(() => {
		const first = services.values().next().value;
		if (first) bindNotifications(first);
	});

	$effect(() => {
		return live.on(EventKind.RUNTIME_NOTIFICATION, (ev) => {
			if (ev.payload.case !== 'runtimeNotification') return;
			const n = ev.payload.value;
			const title = n.title || n.routeName || n.runtimeId || 'Runtime notification';
			const body = n.body || undefined;
			const level = n.level.toLowerCase();
			try {
				if (level === 'error') toast.error(title, body);
				else if (level === 'warning' || level === 'warn') toast.warning(title, body);
				else if (level === 'success') toast.success(title, body);
				else toast.info(title, body);
			} catch {
				// Notification service may not be mounted yet during early boot.
			}
		});
	});
</script>

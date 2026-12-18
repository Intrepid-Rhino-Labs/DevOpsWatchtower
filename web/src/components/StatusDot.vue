<script setup>
import { computed } from 'vue'

// A state shown as a coloured dot with its name, so colour never carries the meaning alone.
const props = defineProps({ status: { type: String, required: true }, label: String, pill: Boolean })
const tone = {
  up: 'good', running: 'accent-fill', ok: 'good', done: 'good', resolved: 'good', live: 'good',
  late: 'warning', pending: 'warning', reconnecting: 'warning', connecting: 'warning', paused: 'muted',
  down: 'critical', firing: 'critical', failed: 'critical', expired: 'serious', closed: 'critical',
  silenced: 'muted', retired: 'muted', asleep: 'muted', revoked: 'muted',
  operational: 'good', degraded: 'warning', partial_outage: 'serious', major_outage: 'critical', maintenance: 'accent-fill', unknown: 'muted',
  investigating: 'critical', identified: 'serious', monitoring: 'warning', scheduled: 'accent-fill', in_progress: 'accent-fill', completed: 'good',
}
// Names shown for states whose API name reads differently to people.
const names = {
  retired: 'offline', partial_outage: 'partial outage', major_outage: 'major outage', in_progress: 'in progress', unknown: 'no data yet',
}
const color = computed(() => {
  const t = tone[props.status] ?? 'muted'
  return t === 'muted' ? 'var(--color-silenced)' : `var(--color-${t})`
})
</script>

<template>
  <span :class="pill ? 'badge' : 'inline-flex items-center gap-1.5'" :data-status="status">
    <span class="badge-dot inline-block h-2 w-2 rounded-full" :style="{ background: color }" />
    <span>{{ label ?? names[status] ?? status }}</span>
  </span>
</template>

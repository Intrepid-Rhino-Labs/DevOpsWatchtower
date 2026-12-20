<script setup>
import { computed } from 'vue'
import Paged from './Paged.vue'
import { formatDuration } from '../lib/format.js'

// Deployments over the last days as bars in one lane per target, coloured by how each ended, with times
// on hover. A running one reaches the right edge, which is now.
const props = defineProps({ deployments: { type: Array, default: () => [] }, now: { type: Number, required: true }, days: { type: Number, default: 7 } })

const start = computed(() => props.now - props.days * 8.64e7)
const pos = (t) => Math.max(0, Math.min(100, ((t - start.value) / (props.now - start.value)) * 100))
const tone = { running: 'accent-fill', done: 'good', failed: 'critical', expired: 'serious' }
const color = (state) => `var(--color-${tone[state] ?? 'silenced'})`

const lanes = computed(() => {
  const out = new Map()
  for (const d of props.deployments) {
    const end = d.ended_ms ?? props.now
    if (end < start.value) continue
    if (!out.has(d.target)) out.set(d.target, [])
    out.get(d.target).push({ ...d, end })
  }
  return [...out.entries()].sort((a, b) => a[0].localeCompare(b[0]))
})
const states = computed(() => [...new Set(props.deployments.map((d) => d.state))].filter((s) => tone[s]))
const dayTicks = computed(() => {
  const out = []
  const d = new Date(start.value)
  d.setHours(0, 0, 0, 0)
  for (let t = d.getTime() + 8.64e7; t < props.now; t += 8.64e7) {
    if (pos(t) < 95) out.push({ t, left: pos(t), text: new Date(t).toLocaleDateString([], { weekday: 'short', day: 'numeric' }) })
  }
  return out
})
const clock = (t) => new Date(t).toLocaleString([], { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })
const title = (d) =>
  `${d.target}${d.version ? ' ' + d.version : ''}: ${d.state}${d.outcome && d.state !== 'done' && d.outcome !== d.state ? ', ' + d.outcome : ''}, ${clock(d.started_ms)} to ${d.ended_ms ? clock(d.ended_ms) : 'now'} (${formatDuration((d.end - d.started_ms) / 1000)})`
</script>

<template>
  <div class="px-4 py-3" data-testid="deploy-timeline">
    <p v-if="!lanes.length" class="py-4 text-center text-sm muted">No deployment in the last {{ days }} days.</p>
    <template v-else>
      <Paged v-slot="{ items }" :items="lanes" :size="15" label="deployment lanes">
      <div class="space-y-2">
        <div v-for="[target, list] in items" :key="target" class="grid gap-x-3 gap-y-1 sm:grid-cols-[10rem_1fr] sm:items-center">
          <div class="truncate text-xs font-medium" :title="target">{{ target }}</div>
          <div class="relative h-5 rounded bg-[var(--color-surface-2)]" role="img" :aria-label="`${target}: ${list.length} deployments in the last ${days} days`">
            <span v-for="t in dayTicks" :key="t.t" class="absolute inset-y-0 w-px bg-[var(--color-border)]" :style="{ left: t.left + '%' }" />
            <span v-for="d in list" :key="d.id" class="absolute inset-y-0.5 rounded-sm ring-2 ring-[var(--color-surface)]"
              :style="{ left: pos(d.started_ms) + '%', width: `max(4px, ${pos(d.end) - pos(d.started_ms)}%)`, background: color(d.state) }" :title="title(d)" />
          </div>
        </div>
      </div>
      </Paged>
      <div class="relative mt-1.5 h-4 text-[11px] muted sm:ml-[11rem]" aria-hidden="true">
        <span v-for="t in dayTicks" :key="t.t" class="absolute -translate-x-1/2 whitespace-nowrap" :style="{ left: t.left + '%' }">{{ t.text }}</span>
        <span class="absolute right-0">now</span>
      </div>
      <div class="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs muted">
        <span v-for="s in states" :key="s" class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-3 rounded-sm" :style="{ background: color(s) }" />{{ s }}</span>
      </div>
    </template>
  </div>
</template>

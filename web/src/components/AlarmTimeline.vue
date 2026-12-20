<script setup>
import { computed } from 'vue'
import Paged from './Paged.vue'
import { formatDuration } from '../lib/format.js'

// A state timeline over the last day, one strip per rule and source, built from the alarm history and
// the current alarms: firing, pending and normal runs, each segment with its times on hover.
const props = defineProps({
  history: { type: Array, default: () => [] },
  alarms: { type: Array, default: () => [] },
  now: { type: Number, required: true },
  hours: { type: Number, default: 24 },
})

const start = computed(() => props.now - props.hours * 3.6e6)
const tone = { firing: 'critical', pending: 'warning', silenced: 'silenced' }
const color = (s) => (tone[s] ? `var(--color-${tone[s]})` : 'var(--color-good)')
const label = (s) => (s in tone ? s : 'normal')
const loud = (s) => s in tone

const rows = computed(() => {
  const byKey = new Map()
  const keyOf = (x) => `${x.rule}/${x.source}`
  for (const h of props.history) {
    const k = keyOf(h)
    if (!byKey.has(k)) byKey.set(k, { rule: h.rule, source: h.source, events: [] })
    byKey.get(k).events.push({ at: h.at * 1000, state: h.state })
  }
  for (const a of props.alarms) {
    const k = keyOf(a)
    if (!byKey.has(k)) byKey.set(k, { rule: a.rule, source: a.source, events: [] })
    const r = byKey.get(k)
    r.current = a.state
    r.silenced = !!a.silenced
    if (!r.events.some((e) => e.state === a.state && Math.abs(e.at - a.since * 1000) < 1500)) r.events.push({ at: a.since * 1000, state: a.state })
  }
  const out = []
  for (const r of byKey.values()) {
    r.events.sort((a, b) => a.at - b.at)
    const segs = []
    // Before the first change in the history the state is unknown; treat it as normal.
    let state = 'ok'
    let from = start.value
    for (const e of r.events) {
      const at = Math.max(e.at, start.value)
      if (e.at > start.value && at > from) segs.push({ state, from, to: at })
      state = e.state
      from = at
    }
    // An alarm no longer in the current list has ended, whatever its last history row says.
    if (!r.current && (state === 'firing' || state === 'pending')) state = 'ok'
    // A silence covers the alarm now: the run it is in shows as silenced, not firing. The history does not
    // keep when silences began, so earlier runs keep their colour.
    if (r.silenced && (state === 'firing' || state === 'pending')) state = 'silenced'
    if (props.now > from) segs.push({ state, from, to: props.now })
    const busy = segs.some((s) => loud(s.state))
    if (!busy && !r.events.some((e) => e.at >= start.value)) continue
    out.push({ ...r, segs: segs.filter((s) => s.to > s.from) })
  }
  const firingNow = (r) => r.current === 'firing' && !r.silenced
  return out.sort((a, b) => firingNow(b) - firingNow(a) || (a.rule + a.source).localeCompare(b.rule + b.source))
})

const pos = (t) => ((t - start.value) / (props.now - start.value)) * 100
const ticks = computed(() => {
  const out = []
  const step = 6 * 3.6e6
  const first = Math.ceil(start.value / step) * step
  for (let t = first; t < props.now; t += step) if (pos(t) < 93) out.push({ t, left: pos(t), text: new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' }) })
  return out
})
const clock = (t) => new Date(t).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
const title = (r, s) => `${r.rule} on ${r.source}: ${label(s.state)} ${clock(s.from)} to ${s.to >= props.now - 1000 ? 'now' : clock(s.to)} (${formatDuration((s.to - s.from) / 1000)})`
</script>

<template>
  <div data-testid="alarm-timeline">
    <p v-if="!rows.length" class="px-4 py-6 text-center text-sm muted">No alarm changed state in the last {{ hours }} hours.</p>
    <div v-else class="px-4 py-3">
      <Paged v-slot="{ items }" :items="rows" :size="15" label="alarm strips">
      <div class="space-y-2.5">
        <div v-for="r in items" :key="r.rule + '/' + r.source" class="grid gap-x-3 gap-y-1 sm:grid-cols-[11rem_1fr] sm:items-center" :data-strip="r.rule + '/' + r.source">
          <div class="min-w-0 truncate text-xs" :title="`${r.rule} on ${r.source}`">
            <span class="font-medium">{{ r.rule }}</span> <span class="muted">{{ r.source }}</span>
          </div>
          <div class="relative h-4 overflow-hidden rounded bg-[var(--color-surface-2)]" role="img" :aria-label="`${r.rule} on ${r.source}, last ${hours} hours`">
            <span v-for="(s, i) in r.segs" :key="i" class="absolute inset-y-0 border-r-2 border-[var(--color-surface)]"
              :style="{ left: pos(s.from) + '%', width: `max(2px, ${pos(s.to) - pos(s.from)}%)`, background: color(s.state), opacity: loud(s.state) ? 1 : 0.28 }"
              :title="title(r, s)" />
          </div>
        </div>
      </div>
      </Paged>
      <div class="relative mt-1.5 h-4 text-[11px] muted sm:ml-[12rem]" aria-hidden="true">
        <span v-for="t in ticks" :key="t.t" class="num absolute -translate-x-1/2 whitespace-nowrap" :style="{ left: t.left + '%' }">{{ t.text }}</span>
        <span class="absolute right-0">now</span>
      </div>
      <div class="mt-3 flex flex-wrap gap-x-4 gap-y-1 text-xs muted">
        <span class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-3 rounded-sm" :style="{ background: color('firing') }" />firing</span>
        <span class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-3 rounded-sm" :style="{ background: color('pending') }" />pending</span>
        <span v-if="rows.some((r) => r.silenced)" class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-3 rounded-sm" :style="{ background: color('silenced') }" />silenced</span>
        <span class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-3 rounded-sm opacity-30" :style="{ background: color('ok') }" />normal</span>
      </div>
    </div>
  </div>
</template>

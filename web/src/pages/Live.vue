<script setup>
import { ref, computed, onMounted, onUnmounted, watch } from 'vue'
import TimeChart from '../components/TimeChart.vue'
import PageHeader from '../components/PageHeader.vue'
import StatusDot from '../components/StatusDot.vue'
import Stat from '../components/Stat.vue'
import Icon from '../components/Icon.vue'
import { formatUnit } from '../lib/format.js'
import { useShortcuts } from '../lib/keys.js'
import { stored } from '../lib/ui.js'

// One host at 1 s from server-sent events. Drawing pauses while the pointer is over a chart, so a value
// can be read, and with the Pause button or the space bar; points keep arriving and draw on resume.
const props = defineProps({ source: { type: String, required: true } })
const charts = [
  { title: 'CPU', unit: '%', fields: [['busy', 'cpu']] },
  { title: 'Memory', unit: '%', fields: [['used', 'mem']] },
  { title: 'Load', unit: '', fields: [['1 min', 'load1']] },
  { title: 'Network', unit: 'bytes/s', fields: [['received', 'rx'], ['sent', 'tx']] },
  { title: 'Disk IO', unit: 'bytes/s', fields: [['read', 'read'], ['written', 'write']] },
]
const WINDOWS = [
  { key: 60, label: '1 min' },
  { key: 120, label: '2 min' },
  { key: 300, label: '5 min' },
]
const windowS = stored('watchtower.live-window', 300)
const refs = ref([])
const latest = ref(null)
const state = ref('connecting')
const paused = ref(false)
const hovering = ref(false)
const held = computed(() => paused.value || hovering.value)
let points = []
let stream
let frame = 0

// Each drawn point's sample time and draw time, for the browser test that measures sample to pixel.
window.__liveDrawn = []

function draw() {
  frame = 0
  const cutoff = Date.now() - 300000
  points = points.filter((p) => p.t >= cutoff)
  const last = points.at(-1)
  latest.value = last
  if (held.value) return
  const from = Date.now() - windowS.value * 1000
  const shown = points.filter((p) => p.t >= from)
  const xs = shown.map((p) => p.t / 1000)
  charts.forEach((c, i) => refs.value[i]?.setData([xs, ...c.fields.map(([, f]) => shown.map((p) => p[f]))]))
  if (last) {
    requestAnimationFrame(() => window.__liveDrawn.push({ t: last.t, received: last.received, drawn: Date.now() }))
  }
}
const schedule = () => {
  if (!frame) frame = requestAnimationFrame(draw)
}
watch([held, windowS], schedule)

onMounted(() => {
  stream = new EventSource(`/api/v1/live/${encodeURIComponent(props.source)}`)
  stream.addEventListener('open', () => (state.value = 'live'))
  stream.addEventListener('error', () => (state.value = stream.readyState === EventSource.CLOSED ? 'closed' : 'reconnecting'))
  stream.addEventListener('backlog', (e) => {
    points = JSON.parse(e.data) ?? []
    schedule()
  })
  stream.addEventListener('point', (e) => {
    points.push(JSON.parse(e.data))
    schedule()
  })
  stream.addEventListener('signedout', () => stream.close())
})
onUnmounted(() => {
  stream?.close()
  cancelAnimationFrame(frame)
})

useShortcuts([{ keys: ' ', label: 'Pause or resume', group: 'Live', run: () => (paused.value = !paused.value) }])

const shownState = computed(() => (state.value === 'live' && held.value ? 'paused' : state.value))
const v = (f) => latest.value?.[f]
</script>

<template>
  <section>
    <PageHeader :title="`${source}`">
      <template #pre>
        <nav class="mb-1 flex items-center gap-1 text-xs muted" aria-label="Breadcrumb">
          <RouterLink to="/" class="hover:underline">Fleet</RouterLink>
          <Icon name="right" :size="12" />
          <RouterLink :to="`/hosts/${source}`" class="hover:underline">{{ source }}</RouterLink>
          <Icon name="right" :size="12" />
          <span>Live</span>
        </nav>
      </template>
      <template #sub>
        <span class="inline-flex flex-wrap items-center gap-3">
          <span data-testid="live-state" class="badge">
            <StatusDot :status="shownState" :label="state === 'live' ? (held ? (hovering && !paused ? 'live, held while you point' : 'live, paused') : 'live') : state" />
          </span>
          <span>1 s samples from the agent, as they arrive</span>
        </span>
      </template>
      <template #actions>
        <div class="seg" role="group" aria-label="Window">
          <button v-for="w in WINDOWS" :key="w.key" :aria-pressed="windowS === w.key" @click="windowS = w.key">{{ w.label }}</button>
        </div>
        <button class="btn" :aria-pressed="paused" title="Pause or resume (space)" @click="paused = !paused">
          <Icon :name="paused ? 'play' : 'pause'" />{{ paused ? 'Resume' : 'Pause' }}
        </button>
        <RouterLink :to="`/hosts/${source}`" class="btn"><Icon name="clock" />History</RouterLink>
      </template>
    </PageHeader>

    <p v-if="latest" class="sr-only" data-testid="live-latest" :data-t="latest.t">
      {{ new Date(latest.t).toLocaleTimeString() }}: CPU {{ formatUnit(latest.cpu, '%') }}, memory {{ formatUnit(latest.mem, '%') }}
    </p>
    <div class="mb-5 grid grid-cols-2 gap-3 sm:grid-cols-3 lg:grid-cols-5">
      <Stat label="CPU busy" :value="formatUnit(v('cpu'), '%') || '–'" :tone="v('cpu') >= 90 ? 'critical' : v('cpu') >= 80 ? 'warning' : undefined" />
      <Stat label="Memory used" :value="formatUnit(v('mem'), '%') || '–'" />
      <Stat label="Load, 1 min" :value="v('load1')?.toFixed(2) ?? '–'" />
      <Stat label="Network" :value="formatUnit((v('rx') ?? 0) + (v('tx') ?? 0), 'bytes/s')" :sub="latest ? `in ${formatUnit(v('rx'), 'bytes/s')}, out ${formatUnit(v('tx'), 'bytes/s')}` : ''" />
      <Stat label="Disk IO" :value="formatUnit((v('read') ?? 0) + (v('write') ?? 0), 'bytes/s')" :sub="latest ? `read ${formatUnit(v('read'), 'bytes/s')}, write ${formatUnit(v('write'), 'bytes/s')}` : ''" class="max-lg:hidden sm:max-lg:block" />
    </div>

    <div class="grid gap-4 lg:grid-cols-2" @pointerover="(e) => e.pointerType === 'mouse' && (hovering = true)" @pointerleave="hovering = false">
      <TimeChart v-for="(c, i) in charts" :key="c.title" :ref="(el) => (refs[i] = el)" live :title="c.title" :unit="c.unit"
        :names="c.fields.map(([n]) => n)" sync-key="live" :height="160" :class="i === 0 ? 'lg:col-span-2' : ''" />
    </div>
  </section>
</template>

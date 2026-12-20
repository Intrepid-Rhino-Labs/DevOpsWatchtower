<script setup>
import { ref, shallowRef, computed, watch, onMounted, onUnmounted, nextTick } from 'vue'
import uPlot from 'uplot'
import 'uplot/dist/uPlot.min.css'
import { formatUnit, formatWhen, formatFull } from '../lib/format.js'
import { token, seriesColor, themeVersion } from '../lib/ui.js'

// A time series chart on uPlot. Charts that share syncKey share a crosshair. Dragging across the plot
// asks the page to zoom to that window (zoom event); a double-click asks it to zoom out. Deployment
// windows (bands) are shaded behind the lines and events are dashed lines, both also marked in a track
// above the plot with their names on hover. compare draws the same series from an earlier window, dashed.
const props = defineProps({
  title: String,
  unit: String,
  // times are unix milliseconds; series maps a name to values aligned with times (null for a gap).
  times: { type: Array, default: () => [] },
  series: { type: Object, default: () => ({}) },
  // compare maps the same names to values from an earlier window, aligned with times.
  compare: { type: Object, default: null },
  compareLabel: { type: String, default: 'earlier' },
  // events are {at_ms, title, text}; bands are deployment windows {started_ms, ended_ms, target, state}.
  events: { type: Array, default: () => [] },
  bands: { type: Array, default: () => [] },
  annotations: { type: Boolean, default: true },
  // window fixes the x axis to [start, end] ms, so an empty stretch shows as empty.
  window: { type: Object, default: null },
  syncKey: { type: String, default: '' },
  height: { type: Number, default: 180 },
  loading: Boolean,
  // live drops zooming and keeps the legend on the latest values; data then comes through setData.
  live: Boolean,
  names: { type: Array, default: null },
})
const emit = defineEmits(['zoom', 'zoomout'])

const el = ref(null)
const overEl = shallowRef(null)
let plot = null
let ro = null

// Names in natural order (1 min, 5 min, 15 min), so a series keeps its colour from one load to the next.
const names = computed(() => props.names ?? Object.keys(props.series).sort((a, b) => a.localeCompare(b, undefined, { numeric: true })))
const hidden = ref(new Set())
// cols is what the plot draws: [xs (s), ...series, ...compare]; kept here for the legend's numbers.
const cols = shallowRef([[]])
const cursorIdx = ref(null)
const cursorPos = ref({ left: 0, top: 0 })
const box = ref({ left: 0, width: 0 })
const drawn = ref(0)

const fmt = (v, short) => formatUnit(v, props.unit, short)

function columns() {
  const xs = props.times.map((t) => t / 1000)
  const main = names.value.map((n) => props.series[n] ?? [])
  const cmp = props.compare ? names.value.map((n) => props.compare[n] ?? new Array(xs.length).fill(null)) : []
  return [xs, ...main, ...cmp]
}

function yRange(u, min, max) {
  if (min == null || max == null || (min === 0 && max === 0)) return [0, props.unit === '%' ? 100 : props.unit?.startsWith('bytes') ? 1024 : 1]
  const lo = Math.min(0, min)
  let hi = max
  if (props.unit === '%') hi = Math.min(100, max <= 0 ? 1 : max * 1.15)
  return uPlot.rangeNum(lo, hi, 0.1, true)
}

// gaps keeps a break in a line only where data is really missing. A source that samples less often than
// the chart's buckets leaves every other bucket empty; those short runs are bridged. A break stays when it
// is longer than four buckets and longer than two and a half of the series' usual spacing.
function gaps(u, sidx, idx0, idx1, nullGaps) {
  if (!nullGaps.length) return nullGaps
  const xs = u.data[0]
  const ys = u.data[sidx]
  const deltas = []
  let prev = -1
  for (let i = idx0; i <= idx1; i++) {
    if (ys[i] == null) continue
    if (prev >= 0) deltas.push(xs[i] - xs[prev])
    prev = i
  }
  if (!deltas.length) return nullGaps
  deltas.sort((a, b) => a - b)
  const usual = deltas[deltas.length >> 1]
  const bucket = xs.length > 1 ? (xs[xs.length - 1] - xs[0]) / (xs.length - 1) : usual
  const limit = Math.max(4 * bucket, 2.5 * usual)
  const pxPerS = u.bbox.width / Math.max(1e-9, u.scales.x.max - u.scales.x.min)
  return nullGaps.filter(([a, b]) => (b - a) / pxPerS > limit)
}

function withAlpha(hex, a) {
  const m = hex.match(/^#?([0-9a-f]{2})([0-9a-f]{2})([0-9a-f]{2})$/i)
  if (!m) return hex
  return `rgba(${parseInt(m[1], 16)}, ${parseInt(m[2], 16)}, ${parseInt(m[3], 16)}, ${a})`
}
function gradient(u, c) {
  const g = u.ctx.createLinearGradient(0, u.bbox.top, 0, u.bbox.top + u.bbox.height)
  g.addColorStop(0, withAlpha(c, 0.18))
  g.addColorStop(1, withAlpha(c, 0.01))
  return g
}

function measure(u) {
  const r = window.devicePixelRatio || 1
  box.value = { left: u.bbox.left / r, width: u.bbox.width / r }
}

function drawBands(u) {
  if (!props.annotations || !props.bands.length) return
  const ctx = u.ctx
  const left = u.bbox.left
  const right = u.bbox.left + u.bbox.width
  ctx.save()
  for (const b of props.bands) {
    const x0 = Math.max(left, u.valToPos(b.started_ms / 1000, 'x', true))
    const x1 = b.ended_ms == null ? right : Math.min(right, u.valToPos(b.ended_ms / 1000, 'x', true))
    if (x1 <= x0) continue
    ctx.fillStyle = token('--color-band')
    ctx.fillRect(x0, u.bbox.top, x1 - x0, u.bbox.height)
    ctx.fillStyle = token('--color-band-edge')
    ctx.fillRect(x0, u.bbox.top, Math.max(1, window.devicePixelRatio || 1), u.bbox.height)
  }
  ctx.restore()
}

function drawEvents(u) {
  if (!props.annotations || !props.events.length) return
  const ctx = u.ctx
  const r = window.devicePixelRatio || 1
  ctx.save()
  ctx.strokeStyle = token('--color-event')
  ctx.lineWidth = r
  ctx.setLineDash([4 * r, 4 * r])
  for (const e of props.events) {
    const x = Math.round(u.valToPos(e.at_ms / 1000, 'x', true)) + 0.5
    if (x < u.bbox.left || x > u.bbox.left + u.bbox.width) continue
    ctx.beginPath()
    ctx.moveTo(x, u.bbox.top)
    ctx.lineTo(x, u.bbox.top + u.bbox.height)
    ctx.stroke()
  }
  ctx.restore()
}

function opts(width) {
  const axis = {
    stroke: token('--color-axis'),
    font: '11px system-ui, -apple-system, "Segoe UI", sans-serif',
    grid: { stroke: token('--color-grid'), width: 1 },
    ticks: { show: false },
    border: { show: false },
  }
  const single = names.value.length === 1
  const main = names.value.map((n, i) => {
    const c = seriesColor(i)
    return { label: n, stroke: c, width: 1.75, show: !hidden.value.has(n), points: { show: false }, gaps, fill: single ? (u) => gradient(u, c) : undefined }
  })
  const cmp = props.compare
    ? names.value.map((n, i) => ({ label: `${n} (${props.compareLabel})`, stroke: withAlpha(seriesColor(i), 0.7), width: 1.25, dash: [5, 4], show: !hidden.value.has(n), points: { show: false }, gaps }))
    : []
  return {
    width,
    height: props.height,
    padding: [8, 12, 0, 0],
    legend: { show: false },
    cursor: {
      sync: props.syncKey ? { key: props.syncKey, setSeries: false } : undefined,
      drag: props.live ? { x: false, y: false } : { x: true, y: false, setScale: false },
      points: { size: 7, width: 2, fill: token('--color-surface') },
      focus: { prox: 30 },
    },
    select: { show: !props.live },
    scales: {
      x: { time: true, range: props.window && !props.live ? () => [props.window.start / 1000, props.window.end / 1000] : undefined },
      y: { range: yRange },
    },
    axes: [
      { ...axis, space: 70 },
      { ...axis, size: 58, space: 32, values: (u, vals) => vals.map((v) => fmt(v, true)) },
    ],
    series: [{}, ...main, ...cmp],
    hooks: {
      drawClear: [drawBands],
      draw: [drawEvents, () => drawn.value++],
      setCursor: [
        (u) => {
          cursorIdx.value = u.cursor.idx ?? null
          cursorPos.value = { left: u.cursor.left, top: u.cursor.top }
        },
      ],
      setSelect: [
        (u) => {
          if (props.live || u.select.width < 5) return
          const a = u.posToVal(u.select.left, 'x') * 1000
          const b = u.posToVal(u.select.left + u.select.width, 'x') * 1000
          u.setSelect({ left: 0, width: 0, top: 0, height: 0 }, false)
          if (b - a >= 60000) emit('zoom', { start: a, end: b })
        },
      ],
      setSize: [measure],
      ready: [measure],
    },
  }
}

function build() {
  plot?.destroy()
  plot = null
  if (!el.value) return
  const data = props.live ? cols.value.length > 1 ? cols.value : [[], ...names.value.map(() => [])] : columns()
  cols.value = data
  plot = new uPlot(opts(el.value.clientWidth || 300), data, el.value)
  overEl.value = plot.over
  plot.over.addEventListener('dblclick', () => !props.live && emit('zoomout'))
  plot.over.addEventListener('mouseleave', () => (cursorIdx.value = null))
}

// setData swaps in new columns without rebuilding, for the live view: [xs (s), ...one array per name].
function setData(data) {
  cols.value = data
  plot?.setData(data)
}

const shapeKey = () => [names.value.join('|'), !!props.compare, props.unit, props.height, props.live, props.syncKey].join('#')
let lastShape = ''
function update() {
  const shape = shapeKey()
  if (!plot || shape !== lastShape) {
    lastShape = shape
    build()
    return
  }
  const data = columns()
  cols.value = data
  plot.setData(data, true)
}

onMounted(() => {
  lastShape = shapeKey()
  build()
  ro = new ResizeObserver(() => plot && el.value?.clientWidth && plot.setSize({ width: el.value.clientWidth, height: props.height }))
  ro.observe(el.value)
})
onUnmounted(() => {
  ro?.disconnect()
  plot?.destroy()
})
if (!props.live) watch(() => [props.times, props.series, props.compare, props.window], update)
watch(() => [props.bands, props.events, props.annotations], () => plot?.redraw(false))
watch(themeVersion, () => nextTick(build))

// The legend: one row per series with its colour, and min, mean, max and last (or the value under the
// cursor). Clicking a row shows only that series; clicking it again shows all. Cmd/Ctrl-click toggles one.
const legend = computed(() => {
  const data = cols.value
  const idx = cursorIdx.value
  return names.value.map((n, i) => {
    const v = data[i + 1] ?? []
    let min = Infinity
    let max = -Infinity
    let sum = 0
    let count = 0
    let last = null
    for (const x of v) {
      if (x == null || Number.isNaN(x)) continue
      if (x < min) min = x
      if (x > max) max = x
      sum += x
      count++
      last = x
    }
    const cmp = props.compare ? data[names.value.length + i + 1] : null
    return {
      name: n,
      color: seriesColor(i),
      min: count ? min : null,
      max: count ? max : null,
      avg: count ? sum / count : null,
      last,
      at: idx != null ? v[idx] : undefined,
      atCompare: idx != null && cmp ? cmp[idx] : undefined,
      hidden: hidden.value.has(n),
    }
  })
})
const cursorTime = computed(() => (cursorIdx.value != null ? (cols.value[0]?.[cursorIdx.value] ?? null) : null))

function toggle(name, e) {
  const all = names.value
  const next = new Set(hidden.value)
  if (e.metaKey || e.ctrlKey) {
    next.has(name) ? next.delete(name) : next.add(name)
  } else {
    const onlyThis = all.every((n) => (n === name ? !next.has(n) : next.has(n)))
    next.clear()
    if (!onlyThis) all.forEach((n) => n !== name && next.add(n))
  }
  if (next.size === all.length) next.clear()
  hidden.value = next
  all.forEach((n, i) => {
    plot?.setSeries(i + 1, { show: !next.has(n) })
    if (props.compare) plot?.setSeries(all.length + i + 1, { show: !next.has(n) })
  })
}

// Markers for the track above the plot, recomputed whenever the plot draws.
const markers = computed(() => {
  void drawn.value
  if (!plot || !props.annotations) return []
  const w = box.value.width
  const out = []
  for (const b of props.bands) {
    const x0 = Math.max(0, plot.valToPos(b.started_ms / 1000, 'x'))
    const x1 = b.ended_ms == null ? w : Math.min(w, plot.valToPos(b.ended_ms / 1000, 'x'))
    if (x1 <= 0 || x0 >= w || x1 <= x0) continue
    out.push({ kind: 'band', left: x0, width: Math.max(3, x1 - x0), title: `Deployment ${b.target}${b.version ? ' ' + b.version : ''}, ${b.state}, from ${formatWhen(b.started_ms)}${b.ended_ms ? ' to ' + formatWhen(b.ended_ms) : ''}` })
  }
  for (const e of props.events) {
    const x = plot.valToPos(e.at_ms / 1000, 'x')
    if (x < 0 || x > w) continue
    out.push({ kind: 'event', left: x, title: `${formatWhen(e.at_ms)}: ${e.title}${e.text ? ', ' + e.text : ''}` })
  }
  return out
})

const tooltipSide = computed(() => (cursorPos.value.left > box.value.width * 0.6 ? 'left' : 'right'))
const noData = computed(() => !legend.value.some((r) => r.last != null))

defineExpose({ setData })
</script>

<template>
  <figure class="card flex min-w-0 flex-col" :data-chart="title" :data-bands="bands.length">
    <figcaption class="flex items-center gap-2 px-4 pt-3">
      <span class="card-title truncate">{{ title }}</span>
      <span v-if="unit" class="text-xs muted">{{ unit === 'bytes/s' ? 'per second' : unit === '%' ? 'percent' : unit }}</span>
      <slot name="actions" />
    </figcaption>
    <div class="relative mt-1 h-3" :style="{ marginLeft: box.left + 4 + 'px', width: box.width + 'px' }" aria-hidden="true">
      <template v-for="(m, i) in markers" :key="i">
        <span v-if="m.kind === 'band'" class="absolute top-1 h-1.5 rounded-full bg-[var(--color-band-edge)]" :style="{ left: m.left + 'px', width: m.width + 'px' }" :title="m.title" />
        <span v-else class="absolute top-0 h-2.5 w-2.5 -translate-x-1/2 rotate-45 rounded-[2px] bg-[var(--color-event)]" :style="{ left: m.left + 'px' }" :title="m.title" />
      </template>
    </div>
    <div class="relative px-1 transition-opacity" :class="loading ? 'opacity-50' : ''">
      <div ref="el" class="w-full overflow-hidden" role="img" :aria-label="`${title} chart; the table below has its numbers`"></div>
      <p v-if="noData && !loading && !live" class="pointer-events-none absolute inset-0 grid place-items-center text-sm muted">No data in this window</p>
      <Teleport v-if="overEl && cursorIdx != null && cursorTime != null" :to="overEl">
        <div class="pop pointer-events-none absolute z-10 min-w-[10rem] max-w-[18rem] px-2.5 py-2 text-xs"
          :style="{ top: Math.max(0, Math.min(cursorPos.top - 20, height - 30 - legend.length * 18)) + 'px', ...(tooltipSide === 'right' ? { left: cursorPos.left + 14 + 'px' } : { right: box.width - cursorPos.left + 14 + 'px' }) }">
          <div class="mb-1 whitespace-nowrap muted">{{ formatFull(cursorTime * 1000) }}</div>
          <div v-for="r in legend.filter((r) => !r.hidden)" :key="r.name" class="flex items-center gap-2 py-px">
            <span class="h-0.5 w-3 shrink-0 rounded" :style="{ background: r.color }" />
            <span class="num font-semibold">{{ r.at == null ? '–' : fmt(r.at) }}</span>
            <span class="truncate muted">{{ r.name }}</span>
            <span v-if="compare && r.atCompare != null" class="num ml-auto whitespace-nowrap pl-2 muted">{{ fmt(r.atCompare) }} {{ compareLabel }}</span>
          </div>
        </div>
      </Teleport>
    </div>
    <div class="overflow-x-auto px-2 pb-2">
      <table class="tbl !text-xs">
        <thead>
          <tr>
            <th class="!py-1.5">Series</th>
            <th class="r !py-1.5 max-sm:hidden">Min</th>
            <th class="r !py-1.5 max-sm:hidden">Mean</th>
            <th class="r !py-1.5">Max</th>
            <th class="r !py-1.5">{{ cursorTime != null ? new Date(cursorTime * 1000).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit', second: live ? '2-digit' : undefined }) : 'Last' }}</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="r in legend" :key="r.name" class="cursor-pointer select-none" :class="r.hidden ? 'opacity-45' : ''"
            :aria-pressed="!r.hidden" tabindex="0" :title="'Click to show only ' + r.name + '; Cmd or Ctrl-click to toggle it'"
            @click="toggle(r.name, $event)" @keydown.enter.space.prevent="toggle(r.name, $event)">
            <td class="!py-1">
              <span class="inline-flex items-center gap-2">
                <span class="h-0.5 w-3.5 shrink-0 rounded" :style="{ background: r.color }" />
                <span class="max-w-[14rem] truncate">{{ r.name }}</span>
              </span>
            </td>
            <td class="r num !py-1 muted max-sm:hidden">{{ fmt(r.min) }}</td>
            <td class="r num !py-1 muted max-sm:hidden">{{ fmt(r.avg) }}</td>
            <td class="r num !py-1 muted">{{ fmt(r.max) }}</td>
            <td class="r num !py-1 font-medium">{{ fmt(r.at !== undefined ? r.at : r.last) }}</td>
          </tr>
        </tbody>
      </table>
    </div>
  </figure>
</template>

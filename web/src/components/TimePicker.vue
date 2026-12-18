<script setup>
import { ref, computed, watch, onMounted, onUnmounted, nextTick } from 'vue'
import Icon from './Icon.vue'
import {
  PRESETS, CALENDAR_PRESETS, COMPARE, REFRESH, rangeLabel, presetFor, isRelative, parseExpr, resolve,
  shift, zoom, recentRanges, rememberRange, endsNow,
} from '../lib/time.js'
import { formatFull } from '../lib/format.js'

// The time controls for a history view, in one row: earlier and later, the range picker, zoom out,
// compare, and auto refresh. range is {from, to} expressions (see lib/time.js).
const props = defineProps({
  range: { type: Object, required: true },
  refresh: { type: String, default: 'off' },
  compare: { type: String, default: '' },
  showCompare: { type: Boolean, default: true },
  loading: Boolean,
  updatedAt: Number,
})
const emit = defineEmits(['update:range', 'update:refresh', 'update:compare', 'reload'])

const open = ref(false)
const root = ref(null)
const fromText = ref('')
const toText = ref('')
const error = ref('')
const recent = ref([])
const now = ref(Date.now())

const label = computed(() => rangeLabel(props.range, now.value))
const resolved = computed(() => resolve(props.range, now.value))
const relative = computed(() => isRelative(props.range))

function show() {
  now.value = Date.now()
  const p = presetFor(props.range)
  fromText.value = p || isNaN(Number(props.range.from)) ? props.range.from : fmtInput(Number(props.range.from))
  toText.value = p || isNaN(Number(props.range.to)) ? props.range.to : fmtInput(Number(props.range.to))
  error.value = ''
  recent.value = recentRanges()
  open.value = true
  nextTick(() => root.value?.querySelector('[aria-pressed="true"]')?.focus() ?? root.value?.querySelector('.tp-pop button')?.focus())
}
const fmtInput = (ms) => {
  const d = new Date(ms)
  const p = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`
}

function pick(r) {
  open.value = false
  if (r.from === props.range.from && r.to === props.range.to) return emit('reload')
  emit('update:range', { from: r.from, to: r.to })
}
function apply() {
  const n = Date.now()
  const f = parseExpr(fromText.value, n)
  const t = parseExpr(toText.value, n)
  if (f == null || t == null) return (error.value = 'Use now-6h, -2d, now/d, or a date such as 2026-11-14 09:00.')
  if (f >= t) return (error.value = 'From must be before To.')
  if (t - f < 6e4) return (error.value = 'The window must be at least a minute.')
  // Expressions that move with now stay expressions; typed dates become fixed times.
  const keep = (s, ms) => (/^(now|[+-]\d)/.test(s.trim()) ? (s.trim().startsWith('now') ? s.trim() : 'now' + s.trim()) : String(ms))
  const r = { from: keep(fromText.value, f), to: keep(toText.value, t) }
  rememberRange(r)
  pick(r)
}

function step(dir) {
  emit('update:range', shift(props.range, dir))
}
function zoomOut() {
  emit('update:range', zoom(props.range, 2))
}

function onDoc(e) {
  if (open.value && root.value && !root.value.contains(e.target)) open.value = false
}
function onEsc(e) {
  if (open.value && e.key === 'Escape') {
    open.value = false
    root.value?.querySelector('.tp-trigger')?.focus()
  }
}
onMounted(() => {
  document.addEventListener('pointerdown', onDoc)
  document.addEventListener('keydown', onEsc)
})
onUnmounted(() => {
  document.removeEventListener('pointerdown', onDoc)
  document.removeEventListener('keydown', onEsc)
})
watch(() => props.range, () => (now.value = Date.now()))

const selected = (p) => p.from === props.range.from && p.to === props.range.to
defineExpose({ show })
</script>

<template>
  <div ref="root" class="relative flex flex-wrap items-center gap-2" role="group" aria-label="Time controls">
    <div class="flex items-center">
      <button class="btn btn-icon rounded-r-none" aria-label="Earlier" title="Earlier (t ←)" @click="step(-1)"><Icon name="left" /></button>
      <button class="tp-trigger btn -ml-px rounded-none" :aria-expanded="open" aria-haspopup="dialog" aria-label="Time range"
        :title="`${formatFull(resolved.start)} – ${formatFull(resolved.end)}`" data-testid="time-range" @click="open ? (open = false) : show()">
        <Icon name="clock" class="muted" />
        <span class="max-w-[16rem] truncate">{{ label }}</span>
        <Icon name="down" :size="14" class="muted" />
      </button>
      <button class="btn btn-icon -ml-px rounded-l-none" aria-label="Later" title="Later (t →)" :disabled="endsNow(range)" @click="step(1)"><Icon name="right" /></button>
    </div>
    <button class="btn btn-icon" aria-label="Zoom out" title="Zoom out (t -)" @click="zoomOut"><Icon name="zoomout" /></button>

    <label v-if="showCompare" class="relative inline-flex items-center">
      <span class="sr-only">Compare with</span>
      <Icon name="compare" class="pointer-events-none absolute left-2.5 muted" />
      <select class="select !pl-8" :value="compare" @change="emit('update:compare', $event.target.value)">
        <option v-for="c in COMPARE" :key="c.key" :value="c.key">{{ c.label }}</option>
      </select>
    </label>

    <div class="flex items-center">
      <button class="btn btn-icon rounded-r-none" aria-label="Reload now" title="Reload now (r)" @click="emit('reload')">
        <Icon name="refresh" :class="loading ? 'animate-spin' : ''" />
      </button>
      <label class="relative -ml-px inline-flex items-center">
        <span class="sr-only">Auto refresh</span>
        <select class="select rounded-l-none" :value="refresh" :disabled="!relative" :title="relative ? 'Auto refresh' : 'A fixed window does not refresh'"
          @change="emit('update:refresh', $event.target.value)">
          <option v-for="r in REFRESH" :key="r.key" :value="r.key">{{ r.key === 'off' ? 'Auto off' : 'Every ' + r.label }}</option>
        </select>
      </label>
    </div>

    <div v-if="open" class="tp-pop pop absolute left-0 top-full z-30 mt-1.5 flex w-[min(34rem,calc(100vw-2rem))] flex-col sm:flex-row" role="dialog" aria-label="Choose a time range">
      <form class="flex flex-col gap-3 border-b border-[var(--color-border)] p-4 sm:w-1/2 sm:border-b-0 sm:border-r" @submit.prevent="apply">
        <div class="eyebrow">Custom range</div>
        <label class="field">From
          <input v-model="fromText" class="input font-mono text-[13px]" spellcheck="false" autocomplete="off" aria-label="From" />
        </label>
        <label class="field">To
          <input v-model="toText" class="input font-mono text-[13px]" spellcheck="false" autocomplete="off" aria-label="To" />
        </label>
        <p v-if="error" class="text-xs text-[var(--color-critical-text)]" role="alert">{{ error }}</p>
        <p v-else class="text-xs muted">now-6h, -2d, now/d for today, or a date such as {{ fmtInput(Date.now()).slice(0, 10) }} 09:00.</p>
        <button class="btn btn-primary" type="submit">Apply</button>
        <template v-if="recent.length">
          <div class="eyebrow mt-1">Recently used</div>
          <div class="flex flex-col">
            <button v-for="r in recent" :key="r.from + r.to" type="button" class="rounded px-2 py-1 text-left text-[13px] hover:bg-[var(--color-surface-2)]" @click="pick(r)">{{ rangeLabel(r) }}</button>
          </div>
        </template>
      </form>
      <div class="max-h-[60vh] overflow-y-auto p-2 sm:w-1/2">
        <div class="eyebrow px-2 pb-1 pt-2">Relative</div>
        <button v-for="p in PRESETS" :key="p.key" type="button" :aria-pressed="selected(p)"
          class="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-[13px] hover:bg-[var(--color-surface-2)]"
          :class="selected(p) ? 'font-semibold' : ''" @click="pick(p)">
          <Icon name="check" :class="selected(p) ? '' : 'invisible'" />{{ p.label }}
        </button>
        <div class="eyebrow mt-2 px-2 pb-1 pt-2">Calendar</div>
        <button v-for="p in CALENDAR_PRESETS" :key="p.key" type="button" :aria-pressed="selected(p)"
          class="flex w-full items-center gap-2 rounded-md px-2 py-1.5 text-left text-[13px] hover:bg-[var(--color-surface-2)]"
          :class="selected(p) ? 'font-semibold' : ''" @click="pick(p)">
          <Icon name="check" :class="selected(p) ? '' : 'invisible'" />{{ p.label }}
        </button>
      </div>
    </div>
  </div>
</template>

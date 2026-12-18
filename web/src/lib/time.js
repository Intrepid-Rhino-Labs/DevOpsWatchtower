// The time range every history view shares. A range is {from, to}, each an expression:
//   now, now-6h, now-7d, now/d (start of today), now-1d/d (start of yesterday), or unix milliseconds.
// Units: s m h d w M y. Ranges live in the URL as ?from=…&to=…, so a link opens the same window.

import { computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'

const UNIT_MS = { s: 1e3, m: 6e4, h: 3.6e6, d: 8.64e7, w: 6.048e8 }

export const DEFAULT_RANGE = { from: 'now-1h', to: 'now' }

// Presets: the quick list, in the order shown. key is the short name on buttons and in shortcuts.
export const PRESETS = [
  { key: '15m', from: 'now-15m', to: 'now', label: 'Last 15 minutes' },
  { key: '1h', from: 'now-1h', to: 'now', label: 'Last 1 hour' },
  { key: '6h', from: 'now-6h', to: 'now', label: 'Last 6 hours' },
  { key: '24h', from: 'now-24h', to: 'now', label: 'Last 24 hours' },
  { key: '3d', from: 'now-3d', to: 'now', label: 'Last 3 days' },
  { key: '7d', from: 'now-7d', to: 'now', label: 'Last 7 days' },
  { key: '30d', from: 'now-30d', to: 'now', label: 'Last 30 days' },
  { key: '90d', from: 'now-90d', to: 'now', label: 'Last 90 days' },
  { key: '1y', from: 'now-1y', to: 'now', label: 'Last 1 year' },
  { key: '2y', from: 'now-2y', to: 'now', label: 'Last 2 years' },
]
export const CALENDAR_PRESETS = [
  { key: 'today', from: 'now/d', to: 'now', label: 'Today so far' },
  { key: 'yesterday', from: 'now-1d/d', to: 'now/d', label: 'Yesterday' },
  { key: 'week', from: 'now/w', to: 'now', label: 'This week so far' },
]

function addUnits(d, n, unit) {
  const t = new Date(d)
  if (unit === 'M') t.setMonth(t.getMonth() + n)
  else if (unit === 'y') t.setFullYear(t.getFullYear() + n)
  else return new Date(d.getTime() + n * UNIT_MS[unit])
  return t
}

function roundDown(d, unit) {
  const t = new Date(d)
  switch (unit) {
    case 'y':
      t.setMonth(0, 1)
    // fall through
    case 'M':
      if (unit === 'M') t.setDate(1)
    // fall through
    case 'd':
      t.setHours(0, 0, 0, 0)
      break
    case 'w': {
      t.setHours(0, 0, 0, 0)
      const back = (t.getDay() + 6) % 7 // weeks start on Monday
      t.setDate(t.getDate() - back)
      break
    }
    case 'h':
      t.setMinutes(0, 0, 0)
      break
    case 'm':
      t.setSeconds(0, 0)
      break
  }
  return t
}

const EXPR = /^now((?:[+-]\d+[smhdwMy])*)(?:\/([smhdwMy]))?$/

// parseExpr turns an expression into unix milliseconds, or null when it is not one.
export function parseExpr(s, now = Date.now()) {
  if (s == null) return null
  s = String(s).trim()
  if (s === '') return null
  if (/^\d{10,}$/.test(s)) return Number(s)
  // A bare offset such as -6h, as Dynatrace writes it, means now-6h.
  if (/^[+-]\d/.test(s)) s = 'now' + s
  const m = s.match(EXPR)
  if (m) {
    let d = new Date(now)
    for (const [, sign, n, unit] of m[1].matchAll(/([+-])(\d+)([smhdwMy])/g)) d = addUnits(d, (sign === '-' ? -1 : 1) * Number(n), unit)
    if (m[2]) d = roundDown(d, m[2])
    return d.getTime()
  }
  // A date and time as typed: 2026-11-14 13:05, or anything Date can read.
  const t = Date.parse(s.includes('T') || !/^\d{4}-\d{2}-\d{2} /.test(s) ? s : s.replace(' ', 'T'))
  return Number.isNaN(t) ? null : t
}

export const isExpr = (s) => parseExpr(s) != null

export function resolve(range, now = Date.now()) {
  const end = parseExpr(range.to, now) ?? now
  const start = parseExpr(range.from, now) ?? end - 3.6e6
  return { start, end }
}

// Relative ranges end at now and move with it; they are the ones auto-refresh redraws.
export const isRelative = (range) => String(range.to).startsWith('now') && !String(range.to).includes('/')

// endsNow is true for a window that ends at the present, where there is nothing later to step to.
export const endsNow = (range) => range.to === 'now'

export const presetFor = (range) => [...PRESETS, ...CALENDAR_PRESETS].find((p) => p.from === range.from && p.to === range.to)

function shortSpan(ms) {
  for (const [u, n] of [['y', 3.1536e10], ['d', 8.64e7], ['h', 3.6e6], ['m', 6e4]]) {
    if (ms >= n && ms % n === 0) return `${ms / n}${u}`
  }
  return `${Math.round(ms / 6e4)}m`
}

// relativeFor gives now-<span> for a span that reads cleanly, so a zoom out that reaches now stays live.
function relativeFor(spanMs) {
  return { from: `now-${shortSpan(Math.round(spanMs / 6e4) * 6e4)}`, to: 'now' }
}

function fmtPoint(ms, withDate) {
  const d = new Date(ms)
  const time = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  return withDate ? d.toLocaleDateString([], { month: 'short', day: 'numeric' }) + ', ' + time : time
}

export function rangeLabel(range, now = Date.now()) {
  const p = presetFor(range)
  if (p) return p.label
  const { start, end } = resolve(range, now)
  if (endsNow(range) && /^now-\d+[smhdwMy]$/.test(range.from)) return `Last ${range.from.slice(4)}`
  const sameDay = new Date(start).toDateString() === new Date(end).toDateString()
  return `${fmtPoint(start, true)} – ${fmtPoint(end, !sameDay)}`
}

export const span = (range, now = Date.now()) => {
  const { start, end } = resolve(range, now)
  return end - start
}

// shift moves the window by its own length, back (-1) or forward (+1). Forward stops at now, and a window
// that reaches now becomes relative again.
export function shift(range, dir, now = Date.now()) {
  const { start, end } = resolve(range, now)
  const len = end - start
  const s = start + dir * len
  const e = end + dir * len
  if (e >= now - 1000) return relativeFor(len)
  return { from: String(Math.round(s)), to: String(Math.round(e)) }
}

// zoomOut doubles the span around the window's middle; zoomIn halves it.
export function zoom(range, factor, now = Date.now()) {
  const { start, end } = resolve(range, now)
  const mid = (start + end) / 2
  const len = Math.min(Math.max((end - start) * factor, 6e4), 2 * 3.1536e10)
  const s = mid - len / 2
  const e = mid + len / 2
  if (e >= now - 1000 || (endsNow(range) && factor > 1)) return relativeFor(len)
  return { from: String(Math.round(s)), to: String(Math.round(e)) }
}

export const absolute = (startMs, endMs) => ({ from: String(Math.round(startMs)), to: String(Math.round(endMs)) })

// Compare offsets: draw the same window shifted back, dashed, behind the current lines.
export const COMPARE = [
  { key: '', label: 'No comparison' },
  { key: 'prev', label: 'Previous period' },
  { key: '1d', label: 'Same time yesterday', ms: 8.64e7 },
  { key: '1w', label: 'Same time last week', ms: 6.048e8 },
]
export const compareOffset = (key, range, now = Date.now()) => {
  if (!key) return 0
  if (key === 'prev') return span(range, now)
  return COMPARE.find((c) => c.key === key)?.ms ?? 0
}

// toInputValue and fromInputValue convert to and from <input type="datetime-local">.
export function toInputValue(ms) {
  const d = new Date(ms)
  const p = (n) => String(n).padStart(2, '0')
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`
}

// useTimeRange reads and writes the shared range in the URL. A change pushes a history entry, so the
// browser's back button undoes a zoom.
export function useTimeRange() {
  const route = useRoute()
  const router = useRouter()
  const range = computed(() => {
    const from = route.query.from
    const to = route.query.to
    if (typeof from === 'string' && isExpr(from)) return { from, to: typeof to === 'string' && isExpr(to) ? to : 'now' }
    // The older ?range=6h links still open.
    const p = PRESETS.find((x) => x.key === route.query.range)
    return p ? { from: p.from, to: p.to } : DEFAULT_RANGE
  })
  const compare = computed(() => (typeof route.query.compare === 'string' ? route.query.compare : ''))
  function set(next, { replace = false } = {}) {
    const query = { ...route.query, from: next.from, to: next.to }
    delete query.range
    if (next.from === DEFAULT_RANGE.from && next.to === DEFAULT_RANGE.to) {
      delete query.from
      delete query.to
    }
    return (replace ? router.replace : router.push)({ query })
  }
  function setCompare(key) {
    const query = { ...route.query, compare: key }
    if (!key) delete query.compare
    return router.replace({ query })
  }
  return { range, set, compare, setCompare }
}

// Recently used ranges, newest first, kept in this browser only.
const RECENT_KEY = 'watchtower.recent-ranges'
export function recentRanges() {
  try {
    return JSON.parse(localStorage.getItem(RECENT_KEY) ?? '[]').filter((r) => isExpr(r.from) && isExpr(r.to))
  } catch {
    return []
  }
}
export function rememberRange(range) {
  if (presetFor(range)) return
  try {
    const list = [range, ...recentRanges().filter((r) => r.from !== range.from || r.to !== range.to)].slice(0, 5)
    localStorage.setItem(RECENT_KEY, JSON.stringify(list))
  } catch {
    /* storage may be off */
  }
}

// Refresh intervals for relative ranges; the choice is kept per browser.
export const REFRESH = [
  { key: 'off', label: 'Off', ms: 0 },
  { key: '10s', label: '10s', ms: 1e4 },
  { key: '30s', label: '30s', ms: 3e4 },
  { key: '1m', label: '1m', ms: 6e4 },
  { key: '5m', label: '5m', ms: 3e5 },
]

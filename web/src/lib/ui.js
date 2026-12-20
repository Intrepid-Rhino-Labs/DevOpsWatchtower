// Small composables: theme, media queries, polling that pauses in a hidden tab, and stored preferences.

import { ref, watch, onMounted, onUnmounted } from 'vue'

function readStore(key, fallback) {
  try {
    const v = localStorage.getItem(key)
    return v == null ? fallback : JSON.parse(v)
  } catch {
    return fallback
  }
}
function writeStore(key, value) {
  try {
    localStorage.setItem(key, JSON.stringify(value))
  } catch {
    /* storage may be off */
  }
}

// stored is a ref kept in localStorage, for per-browser conveniences only.
export function stored(key, fallback) {
  const r = ref(readStore(key, fallback))
  watch(r, (v) => writeStore(key, v), { deep: true })
  return r
}

// collapsed says, by id, which dashboard sections this browser has folded (true) or opened (false) from how
// they start (components/Section.vue).
export const collapsed = stored('watchtower.collapsed', {})

// theme is 'system', 'light' or 'dark'; anything but system stamps data-theme on <html>.
export const theme = stored('watchtower.theme', 'system')
// themeVersion changes whenever the colours in use change, so charts that read tokens can redraw.
export const themeVersion = ref(0)
function applyTheme() {
  const el = document.documentElement
  if (theme.value === 'system') el.removeAttribute('data-theme')
  else el.setAttribute('data-theme', theme.value)
  themeVersion.value++
}
watch(theme, applyTheme)
applyTheme()
window.matchMedia?.('(prefers-color-scheme: dark)').addEventListener?.('change', () => themeVersion.value++)

export function cycleTheme() {
  theme.value = { system: 'light', light: 'dark', dark: 'system' }[theme.value] ?? 'system'
}

export function useMedia(query) {
  const mql = window.matchMedia(query)
  const matches = ref(mql.matches)
  const on = (e) => (matches.value = e.matches)
  onMounted(() => mql.addEventListener('change', on))
  onUnmounted(() => mql.removeEventListener('change', on))
  return matches
}

// usePoll runs fn now and then every ms (a number or a ref), skipping ticks while the tab is hidden and
// catching up when it shows again.
export function usePoll(fn, ms) {
  let timer = 0
  const interval = () => (typeof ms === 'object' ? ms.value : ms)
  const tick = async () => {
    clearTimeout(timer)
    if (!document.hidden) {
      try {
        await fn()
      } catch {
        /* the page shows its own error */
      }
    }
    const n = interval()
    if (n > 0) timer = setTimeout(tick, n)
  }
  const onVisible = () => !document.hidden && tick()
  onMounted(() => {
    tick()
    document.addEventListener('visibilitychange', onVisible)
  })
  onUnmounted(() => {
    clearTimeout(timer)
    document.removeEventListener('visibilitychange', onVisible)
  })
  if (typeof ms === 'object') watch(ms, () => tick())
  return { refresh: tick }
}

// token reads a colour token's current value.
export const token = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim()

export const seriesColor = (i) => token(`--color-series-${(i % 8) + 1}`)

// copyText puts text on the clipboard; it resolves false where the browser refuses.
export async function copyText(text) {
  try {
    await navigator.clipboard.writeText(text)
    return true
  } catch {
    return false
  }
}

// Number, size, time and duration formatting shared by every page.

export function formatBytes(v) {
  if (v == null || Number.isNaN(v)) return 'n/a'
  const units = ['B', 'KB', 'MB', 'GB', 'TB']
  let i = 0
  while (Math.abs(v) >= 1024 && i < units.length - 1) {
    v /= 1024
    i++
  }
  return `${v.toFixed(Math.abs(v) >= 100 || i === 0 ? 0 : 1)} ${units[i]}`
}

export function formatAgo(ms, now) {
  const s = Math.max(0, Math.round((now - ms) / 1000))
  if (s < 60) return `${s}s ago`
  if (s < 3600) return `${Math.round(s / 60)}m ago`
  if (s < 86400) return `${Math.round(s / 3600)}h ago`
  return `${Math.round(s / 86400)}d ago`
}

// formatDuration gives a compact length such as 45s, 12m, 3h 20m or 2d 4h.
export function formatDuration(seconds) {
  if (seconds == null || Number.isNaN(seconds)) return 'n/a'
  const s = Math.round(Math.abs(seconds))
  if (s < 60) return `${s}s`
  if (s < 3600) return `${Math.floor(s / 60)}m`
  if (s < 86400) {
    const h = Math.floor(s / 3600)
    const m = Math.floor((s % 3600) / 60)
    return m ? `${h}h ${m}m` : `${h}h`
  }
  const d = Math.floor(s / 86400)
  const h = Math.floor((s % 86400) / 3600)
  return h ? `${d}d ${h}h` : `${d}d`
}

// formatUptime is a host's time since boot for a narrow column: like formatDuration up to a week, then
// whole days (9d, 412d), since past a week the hours no longer matter.
export function formatUptime(seconds) {
  if (seconds == null || Number.isNaN(seconds)) return '—'
  return seconds < 7 * 86400 ? formatDuration(seconds) : `${Math.floor(seconds / 86400)}d`
}

export const pct = (v) => (v == null || Number.isNaN(v) ? 'n/a' : `${v.toFixed(0)}%`)

// formatUnit renders a chart value in its unit; short drops decimals for axis ticks.
export function formatUnit(v, unit, short = false) {
  if (v == null || Number.isNaN(v)) return ''
  switch (unit) {
    case 'bytes':
      return formatBytes(v)
    case 'bytes/s':
      return formatBytes(v) + '/s'
    case '%':
      return (short || Math.abs(v) >= 10 ? v.toFixed(0) : v.toFixed(1)) + '%'
    default: {
      const a = Math.abs(v)
      if (a >= 1e9) return (v / 1e9).toFixed(1) + 'G'
      if (a >= 1e6) return (v / 1e6).toFixed(1) + 'M'
      if (a >= 1e4) return (v / 1e3).toFixed(1) + 'k'
      if (a >= 100 || Number.isInteger(v)) return v.toFixed(0)
      return v.toFixed(short ? 1 : 2)
    }
  }
}

const sameDay = (a, b) => a.getFullYear() === b.getFullYear() && a.getMonth() === b.getMonth() && a.getDate() === b.getDate()

// formatWhen is a date and time for lists: the time alone today, the date and time otherwise.
export function formatWhen(ms, now = Date.now()) {
  const d = new Date(ms)
  const time = d.toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })
  if (sameDay(d, new Date(now))) return time
  const sameYear = d.getFullYear() === new Date(now).getFullYear()
  return d.toLocaleDateString([], { month: 'short', day: 'numeric', year: sameYear ? undefined : 'numeric' }) + ', ' + time
}

export const formatFull = (ms) => new Date(ms).toLocaleString([], { dateStyle: 'medium', timeStyle: 'medium' })

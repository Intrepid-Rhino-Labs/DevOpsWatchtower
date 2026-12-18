// Shared words and colours for status pages.

export const headline = {
  operational: 'All systems operational',
  maintenance: 'Maintenance in progress',
  degraded: 'Some systems are degraded',
  partial_outage: 'Partial outage',
  major_outage: 'Major outage',
}

export const stateColor = {
  operational: 'var(--color-good)',
  maintenance: 'var(--color-accent-fill)',
  degraded: 'var(--color-warning)',
  partial_outage: 'var(--color-serious)',
  major_outage: 'var(--color-critical)',
  unknown: 'var(--color-silenced)',
}

export const impactWords = { none: 'No impact', minor: 'Minor', major: 'Major', critical: 'Critical' }

// dayState is the colour key for one day of a component's history: the worst incident that day, else the
// share of checks that passed, else no data.
export function dayState(d) {
  if (d.worst && d.worst !== 'operational') return d.worst
  if (d.uptime_pct == null) return 'unknown'
  if (d.uptime_pct >= 99.9) return 'operational'
  if (d.uptime_pct >= 99) return 'degraded'
  if (d.uptime_pct >= 95) return 'partial_outage'
  return 'major_outage'
}

export function dayLabel(date, d) {
  const when = new Date(`${date}T00:00:00Z`).toLocaleDateString(undefined, { month: 'short', day: 'numeric', timeZone: 'UTC' })
  const parts = []
  if (d.uptime_pct != null) parts.push(`${d.uptime_pct}% up`)
  if (d.worst === 'maintenance') parts.push('maintenance')
  else if (d.worst && d.worst !== 'operational') parts.push(d.worst.replace('_', ' '))
  if (!parts.length) parts.push('no data')
  return `${when}: ${parts.join(', ')}`
}

export const fmtTime = (ms) => new Date(ms).toLocaleString(undefined, { month: 'short', day: 'numeric', hour: '2-digit', minute: '2-digit' })

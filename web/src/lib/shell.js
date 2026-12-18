// State the shell shares with pages: the palette and help sheet, and the counts on the navigation.

import { ref } from 'vue'
import { api } from '../api.js'

export const paletteOpen = ref(false)
export const helpOpen = ref(false)

// counts are what the navigation badges show: alarms firing now and deployments running.
export const counts = ref({ firing: 0, pending: 0, running: 0, down: 0 })

export async function refreshCounts() {
  const [alarms, deploys, fleet] = await Promise.allSettled([
    api('/api/v1/alarms'),
    api('/api/v1/deployments?limit=50'),
    api('/api/v1/fleet'),
  ])
  const next = { ...counts.value }
  if (alarms.status === 'fulfilled') {
    const list = alarms.value?.alarms ?? []
    // A silenced alarm sends no email and is not counted as firing.
    next.firing = list.filter((a) => a.state === 'firing' && !a.silenced).length
    next.pending = list.filter((a) => a.state === 'pending' && !a.silenced).length
  }
  if (deploys.status === 'fulfilled') next.running = (deploys.value?.deployments ?? []).filter((d) => d.state === 'running').length
  if (fleet.status === 'fulfilled') next.down = (fleet.value?.sources ?? []).filter((s) => s.status === 'down').length
  counts.value = next
}

// sources is every source name, for the palette; loaded when the palette opens.
export const sources = ref([])
export async function loadSources() {
  try {
    const r = await api('/api/v1/fleet')
    sources.value = [
      ...(r.sources ?? []).map((s) => ({ name: s.source, group: s.group, status: s.status })),
      ...(r.retired ?? []).map((s) => ({ name: s.source, group: s.group, status: s.reason === 'sleep' ? 'asleep' : 'retired' })),
    ]
  } catch {
    /* the palette still has pages and actions */
  }
}

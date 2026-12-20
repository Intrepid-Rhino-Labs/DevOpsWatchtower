<script setup>
import { ref, computed, inject } from 'vue'
import { api } from '../api.js'
import { nameOf, reportedOf, loadNames } from '../lib/names.js'
import SourceBeside from '../components/SourceBeside.vue'
import NameEdit from '../components/NameEdit.vue'
import { formatBytes, formatAgo, formatUnit, formatUptime, formatWhen, pct } from '../lib/format.js'
import { usePoll, stored } from '../lib/ui.js'
import { counts } from '../lib/shell.js'
import { useShortcuts } from '../lib/keys.js'
import Sparkline from '../components/Sparkline.vue'
import StatusDot from '../components/StatusDot.vue'
import Stat from '../components/Stat.vue'
import Meter from '../components/Meter.vue'
import PageHeader from '../components/PageHeader.vue'
import Icon from '../components/Icon.vue'
import EmptyState from '../components/EmptyState.vue'
import Section from '../components/Section.vue'
import Paged from '../components/Paged.vue'
import EcsTasks from '../components/EcsTasks.vue'
import EnrollMac from '../components/EnrollMac.vue'

// Sources are hosts (the agent's machine metrics), apps (numbers an app pushes) and the collector's own
// uptime checks. Hosts are tables by group; a group an admin marks on demand expects its hosts to stop
// and start, so its stopped hosts fold into its card instead of the Offline list.
const me = inject('me')
const isAdmin = computed(() => me.value?.role === 'admin')
// On a Mac, an admin gets Enroll my Mac in the header.
const onMac = /mac/i.test(navigator.userAgentData?.platform ?? navigator.platform ?? '')
const enrollingMac = ref(false)
const data = ref(null)
const error = ref('')
const notice = ref('')
const filter = ref('')
const filterEl = ref(null)
const view = stored('watchtower.fleet-view', 'table')
const colorBy = stored('watchtower.fleet-color', 'status')
const sort = stored('watchtower.fleet-sort', { key: 'status', dir: 1 })

async function load() {
  loadNames()
  try {
    data.value = await api('/api/v1/fleet')
    error.value = ''
  } catch (e) {
    error.value = e.message
  }
}
const poll = usePoll(load, 10000)

useShortcuts([
  { keys: 'f', label: 'Filter the fleet', group: 'Fleet', run: () => filterEl.value?.focus() },
  { keys: 'v', label: 'Switch table and tiles', group: 'Fleet', run: () => (view.value = view.value === 'table' ? 'tiles' : 'table') },
])

const settings = computed(() => data.value?.groups ?? {})
const onDemand = (g) => !!settings.value[g]?.on_demand
const groupOf = (r) => r.group || 'ungrouped'
const matches = (r) => {
  const q = filter.value.trim().toLowerCase()
  return !q || r.source.toLowerCase().includes(q) || groupOf(r).toLowerCase().includes(q)
}

const rank = { down: 0, late: 1, up: 2 }
const columns = [
  { key: 'source', label: 'Host' },
  { key: 'status', label: 'Status' },
  { key: 'cpu_pct', label: 'CPU' },
  { key: 'mem_pct', label: 'Memory' },
  { key: 'worst_disk_pct', label: 'Fullest disk' },
  { key: 'net_bytes_per_s', label: 'Network' },
  { key: 'uptime_s', label: 'Uptime' },
  { key: 'last_seen_ms', label: 'Last seen' },
]
// A host up for less than an hour has just restarted, which is worth seeing at a glance.
const RECENT_BOOT_S = 3600
const bootTitle = (row) => (row.uptime_s == null ? 'Uptime unknown while the host is not reporting' : `Booted ${formatWhen(data.value.now_ms - row.uptime_s * 1000, data.value.now_ms)}`)
function setSort(key) {
  sort.value = sort.value.key === key ? { key, dir: -sort.value.dir } : { key, dir: key === 'source' || key === 'status' ? 1 : -1 }
}
function compare(a, b) {
  const { key, dir } = sort.value
  let x
  if (key === 'status') x = rank[a.status] - rank[b.status] || a.source.localeCompare(b.source)
  else if (key === 'source') x = a.source.localeCompare(b.source)
  else x = (a[key] ?? -1) - (b[key] ?? -1)
  return x * dir
}

// A new filter or sort starts each list at its first page.
const listKey = computed(() => `${filter.value}|${sort.value.key}|${sort.value.dir}`)
const filtering = computed(() => !!filter.value.trim())

const sources = computed(() => data.value?.sources ?? [])
const hosts = computed(() => sources.value.filter((r) => (r.kind ?? 'host') === 'host'))
// Hosts whose agent is older than the release the collector offers, and those already asked to update.
const newer = (a, b) => {
  const p = (v) => (/^v\d+\.\d+\.\d+$/.test(v ?? '') ? v.slice(1).split('.').map(Number) : null)
  const x = p(a), y = p(b)
  if (!x) return false
  if (!y) return true
  for (let i = 0; i < 3; i++) if (x[i] !== y[i]) return x[i] > y[i]
  return false
}
const agentRelease = computed(() => data.value?.agents?.version ?? '')
const updating = computed(() => new Set(data.value?.agents?.updating ?? []))
const behind = computed(() => (agentRelease.value ? hosts.value.filter((h) => h.status !== 'down' && h.specs?.agent_version && newer(agentRelease.value, h.specs.agent_version)) : []))
const behindNotAsked = computed(() => behind.value.filter((h) => !updating.value.has(h.source)))
async function updateAgents() {
  try {
    const r = await api('/api/v1/admin/agents/update', { method: 'POST', body: { sources: behindNotAsked.value.map((h) => h.source) } })
    notice.value = `Asked ${r.requested} ${r.requested === 1 ? 'agent' : 'agents'} to update to ${r.version}. Each starts within 10 minutes.`
    await load()
  } catch (e) {
    error.value = e.message
  }
}
const apps = computed(() => sources.value.filter((r) => r.kind === 'app' && matches(r)))
const services = computed(() => sources.value.filter((r) => r.kind === 'service' && matches(r)).sort((a, b) => rank[a.status] - rank[b.status] || a.source.localeCompare(b.source)))
const vcpu = (n) => (n == null ? '' : `${Number.isInteger(n) ? n : n.toFixed(2).replace(/0+$/, '')} vCPU`)
const serviceSize = (r) => [vcpu(r.specs?.cpus), r.specs?.mem_total_bytes ? formatBytes(r.specs.mem_total_bytes) : '', r.service?.launch_type].filter(Boolean).join(' · ')
const probeSource = computed(() => sources.value.find((r) => r.kind === 'probe'))
const offline = computed(() => data.value?.retired ?? [])
// A Mac that said goodbye for sleep is asleep, not stopped.
const asleep = (r) => r.reason === 'sleep'
const reasonText = (r) => (asleep(r) ? 'asleep' : r.reason)

// Host groups, problems first. An on-demand group is listed even when every host in it is stopped.
const groups = computed(() => {
  const out = new Map()
  const add = (g) => out.get(g) ?? out.set(g, { name: g, rows: [], stopped: [] }).get(g)
  for (const r of hosts.value) if (matches(r)) add(groupOf(r)).rows.push(r)
  for (const r of offline.value) if (onDemand(groupOf(r)) && matches(r)) add(groupOf(r)).stopped.push(r)
  return [...out.values()]
    .map((g) => ({ ...g, rows: [...g.rows].sort(compare) }))
    .sort((a, b) => worst(a) - worst(b) || a.name.localeCompare(b.name))
})
const worst = (g) => (g.rows.length ? Math.min(...g.rows.map((r) => rank[r.status])) : 3)
// Newest first.
const offlineList = computed(() => offline.value.filter((r) => !onDemand(groupOf(r)) && matches(r)).sort((a, b) => b.at_ms - a.at_ms || a.source.localeCompare(b.source)))

const tally = computed(() => ({
  up: hosts.value.filter((r) => r.status === 'up').length,
  late: hosts.value.filter((r) => r.status === 'late').length,
  down: hosts.value.filter((r) => r.status === 'down').length,
  stopped: offline.value.filter((r) => onDemand(groupOf(r))).length,
}))
const avgCpu = computed(() => {
  const v = hosts.value.map((r) => r.cpu_pct).filter((x) => x != null)
  return v.length ? v.reduce((a, b) => a + b, 0) / v.length : null
})
const busiest = computed(() => [...hosts.value].filter((r) => r.cpu_pct != null).sort((a, b) => b.cpu_pct - a.cpu_pct)[0])

// Uptime checks: the collector stores probe.up, probe.duration_seconds and probe.status per probe.
const checks = computed(() => {
  const by = new Map()
  for (const s of probeSource.value?.latest ?? []) {
    const name = s.labels?.probe
    if (!name) continue
    const c = by.get(name) ?? by.set(name, { name }).get(name)
    if (s.metric === 'probe.up') c.up = s.value
    if (s.metric === 'probe.status') c.status = s.value
    if (s.metric === 'probe.duration_seconds') {
      c.seconds = s.value
      c.spark = s.spark
    }
  }
  return [...by.values()].sort((a, b) => (a.up ?? 1) - (b.up ?? 1) || a.name.localeCompare(b.name))
})
const passing = computed(() => checks.value.filter((c) => c.up === 1).length)

// A host's size under its name: instance type, vCPUs, memory, disk.
function sizeLine(r) {
  const sp = r.specs
  if (!sp) return ''
  return [sp.instance_type || sp.model, sp.cpus ? `${sp.cpus} vCPU` : '', sp.mem_total_bytes ? formatBytes(sp.mem_total_bytes) : '', sp.disk_total_bytes ? `${formatBytes(sp.disk_total_bytes)} disk` : '']
    .filter(Boolean).join(' · ')
}
const labelText = (labels) => Object.entries(labels ?? {}).map(([k, v]) => `${k}=${v}`).join(', ')
// A gauge named for a time (..._seconds, ..._at, ..._ran, ..._timestamp) whose value is a Unix time (2001 to
// tomorrow), such as a backup's last success or when a deploy follower last ran, reads as how long ago it was;
// durations in seconds are far smaller than that. A size or count needs the name too, since it can fall in that range.
const isTimestamp = (s) => !s.counter && /_(seconds|at|ran|timestamp)$/.test(s.metric) && s.value >= 1e9 && s.value <= Date.now() / 1000 + 86400
const seriesValue = (s) => {
  if (s.value == null) return 'n/a'
  if (isTimestamp(s)) return formatAgo(s.value * 1000, Date.now())
  return formatUnit(s.value, '') + (s.counter ? '/s' : '')
}
const seriesTitle = (s) =>
  isTimestamp(s) ? new Date(s.value * 1000).toLocaleString() : s.counter ? 'a counter, shown as its rate per second' : 'the last value pushed'
const ms = (seconds) => (seconds == null ? 'n/a' : seconds < 0.001 ? '<1 ms' : seconds < 1 ? `${Math.round(seconds * 1000)} ms` : `${seconds.toFixed(2)} s`)

async function setOnDemand(group, on) {
  notice.value = ''
  try {
    await api(`/api/v1/admin/groups/${encodeURIComponent(group)}`, { method: 'PUT', body: { on_demand: on } })
    notice.value = on ? `${group} is now on-demand: its hosts may stop and start without counting as offline.` : `${group} is no longer on-demand.`
    await poll.refresh()
  } catch (e) {
    notice.value = e.message
  }
}

// Tiles: colour by state (status colours, with the state named in the tile), or by a percentage on the
// sequential blue ramp in seven steps, with the number printed in the tile.
const metricKey = { cpu: 'cpu_pct', mem: 'mem_pct', disk: 'worst_disk_pct' }
function tileStyle(r) {
  if (colorBy.value === 'status') {
    const c = { up: 'var(--color-good)', late: 'var(--color-warning)', down: 'var(--color-critical)' }[r.status]
    return { background: `color-mix(in srgb, ${c} 14%, var(--color-surface))`, borderColor: c }
  }
  const v = r[metricKey[colorBy.value]]
  if (v == null) return { background: 'var(--color-surface-2)' }
  const step = Math.min(7, Math.max(1, Math.ceil((v / 100) * 7)))
  return { background: `var(--color-seq-${step})`, borderColor: 'transparent', color: step >= 4 ? '#fff' : '#0b0b0b' }
}
const tileValue = (r) => (colorBy.value === 'status' ? r.status : pct(r[metricKey[colorBy.value]]))
</script>

<template>
  <section>
    <PageHeader title="Fleet">
      <template #sub>
        <template v-if="data">{{ hosts.length }} hosts in {{ new Set(hosts.map(groupOf)).size }} groups<template v-if="apps.length || probeSource">, {{ apps.length }} {{ apps.length === 1 ? 'app' : 'apps' }}<template v-if="checks.length">, {{ checks.length }} uptime {{ checks.length === 1 ? 'check' : 'checks' }}</template><template v-if="services.length">, {{ services.length }} ECS {{ services.length === 1 ? 'service' : 'services' }}</template></template>; refreshed every 10 s</template>
      </template>
      <template #actions>
        <label class="relative flex items-center">
          <Icon name="search" class="pointer-events-none absolute left-2.5 muted" />
          <input ref="filterEl" v-model="filter" class="input w-44 !pl-8" placeholder="Filter" aria-label="Filter sources" />
        </label>
        <button v-if="isAdmin && onMac" class="btn" data-testid="enroll-my-mac" @click="enrollingMac = true"><Icon name="laptop" />Enroll my Mac</button>
        <div class="seg" role="group" aria-label="View">
          <button :aria-pressed="view === 'table'" @click="view = 'table'"><Icon name="table" :size="14" />Table</button>
          <button :aria-pressed="view === 'tiles'" @click="view = 'tiles'"><Icon name="tiles" :size="14" />Tiles</button>
        </div>
      </template>
    </PageHeader>

    <p v-if="error" class="notice notice-error mb-4" role="alert"><Icon name="warn" />{{ error }}</p>
    <p v-if="notice" class="notice mb-4" role="status" data-testid="notice">{{ notice }}</p>
    <p v-if="behind.length" class="notice mb-4 flex-wrap" data-testid="agents-behind">
      <Icon name="info" />
      <span class="flex-1">{{ behind.length }} {{ behind.length === 1 ? 'host runs' : 'hosts run' }} an agent older than {{ agentRelease }}<template v-if="behind.length - behindNotAsked.length">, {{ behind.length - behindNotAsked.length }} updating</template>.</span>
      <button v-if="isAdmin && behindNotAsked.length" class="btn btn-sm" @click="updateAgents">Update {{ behindNotAsked.length === behind.length ? (behind.length === 1 ? 'it' : 'them') : 'the rest' }}</button>
    </p>

    <div v-if="data" class="mb-6 grid grid-cols-2 gap-3 md:grid-cols-3 xl:grid-cols-5">
      <Stat label="Hosts" :tone="tally.down ? 'critical' : tally.late ? 'warning' : 'good'">
        <span class="num">{{ tally.up }}</span><span class="text-base font-normal muted"> up</span>
        <template #sub>
          <span :class="tally.down ? 'font-medium text-[var(--color-critical-text)]' : ''">{{ tally.down }} down</span>, <span :class="tally.late ? 'font-medium text-[var(--color-warning-text)]' : ''">{{ tally.late }} late</span><template v-if="tally.stopped">, {{ tally.stopped }} stopped</template>
        </template>
      </Stat>
      <Stat label="Uptime checks" :tone="checks.length ? (passing === checks.length ? 'good' : 'critical') : undefined"
        :value="checks.length ? `${passing} of ${checks.length}` : 'none'" :sub="checks.length ? (passing === checks.length ? 'all passing' : `${checks.length - passing} failing`) : 'probes in the rules file'" />
      <Stat label="Alarms firing" :value="counts.firing" :tone="counts.firing ? 'critical' : 'good'" :sub="counts.pending ? `${counts.pending} pending` : 'nothing pending'" to="/alarms" />
      <Stat label="Deployments running" :value="counts.running" :tone="counts.running ? 'warning' : undefined" sub="alarm email held while they run" to="/deployments" />
      <Stat label="Mean host CPU" :value="pct(avgCpu)" :sub="busiest ? `busiest ${busiest.source}, ${pct(busiest.cpu_pct)}` : ''" class="max-xl:hidden" />
    </div>

    <EmptyState v-if="data && !sources.length && !offline.length" icon="server" title="No sources have pushed yet" text="Make an enrollment code in Settings and run the agent on a host.">
      <RouterLink to="/settings/enrollment" class="btn mt-3">Enroll a host</RouterLink>
    </EmptyState>
    <p v-else-if="data && filter && !groups.length && !apps.length && !offlineList.length" class="py-8 text-center text-sm muted">No source matches “{{ filter }}”.</p>

    <!-- Hosts, as tables by group -->
    <template v-if="view === 'table'">
      <Section v-for="g in groups" :id="`fleet:group:${g.name}`" :key="g.name" :title="g.name" :reveal="filtering" class="mb-5 overflow-hidden" :data-group="g.name">
        <template #head>
          <span v-if="onDemand(g.name)" class="badge" data-testid="on-demand" title="Hosts in this group start and stop as work needs them">
            <Icon name="refresh" :size="12" />on-demand
          </span>
          <span class="text-xs muted">
            <template v-if="onDemand(g.name)">{{ g.rows.length }} running, {{ g.stopped.length }} stopped</template>
            <template v-else>{{ g.rows.length }} {{ g.rows.length === 1 ? 'host' : 'hosts' }}</template>
          </span>
          <span v-if="g.rows.some((r) => r.status !== 'up')"><StatusDot :status="g.rows.some((r) => r.status === 'down') ? 'down' : 'late'"
            :label="`${g.rows.filter((r) => r.status !== 'up').length} need a look`" /></span>
          <label v-if="isAdmin" class="ml-auto inline-flex cursor-pointer items-center gap-2 text-xs muted" title="Hosts that start and stop as work needs them, such as a pool of test runners">
            <input type="checkbox" class="h-3.5 w-3.5 accent-[var(--color-accent-fill)]" :checked="onDemand(g.name)" @change="setOnDemand(g.name, $event.target.checked)" />
            On-demand
          </label>
        </template>
        <Paged v-if="g.rows.length" v-slot="{ items }" :items="g.rows" :size="20" :label="`${g.name} hosts`" :reset="listKey">
        <table class="tbl">
          <thead class="max-md:hidden">
            <tr>
              <th v-for="c in columns" :key="c.key" :aria-sort="sort.key === c.key ? (sort.dir > 0 ? 'ascending' : 'descending') : 'none'">
                <button class="inline-flex items-center gap-1 hover:text-[var(--color-text)]" @click="setSort(c.key)">
                  {{ c.label }}<Icon v-if="sort.key === c.key" :name="sort.dir > 0 ? 'up' : 'down'" :size="12" />
                </button>
              </th>
              <th>CPU, 15 min</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="row in items" :key="row.source" data-testid="fleet-row"
              class="max-md:flex max-md:flex-wrap max-md:items-center max-md:gap-x-4 max-md:gap-y-1 max-md:border-b max-md:border-[var(--color-border)] max-md:px-4 max-md:py-2.5 max-md:[&>td]:border-0 max-md:[&>td]:p-0">
              <td class="font-medium max-md:grow max-md:basis-[55%]">
                <RouterLink :to="`/hosts/${row.source}`" class="link" :title="row.source">{{ nameOf(row.source) }}</RouterLink>
                <span v-if="row.must_stay" class="badge ml-2 align-middle" data-testid="must-stay" title="It should never stop: an alarm fires if it stops, is terminated or goes silent">must stay up</span>
                <div v-if="row.gone" class="mt-0.5 text-[11px] font-medium text-[var(--color-critical-text)]" data-testid="gone">{{ row.gone.reason === 'terminated' ? 'EC2 says its instance is terminated' : `said it is stopping (${row.gone.reason})` }}</div>
                <div v-if="reportedOf(row.source)" class="mt-0.5 text-[11px]"><SourceBeside :source="row.source" /></div>
                <div v-if="sizeLine(row)" class="mt-0.5 text-[11px] font-normal muted" data-testid="size">{{ sizeLine(row) }}</div>
              </td>
              <td class="max-md:basis-[30%] max-md:text-right"><StatusDot :status="row.status" /></td>
              <td><span class="mr-1 text-xs muted md:hidden">CPU</span><Meter :value="row.cpu_pct" label="CPU busy" /></td>
              <td><span class="mr-1 text-xs muted md:hidden">Mem</span><Meter :value="row.mem_pct" :warn="85" :crit="95" label="Memory used" /></td>
              <td :title="row.worst_disk_mount ? `Fullest disk: ${row.worst_disk_mount}` : ''">
                <span class="mr-1 text-xs muted md:hidden">Disk</span><Meter :value="row.worst_disk_pct" :label="`Fullest disk ${row.worst_disk_mount ?? ''}`" />
                <span v-if="row.worst_disk_mount" class="ml-1 text-xs muted max-lg:hidden">{{ row.worst_disk_mount }}</span>
              </td>
              <td class="num"><span class="mr-1 text-xs muted md:hidden">Net</span>{{ row.net_bytes_per_s == null ? 'n/a' : formatBytes(row.net_bytes_per_s) + '/s' }}</td>
              <td class="num max-md:hidden" data-testid="uptime" :title="bootTitle(row)"
                :class="row.uptime_s != null && row.uptime_s < RECENT_BOOT_S ? 'font-medium text-[var(--color-warning-text)]' : ''">{{ formatUptime(row.uptime_s) }}</td>
              <td class="num muted max-md:hidden">{{ formatAgo(row.last_seen_ms, data.now_ms) }}</td>
              <td class="max-md:ml-auto"><Sparkline :values="row.cpu_spark" /></td>
            </tr>
          </tbody>
        </table>
        </Paged>
        <p v-else class="px-4 py-3 text-sm muted">No host in this group is running now.</p>
        <details v-if="g.stopped.length" class="border-t border-[var(--color-border)]" data-testid="stopped">
          <summary class="cursor-pointer px-4 py-2 text-xs muted hover:text-[var(--color-text)]">{{ g.stopped.length }} stopped in the last 7 days</summary>
          <Paged v-slot="{ items }" :items="g.stopped" :label="`stopped ${g.name} hosts`" :reset="listKey">
          <ul class="divide-y divide-[var(--color-border)] text-sm">
            <li v-for="r in items" :key="r.source" class="flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-2" data-testid="retired-row">
              <RouterLink :to="`/hosts/${r.source}`" class="link" :title="r.source">{{ nameOf(r.source) }}</RouterLink>
              <SourceBeside :source="r.source" class="text-xs" />
              <StatusDot :status="asleep(r) ? 'asleep' : 'retired'" />
              <span v-if="!asleep(r)" class="muted">{{ r.reason }}</span>
              <span class="ml-auto muted">{{ formatAgo(r.at_ms, data.now_ms) }}</span>
            </li>
          </ul>
          </Paged>
        </details>
      </Section>
    </template>

    <!-- Hosts, as tiles -->
    <template v-else>
      <div class="mb-4 flex flex-wrap items-center gap-3">
        <span class="text-sm muted">Colour by</span>
        <div class="seg" role="group" aria-label="Colour tiles by">
          <button v-for="[k, l] in [['status', 'State'], ['cpu', 'CPU'], ['mem', 'Memory'], ['disk', 'Fullest disk']]" :key="k" :aria-pressed="colorBy === k" @click="colorBy = k">{{ l }}</button>
        </div>
        <div v-if="colorBy !== 'status'" class="flex items-center gap-1.5 text-xs muted" aria-label="Scale">
          0%<span v-for="i in 7" :key="i" class="h-3 w-5 first:rounded-l last:rounded-r" :style="{ background: `var(--color-seq-${i})` }" />100%
        </div>
      </div>
      <Section v-for="g in groups" :id="`fleet:group:${g.name}`" :key="g.name" :title="g.name" :reveal="filtering" plain class="mb-6">
        <template #head>
          <span class="text-xs muted">{{ g.rows.length }} {{ g.rows.length === 1 ? 'host' : 'hosts' }}</span>
          <span v-if="onDemand(g.name)" class="badge"><Icon name="refresh" :size="12" />on-demand</span>
          <span v-if="g.stopped.length" class="text-xs muted">{{ g.stopped.length }} stopped</span>
          <StatusDot v-if="worst(g) < 2" :status="worst(g) === 0 ? 'down' : 'late'" :label="`${g.rows.filter((r) => r.status !== 'up').length} need a look`" />
        </template>
        <Paged v-slot="{ items }" :items="[...g.rows.map((row) => ({ row })), ...g.stopped.map((r) => ({ r }))]" :size="60" :label="`${g.name} hosts`" :reset="listKey">
        <div class="grid grid-cols-[repeat(auto-fill,minmax(9.5rem,1fr))] gap-2">
          <template v-for="{ row, r } in items" :key="(row ?? r).source">
          <RouterLink v-if="row" :to="`/hosts/${row.source}`" data-testid="fleet-tile"
            class="flex h-24 flex-col justify-between rounded-lg border-2 p-2.5 transition-transform hover:-translate-y-0.5"
            :style="tileStyle(row)" :title="`${row.source}: ${row.status}, CPU ${pct(row.cpu_pct)}, memory ${pct(row.mem_pct)}, disk ${pct(row.worst_disk_pct)}`">
            <span class="min-w-0">
              <span class="block truncate text-sm font-semibold">{{ nameOf(row.source) }}</span>
              <SourceBeside :source="row.source" class="block text-[10px] leading-tight" />
              <span v-if="row.specs?.cpus && !reportedOf(row.source)" class="block truncate text-[11px] opacity-75">{{ row.specs.cpus }} vCPU · {{ formatBytes(row.specs.mem_total_bytes) }}</span>
            </span>
            <span class="flex items-end justify-between gap-1">
              <span class="text-xl font-semibold leading-none">{{ tileValue(row) }}</span>
              <span v-if="colorBy !== 'status'" class="text-[11px] opacity-80">{{ row.status }}</span>
            </span>
          </RouterLink>
          <RouterLink v-else :to="`/hosts/${r.source}`"
            class="flex h-24 flex-col justify-between rounded-lg border-2 border-dashed border-[var(--color-border-strong)] p-2.5 muted" :title="`${r.source}: ${asleep(r) ? 'asleep' : `stopped, ${r.reason}`}`">
            <span class="min-w-0">
              <span class="block truncate text-sm font-semibold">{{ nameOf(r.source) }}</span>
              <SourceBeside :source="r.source" class="block text-[10px] leading-tight" />
            </span>
            <span class="text-sm">{{ asleep(r) ? 'asleep' : 'stopped' }}</span>
          </RouterLink>
          </template>
        </div>
        </Paged>
      </Section>
    </template>

    <!-- ECS services, read from AWS: no host of their own -->
    <Section v-if="services.length" id="fleet:services" title="ECS services" :reveal="filtering" class="mb-6 overflow-hidden" data-testid="services">
      <template #head>
        <span class="badge">{{ services.length }}</span>
        <StatusDot v-if="services.some((r) => r.status !== 'up')" :status="services.some((r) => r.status === 'down') ? 'down' : 'late'" :label="`${services.filter((r) => r.status !== 'up').length} need a look`" />
        <span class="text-xs muted">from CloudWatch and the ECS API, each minute; CPU and memory are of the task's reservation</span>
      </template>
      <Paged v-slot="{ items }" :items="services" :size="20" label="ECS services" :reset="listKey">
      <table class="tbl">
        <thead class="max-md:hidden">
          <tr><th>Service</th><th>Cluster</th><th>Status</th><th>Tasks</th><th>CPU</th><th>Memory</th><th>CPU, 15 min</th></tr>
        </thead>
        <tbody>
          <tr v-for="row in items" :key="row.source" data-testid="service-row" :data-service="row.source"
            class="max-md:flex max-md:flex-wrap max-md:items-center max-md:gap-x-4 max-md:gap-y-1 max-md:border-b max-md:border-[var(--color-border)] max-md:px-4 max-md:py-2.5 max-md:[&>td]:border-0 max-md:[&>td]:p-0">
            <td class="font-medium max-md:grow max-md:basis-[55%]">
              <RouterLink :to="`/hosts/${row.source}`" class="link" :title="row.source">{{ nameOf(row.source) }}</RouterLink>
              <div v-if="serviceSize(row)" class="mt-0.5 text-[11px] font-normal muted">{{ serviceSize(row) }}</div>
            </td>
            <td class="max-md:hidden"><span class="badge">{{ row.service?.cluster }}</span></td>
            <td class="max-md:basis-[30%] max-md:text-right"><StatusDot :status="row.status" /></td>
            <td class="num" :title="row.service?.tasks_pending ? `${row.service.tasks_pending} pending` : ''">
              <span class="mr-1 text-xs muted md:hidden">Tasks</span>
              <span :class="row.service && row.service.tasks_running < row.service.tasks_desired ? 'font-medium text-[var(--color-warning-text)]' : ''">
                {{ row.service?.tasks_running ?? 'n/a' }} of {{ row.service?.tasks_desired ?? 'n/a' }}</span>
            </td>
            <td><span class="mr-1 text-xs muted md:hidden">CPU</span><Meter :value="row.cpu_pct" label="CPU, of the task's reservation" /></td>
            <td><span class="mr-1 text-xs muted md:hidden">Mem</span><Meter :value="row.mem_pct" :warn="85" :crit="95" label="Memory, of the task's reservation" /></td>
            <td class="max-md:ml-auto"><Sparkline :values="row.cpu_spark" /></td>
          </tr>
        </tbody>
      </table>
      </Paged>
    </Section>

    <EcsTasks />

    <!-- Apps and uptime checks: what they push, not machine numbers -->
    <Section v-if="apps.length || checks.length" id="fleet:apps" title="Apps and uptime checks" :reveal="filtering" plain class="mb-6 mt-2">
      <template #head><StatusDot v-if="checks.some((c) => c.up === 0)" status="down" :label="`${checks.filter((c) => c.up === 0).length} failing`" /></template>
      <div class="grid items-start gap-4 lg:grid-cols-2">
        <Section v-if="checks.length" id="fleet:checks" title="Uptime checks" :level="3" class="overflow-hidden" data-testid="checks-card">
          <template #lead><Icon name="ok" class="muted" /></template>
          <template #head>
            <StatusDot v-if="checks.some((c) => c.up === 0)" status="down" :label="`${checks.filter((c) => c.up === 0).length} failing`" />
            <span class="text-xs muted">run by the collector from the rules file</span>
            <span class="ml-auto text-xs muted">{{ formatAgo(probeSource.last_seen_ms, data.now_ms) }}</span>
          </template>
          <Paged v-slot="{ items }" :items="checks" label="uptime checks">
          <table class="tbl">
            <thead><tr><th>Check</th><th>Result</th><th class="r">Response</th><th class="r max-sm:hidden">HTTP</th><th>15 min</th></tr></thead>
            <tbody>
              <tr v-for="c in items" :key="c.name" :data-check="c.name">
                <td class="font-medium"><NameEdit :name-key="`probe:${c.name}`" :own="c.name" :editable="isAdmin" /></td>
                <td><StatusDot :status="c.up === 1 ? 'up' : c.up == null ? 'late' : 'down'" :label="c.up === 1 ? 'passing' : c.up == null ? 'no result' : 'failing'" /></td>
                <td class="r num">{{ ms(c.seconds) }}</td>
                <td class="r num muted max-sm:hidden">{{ c.status ?? '–' }}</td>
                <td><Sparkline v-if="c.spark" :values="c.spark" auto /></td>
              </tr>
            </tbody>
          </table>
          </Paged>
        </Section>
        <Section v-for="a in apps" :id="`fleet:app:${a.source}`" :key="a.source" :title="a.source" :reveal="filtering" class="overflow-hidden" data-testid="app-card" :data-app="a.source">
          <template #lead><Icon name="deploy" class="muted" /></template>
          <template #title><RouterLink :to="`/hosts/${a.source}`" class="card-title link">{{ a.source }}</RouterLink></template>
          <template #head>
            <StatusDot :status="a.status" />
            <span v-if="a.group" class="badge">{{ a.group }}</span>
            <span class="ml-auto text-xs muted">{{ formatAgo(a.last_seen_ms, data.now_ms) }}</span>
          </template>
          <EmptyState v-if="!a.latest?.length" icon="info" title="Nothing pushed in the last 15 minutes" />
          <Paged v-else v-slot="{ items }" :items="a.latest" :label="`${a.source} metrics`">
          <table class="tbl">
            <thead><tr><th>Metric</th><th class="r">Now</th><th>15 min</th></tr></thead>
            <tbody>
              <tr v-for="s in items" :key="s.metric + labelText(s.labels)">
                <td class="max-w-0 w-full">
                  <div class="truncate font-medium" :title="s.metric">{{ s.metric }}</div>
                  <div v-if="labelText(s.labels)" class="truncate text-xs muted">{{ labelText(s.labels) }}</div>
                </td>
                <td class="r num whitespace-nowrap" :title="seriesTitle(s)">{{ seriesValue(s) }}</td>
                <td><Sparkline :values="s.spark" auto /></td>
              </tr>
            </tbody>
          </table>
          </Paged>
        </Section>
      </div>
    </Section>

    <Section v-if="offlineList.length" id="fleet:offline" title="Offline" folded :reveal="filtering" class="mb-8" data-testid="retired">
      <template #head>
        <span class="badge" data-testid="retired-count">{{ offlineList.length }}</span>
        <span class="text-xs muted">stopped on purpose or asleep (a goodbye, a terminated EC2 instance, or removed by an admin), so their silence raises no alarm; listed for 7 days</span>
      </template>
      <Paged v-slot="{ items }" :items="offlineList" label="offline hosts" :reset="listKey">
      <ul class="divide-y divide-[var(--color-border)] text-sm">
        <li v-for="r in items" :key="r.source" class="flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-2" data-testid="retired-row">
          <RouterLink :to="`/hosts/${r.source}`" class="link font-medium" :title="r.source">{{ nameOf(r.source) }}</RouterLink>
          <SourceBeside :source="r.source" class="text-xs" />
          <span class="badge">{{ r.group || 'ungrouped' }}</span>
          <span>{{ reasonText(r) }}</span>
          <span class="ml-auto muted">{{ formatAgo(r.at_ms, data.now_ms) }}</span>
        </li>
      </ul>
      </Paged>
    </Section>
    <EnrollMac v-model:open="enrollingMac" />
  </section>
</template>

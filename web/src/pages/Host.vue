<script setup>
import { ref, computed, watch } from 'vue'
import { api } from '../api.js'
import { formatBytes, formatAgo, formatWhen, formatUnit } from '../lib/format.js'
import { useTimeRange, resolve, isRelative, absolute, zoom, shift, compareOffset, COMPARE, REFRESH } from '../lib/time.js'
import { usePoll, stored } from '../lib/ui.js'
import { useShortcuts } from '../lib/keys.js'
import TimeChart from '../components/TimeChart.vue'
import TimePicker from '../components/TimePicker.vue'
import PageHeader from '../components/PageHeader.vue'
import StatusDot from '../components/StatusDot.vue'

// A Mac that said goodbye for sleep is asleep; any other goodbye leaves a host offline.
const retiredRow = (r) => ({ ...r, status: r.reason === 'sleep' ? 'asleep' : 'retired' })
import Section from '../components/Section.vue'
import Paged from '../components/Paged.vue'
import Stat from '../components/Stat.vue'
import Meter from '../components/Meter.vue'
import Icon from '../components/Icon.vue'
import EmptyState from '../components/EmptyState.vue'
import NameEdit from '../components/NameEdit.vue'
import { names, nameOf, hidden, loadNames } from '../lib/names.js'
import SourceBeside from '../components/SourceBeside.vue'
import { inject } from 'vue'

const props = defineProps({ source: { type: String, required: true } })
const me = inject('me')
const isAdmin = computed(() => me.value?.role === 'admin')
loadNames()
const { range, set, compare, setCompare } = useTimeRange()
const refresh = stored('watchtower.refresh', '1m')
const annotations = stored('watchtower.annotations', true)
const columns = stored('watchtower.host-columns', 2)

const data = ref(null)
const cmp = ref(null)
const error = ref('')
const loading = ref(false)
const containers = ref([])
const events = ref([])
const windows = ref([])
const pushed = ref([])
const row = ref(null)
const nowMs = ref(Date.now())
const updatedAt = ref(0)
let seq = 0

const src = computed(() => encodeURIComponent(props.source))

// What an admin says about this one host. Must stay up: it should never stop, so it is never taken off the
// fleet (by its own goodbye, or by EC2 saying its instance is terminated) and its going missing is an
// alarm. Remove: take a host that is down off the fleet, for one that stopped for good without a goodbye.
const said = ref('')
const removing = ref(false)
const whyGone = (g) => (g.reason === 'terminated' ? 'EC2 says its instance is terminated' : g.reason === 'removed' ? 'taken off the fleet' : `it said it is stopping (${g.reason})`)
async function setMustStay(on) {
  said.value = ''
  try {
    await api(`/api/v1/admin/sources/${src.value}`, { method: 'PUT', body: { must_stay: on } })
    said.value = on
      ? `${nameOf(props.source)} must stay up: it is never taken off the fleet, and an alarm fires if it stops, is terminated or goes silent for 2 minutes.`
      : `${nameOf(props.source)} may stop again: a goodbye or a terminated instance takes it off the fleet with no alarm.`
    await poll.refresh()
  } catch (e) {
    said.value = e.message
  }
}
async function remove() {
  said.value = ''
  try {
    await api(`/api/v1/admin/sources/${src.value}/remove`, { method: 'POST' })
    said.value = `${nameOf(props.source)} is off the fleet. If it reports again, it comes back.`
    await poll.refresh()
  } catch (e) {
    said.value = e.message
  } finally {
    removing.value = false
  }
}
// span gives a window to the API in whole seconds: the end rounded up, so something that began in the
// last second is in it, and the length kept exact, so 6 hours stays within raw samples.
function span(start, end) {
  const e = Math.ceil(end / 1000)
  return `start=${e - Math.round((end - start) / 1000)}&end=${e}`
}

async function load() {
  const my = ++seq
  loading.value = true
  const { start, end } = resolve(range.value)
  const q = span(start, end)
  const offset = compareOffset(compare.value, range.value)
  try {
    const [host, cont, ev, win, metrics, fleet, earlier] = await Promise.all([
      api(`/api/v1/hosts/${src.value}?${q}`),
      api(`/api/v1/hosts/${src.value}/containers`).catch(() => ({ containers: [] })),
      api(`/api/v1/events?source=${src.value}&${q}`).catch(() => ({ events: [] })),
      api(`/api/v1/hosts/${src.value}/deployments?${q}`).catch(() => ({ deployments: [] })),
      api(`/api/v1/hosts/${src.value}/metrics`).catch(() => ({ metrics: [] })),
      api('/api/v1/fleet').catch(() => null),
      offset ? api(`/api/v1/hosts/${src.value}?${span(start - offset, end - offset)}`).catch(() => null) : null,
    ])
    const charts = await Promise.all(chartOrder(metrics.metrics ?? []).slice(0, 20).map((m) => pushedChart(m, start, end)))
    if (my !== seq) return
    data.value = host
    cmp.value = earlier
    containers.value = cont.containers ?? []
    events.value = ev.events ?? []
    windows.value = win.deployments ?? []
    pushed.value = charts
    row.value = fleet?.sources?.find((s) => s.source === props.source) ?? (fleet?.retired?.find((s) => s.source === props.source) ? retiredRow(fleet.retired.find((s) => s.source === props.source)) : null)
    nowMs.value = fleet?.now_ms ?? Date.now()
    updatedAt.value = Date.now()
    error.value = ''
  } catch (e) {
    if (my === seq) error.value = e.message
  } finally {
    if (my === seq) loading.value = false
  }
}

// chartOrder leaves out *.info series, which are a constant 1 carrying labels, and puts utilization and
// running counts first, so an imported service's page leads with what changes.
function chartOrder(names) {
  const rank = (n) => (/_utilization$/.test(n) ? 0 : /tasks_(running|desired)$/.test(n) ? 1 : 2)
  return names.filter((n) => !/\.info$/.test(n)).sort((a, b) => rank(a) - rank(b) || a.localeCompare(b))
}

// pushedChart charts one pushed metric over the window, a line per label set. Pushed metrics are read
// raw, so a window older than the raw retention comes back empty.
async function pushedChart(metric, start, end) {
  const res = await api(`/api/v1/query?metric=${encodeURIComponent(metric)}&source=${src.value}&${span(start, end)}&max_points=480`)
  const times = [...new Set(res.series.flatMap((s) => s.points.map((p) => p[0])))].sort((a, b) => a - b)
  const index = new Map(times.map((t, i) => [t, i]))
  const series = {}
  for (const s of res.series) {
    const name = Object.entries(s.labels).filter(([k]) => k !== 'source').map(([k, v]) => `${k}=${v}`).join(', ') || metric
    const v = new Array(times.length).fill(null)
    for (const [t, val] of s.points) v[index.get(t)] = val
    series[name] = v
  }
  return { name: metric, times, series }
}

const relative = computed(() => isRelative(range.value))
const refreshMs = computed(() => (relative.value ? (REFRESH.find((r) => r.key === refresh.value)?.ms ?? 0) : 0))
const poll = usePoll(load, refreshMs)
watch([() => range.value.from, () => range.value.to, compare, () => props.source], () => poll.refresh())

const win = computed(() => (data.value?.start_ms ? { start: data.value.start_ms, end: data.value.end_ms } : null))
const hasData = (c) => Object.values(c.series).some((v) => v.some((x) => x != null))
// isHost is false for a source that sends no host metrics, such as an imported ECS service: its page
// shows only its own series.
const isHost = computed(() => !data.value || (data.value.charts ?? []).some(hasData))
const charts = computed(() => {
  const all = data.value?.charts ?? []
  const some = all.filter(hasData)
  return some.length ? some : all.filter((c) => c.name !== 'Swap')
})
// compareSeries aligns the earlier window's values with the current grid, from the end.
function compareSeries(name) {
  const c = cmp.value?.charts?.find((x) => x.name === name)
  if (!c || !data.value) return null
  const n = data.value.times.length
  const out = {}
  for (const [k, v] of Object.entries(c.series)) {
    const pad = n - v.length
    out[k] = pad >= 0 ? [...new Array(pad).fill(null), ...v] : v.slice(-n)
  }
  return out
}
const compareLabel = computed(() => ({ prev: 'before', '1d': 'a day earlier', '1w': 'a week earlier' })[compare.value] ?? 'earlier')

const lastOf = (name, series) => {
  const v = data.value?.charts?.find((c) => c.name === name)?.series?.[series] ?? []
  for (let i = v.length - 1; i >= 0; i--) if (v[i] != null) return v[i]
  return null
}
// bootMount is the API's BootMount: bootloader mounts are small and often full by design, so the fullest
// disk leaves them out, while the Disks card and the disk-space chart still show them.
const bootMount = (m) => m === '/boot' || m === '/efi' || m.startsWith('/boot/')
const worstDisk = computed(() => {
  const c = data.value?.charts?.find((x) => x.name === 'Disk space')
  let best = null
  for (const [mount, v] of Object.entries(c?.series ?? {})) {
    if (bootMount(mount)) continue
    const last = [...v].reverse().find((x) => x != null)
    if (last != null && (best == null || last > best.v)) best = { mount, v: last }
  }
  return best
})
const tone = (v, warn = 80, crit = 90) => (v == null ? undefined : v >= crit ? 'critical' : v >= warn ? 'warning' : undefined)

function onZoom({ start, end }) {
  set(absolute(start, end))
}
const zoomOut = () => set(zoom(range.value, 2))

useShortcuts([
  { keys: 't left', label: 'Earlier', group: 'Time', run: () => set(shift(range.value, -1)) },
  { keys: 't right', label: 'Later', group: 'Time', run: () => range.value.to !== 'now' && set(shift(range.value, 1)) },
  { keys: 't -', label: 'Zoom out', group: 'Time', run: zoomOut },
  { keys: 't +', label: 'Zoom in', group: 'Time', run: () => set(zoom(range.value, 0.5)) },
  { keys: 'r', label: 'Reload', group: 'Time', run: () => poll.refresh() },
  { keys: 'a', label: 'Show or hide annotations', group: 'Charts', run: () => (annotations.value = !annotations.value) },
])

const info = computed(() => data.value?.info)
// Pushed series named for a percentage or a size chart in that unit.
const pushedUnit = (name) => (/_(utilization|pct|percent)$/.test(name) ? '%' : /_bytes$/.test(name) ? 'bytes' : '')
const specs = computed(() => data.value?.specs)
// The host's size in one line: instance type, CPUs and model, memory, disk.
const specLine = computed(() => {
  const sp = specs.value
  if (!sp) return ''
  const cpu = sp.cpus ? `${sp.cpus} vCPU${sp.cpu_model ? ' (' + sp.cpu_model + ')' : ''}` : ''
  return [sp.instance_type || sp.model, cpu, sp.mem_total_bytes ? `${formatBytes(sp.mem_total_bytes)} memory` : '', sp.disk_total_bytes ? `${formatBytes(sp.disk_total_bytes)} disk` : '',
    sp.agent_version ? `agent ${sp.agent_version}` : '']
    .filter(Boolean).join(' · ')
})
const memLine = computed(() => {
  const total = specs.value?.mem_total_bytes
  const used = lastOf('Memory', 'used')
  return total && used != null ? `${formatBytes((used / 100) * total)} of ${formatBytes(total)}` : ''
})
// A network share that grows as it fills, like EFS (which reports 8 EiB): its size means nothing, so show
// what it holds instead of a percentage.
const elastic = (d) => d.network && d.size_bytes >= 2 ** 60
const worstDiskLine = computed(() => {
  if (!worstDisk.value) return ''
  const d = specs.value?.disks?.find((x) => x.mount === worstDisk.value.mount)
  return d?.used_bytes != null ? `${d.mount}, ${formatBytes(d.used_bytes)} of ${formatBytes(d.size_bytes)}` : worstDisk.value.mount
})
// The lists under the charts start with the newest, so what is happening now is on their first page.
const newestWindows = computed(() => [...windows.value].sort((a, b) => b.started_ms - a.started_ms))
const newestEvents = computed(() => [...events.value].sort((a, b) => b.at_ms - a.at_ms))
const runningDeploys = computed(() => windows.value.filter((w) => w.state === 'running'))
</script>

<template>
  <section>
    <PageHeader :title="nameOf(source)">
      <template #pre>
        <nav class="mb-1 flex items-center gap-1 text-xs muted" aria-label="Breadcrumb">
          <RouterLink to="/" class="hover:underline">Fleet</RouterLink>
          <Icon name="right" :size="12" />
          <span>{{ row?.group || 'ungrouped' }}</span>
          <template v-if="names[source] || isAdmin"><Icon name="right" :size="12" /><NameEdit :name-key="source" :own="source" :editable="isAdmin" /></template>
        </nav>
      </template>
      <template #sub>
        <span class="inline-flex flex-wrap items-center gap-x-3 gap-y-1">
          <SourceBeside :source="source" />
          <StatusDot v-if="row" :status="row.status" pill />
          <span v-if="info">{{ info.os }}, kernel {{ info.kernel }}, {{ info.arch }}</span>
          <span v-if="specLine" class="font-medium text-[var(--color-text-2)]" data-testid="specs">{{ specLine }}</span>
          <span v-if="row?.last_seen_ms">seen {{ formatAgo(row.last_seen_ms, nowMs) }}</span>
          <span v-if="row?.reason && row.reason !== 'sleep'">offline: {{ row.reason }}</span>
          <span v-if="row?.must_stay" class="badge" data-testid="must-stay" title="It should never stop: an alarm fires if it stops, is terminated or goes silent">must stay up</span>
          <span v-if="row?.gone" class="font-medium text-[var(--color-critical-text)]" data-testid="gone">missing: {{ whyGone(row.gone) }}</span>
          <span v-if="hidden[source]" data-testid="hidden-name">this server reports a name that {{ hidden[source] }} already goes by, so it isn't shown</span>
        </span>
      </template>
      <template #actions>
        <template v-if="isAdmin && row && !row.reason && row.kind === 'host'">
          <label class="inline-flex cursor-pointer items-center gap-2 text-sm" title="A host that should never stop. It is never taken off the fleet, and an alarm fires if it stops, is terminated or goes silent for 2 minutes.">
            <input type="checkbox" class="h-4 w-4 accent-[var(--color-accent-fill)]" data-testid="must-stay-toggle" :checked="!!row.must_stay" @change="setMustStay($event.target.checked)" />
            Must stay up
          </label>
          <template v-if="row.status === 'down' && !row.must_stay">
            <button v-if="!removing" class="btn" data-testid="remove-host" title="Take this host off the fleet: it stopped for good. If it reports again, it comes back." @click="removing = true">Remove from fleet</button>
            <template v-else>
              <button class="btn btn-danger" data-testid="remove-host-confirm" @click="remove">Remove {{ nameOf(source) }}</button>
              <button class="btn" @click="removing = false">Cancel</button>
            </template>
          </template>
        </template>
        <RouterLink v-if="isHost" :to="`/hosts/${source}/live`" class="btn"><Icon name="live" />Live<span class="text-xs muted">1 s</span></RouterLink>
      </template>
    </PageHeader>

    <div class="relative z-20 -mx-4 md:sticky mb-4 flex flex-wrap items-center gap-2 border-b border-[var(--color-border)] bg-[var(--color-bg)]/95 px-4 py-2 backdrop-blur md:top-0 md:-mx-6 md:px-6 lg:-mx-8 lg:px-8">
      <TimePicker :range="range" :refresh="refresh" :compare="compare" :loading="loading" :updated-at="updatedAt"
        @update:range="set" @update:refresh="refresh = $event" @update:compare="setCompare" @reload="poll.refresh()" />
      <div class="ml-auto flex items-center gap-2">
        <span v-if="data && data.tier !== 'raw'" class="badge !whitespace-normal" data-testid="tier" title="Older and longer windows read averages, so short spikes are smoothed">
          From {{ data.tier }} rollups, averaged per {{ data.step_ms >= 3600000 ? Math.round(data.step_ms / 3600000) + ' hours' : Math.round(data.step_ms / 60000) + ' minutes' }}.
        </span>
        <button class="btn btn-sm" :aria-pressed="annotations" title="Deployment windows and events on the charts (a)" @click="annotations = !annotations">
          <span class="h-2 w-2 rotate-45 rounded-[1px]" :style="{ background: annotations ? 'var(--color-event)' : 'var(--color-border-strong)' }" />Annotations
        </button>
        <div class="seg max-lg:hidden" role="group" aria-label="Chart columns">
          <button :aria-pressed="columns === 1" aria-label="One column" title="One column" @click="columns = 1"><Icon name="table" :size="14" /></button>
          <button :aria-pressed="columns === 2" aria-label="Two columns" title="Two columns" @click="columns = 2"><Icon name="tiles" :size="14" /></button>
        </div>
      </div>
    </div>

    <p v-if="error" class="notice notice-error mb-4" role="alert"><Icon name="warn" />{{ error }}</p>
    <p v-if="said" class="notice mb-4" role="status" data-testid="host-said">{{ said }}</p>

    <div v-if="runningDeploys.length" class="notice mb-4">
      <Icon name="deploy" />
      <span>Deploying now: <b v-for="(w, i) in runningDeploys" :key="w.id">{{ i ? ', ' : '' }}{{ w.target }}{{ w.version ? ' ' + w.version : '' }}</b>. Alarm email is held while it runs.</span>
      <RouterLink to="/deployments" class="link ml-auto whitespace-nowrap">Deployments</RouterLink>
    </div>

    <div v-if="data && isHost" class="mb-5 grid grid-cols-2 gap-3 sm:grid-cols-3 xl:grid-cols-5">
      <Stat label="CPU busy" :value="formatUnit(lastOf('CPU', 'busy'), '%')" :tone="tone(lastOf('CPU', 'busy'))"
        :sub="[specs?.cpus ? `of ${specs.cpus} vCPU` : '', lastOf('CPU', 'iowait') != null ? `iowait ${formatUnit(lastOf('CPU', 'iowait'), '%')}` : ''].filter(Boolean).join(', ')" />
      <Stat label="Memory used" :value="formatUnit(lastOf('Memory', 'used'), '%')" :tone="tone(lastOf('Memory', 'used'), 85, 95)"
        :sub="[memLine, lastOf('Swap', 'used') ? `swap ${formatBytes(lastOf('Swap', 'used'))}` : ''].filter(Boolean).join(', ') || 'no swap in use'" />
      <Stat label="Load" :value="lastOf('Load', '1 min')?.toFixed(2) ?? 'n/a'" :sub="lastOf('Load', '15 min') != null ? `15 min ${lastOf('Load', '15 min').toFixed(2)}` : ''" />
      <Stat label="Network" :value="formatUnit((lastOf('Network', 'received') ?? 0) + (lastOf('Network', 'sent') ?? 0), 'bytes/s')"
        :sub="`in ${formatUnit(lastOf('Network', 'received'), 'bytes/s')}, out ${formatUnit(lastOf('Network', 'sent'), 'bytes/s')}`" />
      <Stat label="Fullest disk" :value="worstDisk ? formatUnit(worstDisk.v, '%') : 'n/a'" :tone="tone(worstDisk?.v, 80, 90)" :sub="worstDiskLine" class="max-xl:hidden sm:max-xl:block" />
    </div>

    <Section v-if="specs?.disks?.length" id="host:disks" title="Disks" class="mb-5 overflow-hidden" data-testid="disks">
      <template #head><span v-if="specs.disk_total_bytes != null" class="text-xs muted">{{ formatBytes(specs.disk_total_bytes) }} on this host, now</span></template>
      <Paged v-slot="{ items }" :items="specs.disks" label="disks" :reset="source">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead><tr><th>Mount</th><th class="max-sm:hidden">Device</th><th>Used</th><th class="r">Size</th><th class="r max-sm:hidden">Free</th></tr></thead>
          <tbody>
            <tr v-for="d in items" :key="d.mount" :data-disk="d.mount">
              <td class="font-medium">{{ d.mount }}<span v-if="bootMount(d.mount)" class="badge ml-2" title="Holds the bootloader; left out of the fullest disk">boot</span><span v-if="d.network" class="badge ml-2" title="Mounted over the network; not counted in this host's disk total">network</span></td>
              <td class="muted max-sm:hidden">{{ d.device }}<template v-if="d.fstype">, {{ d.fstype }}</template></td>
              <td v-if="elastic(d)" class="num">{{ d.used_bytes == null ? 'n/a' : formatBytes(d.used_bytes) }}</td>
              <td v-else><Meter :value="d.used_bytes == null ? null : (100 * d.used_bytes) / d.size_bytes" :label="`${d.mount} used`" /></td>
              <td class="r num">{{ elastic(d) ? 'no limit' : formatBytes(d.size_bytes) }}</td>
              <td class="r num muted max-sm:hidden">{{ elastic(d) ? 'no limit' : d.used_bytes == null ? 'n/a' : formatBytes(d.size_bytes - d.used_bytes) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <Section v-if="containers.length" id="host:containers" title="Containers" class="mb-5 overflow-hidden" data-testid="containers">
      <template #head>
        <span class="text-xs muted">{{ containers.length }}, now</span>
        <StatusDot v-if="containers.some((c) => !c.up)" status="down" :label="`${containers.filter((c) => !c.up).length} down`" />
      </template>
      <Paged v-slot="{ items }" :items="containers" label="containers" :reset="source">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead>
            <tr><th>Name</th><th>State</th><th class="r">CPU</th><th>Memory</th><th class="r">Restarts</th><th class="max-sm:hidden">Image</th></tr>
          </thead>
          <tbody>
            <tr v-for="c in items" :key="c.name" :data-container="c.name">
              <td class="font-medium">{{ c.name }}</td>
              <td>
                <StatusDot :status="c.up ? 'up' : 'down'" :label="c.state + (c.healthy === 0 ? ', unhealthy' : '') + (c.oom_killed ? ', OOM killed' : '')" />
              </td>
              <td class="r">{{ c.cpu_pct == null ? 'n/a' : c.cpu_pct.toFixed(0) + '%' }}</td>
              <td>{{ c.mem_bytes == null ? 'n/a' : formatBytes(c.mem_bytes) }}<span v-if="c.mem_limit_bytes" class="muted"> of {{ formatBytes(c.mem_limit_bytes) }}</span></td>
              <td class="r">{{ c.restarts ?? 'n/a' }}</td>
              <td class="max-sm:hidden muted">{{ c.image }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <Section v-if="data && isHost" id="host:charts" title="Host metrics" plain>
      <div class="grid gap-4" :class="columns === 2 ? 'lg:grid-cols-2' : ''">
      <TimeChart v-for="c in charts" :key="c.name" :title="c.name" :unit="c.unit" :times="data.times" :series="c.series"
        :compare="compare ? compareSeries(c.name) : null" :compare-label="compareLabel" :events="events" :bands="windows"
        :annotations="annotations" :window="win" sync-key="host" :loading="loading" @zoom="onZoom" @zoomout="zoomOut" />
      </div>
    </Section>
    <div v-else-if="!data && !error" class="grid gap-4 lg:grid-cols-2" aria-hidden="true">
      <div v-for="i in 4" :key="i" class="card h-[290px] animate-pulse bg-[var(--color-surface-2)]" />
    </div>

    <Section v-if="pushed.length" id="host:pushed" :title="isHost ? 'App metrics' : 'Metrics'" plain :class="isHost ? 'mt-8' : ''">
      <template #head><span class="text-xs muted">{{ pushed.length }}</span></template>
      <Paged v-slot="{ items }" :items="pushed" :size="12" label="metrics" :reset="source">
      <div class="grid gap-4" :class="columns === 2 ? 'lg:grid-cols-2' : ''">
        <TimeChart v-for="p in items" :key="'pushed-' + p.name" :title="p.name" :unit="pushedUnit(p.name)" :times="p.times" :series="p.series" :events="events" :bands="windows"
          :annotations="annotations" :window="win" sync-key="host" :loading="loading" @zoom="onZoom" @zoomout="zoomOut" />
      </div>
      </Paged>
    </Section>

    <div v-if="data" class="mt-8 grid items-start gap-4 lg:grid-cols-2">
      <Section id="host:windows" title="Deployments in this window" data-testid="windows">
        <template #lead><span class="h-2 w-3 rounded-full bg-[var(--color-band-edge)]" aria-hidden="true" /></template>
        <template #head><span class="text-xs muted">{{ windows.length || 'none' }}, shaded on the charts</span></template>
        <EmptyState v-if="!windows.length" icon="deploy" title="No deployments in this window" />
        <Paged v-else v-slot="{ items }" :items="newestWindows" label="deployments">
        <ul class="divide-y divide-[var(--color-border)] text-sm">
          <li v-for="w in items" :key="w.id" class="flex flex-wrap items-center gap-x-3 gap-y-1 px-4 py-2">
            <span class="font-medium">{{ w.target }}</span><span v-if="w.version" class="muted">{{ w.version }}</span>
            <StatusDot :status="w.state" />
            <button class="link ml-auto text-xs" @click="set(absolute(w.started_ms - 15 * 60000, (w.ended_ms ?? Date.now()) + 15 * 60000))">{{ formatWhen(w.started_ms) }}, zoom to it</button>
          </li>
        </ul>
        </Paged>
      </Section>
      <Section id="host:events" title="Events in this window" data-testid="events">
        <template #lead><span class="h-2 w-2 rotate-45 rounded-[1px] bg-[var(--color-event)]" aria-hidden="true" /></template>
        <template #head><span class="text-xs muted">{{ events.length || 'none' }}, dashed on the charts</span></template>
        <EmptyState v-if="!events.length" icon="info" title="No events in this window" text="Apps post events such as a release to /api/v1/events." />
        <Paged v-else v-slot="{ items }" :items="newestEvents" label="events">
        <ul class="divide-y divide-[var(--color-border)] text-sm">
          <li v-for="e in items" :key="e.id" class="flex gap-3 px-4 py-2">
            <span class="num shrink-0 muted">{{ formatWhen(e.at_ms) }}</span>
            <span>{{ e.title }}<template v-if="e.text"><span class="muted">: {{ e.text }}</span></template></span>
          </li>
        </ul>
        </Paged>
      </Section>
    </div>
  </section>
</template>

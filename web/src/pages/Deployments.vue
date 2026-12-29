<script setup>
import { ref, computed, inject } from 'vue'
import { api } from '../api.js'
import PageHeader from '../components/PageHeader.vue'
import Section from '../components/Section.vue'
import Paged from '../components/Paged.vue'
import Stat from '../components/Stat.vue'
import StatusDot from '../components/StatusDot.vue'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import DeployTimeline from '../components/DeployTimeline.vue'
import { usePoll } from '../lib/ui.js'
import { formatDuration, formatWhen } from '../lib/format.js'

const me = inject('me')
const isAdmin = computed(() => me.value?.role === 'admin')
const list = ref([])
const learned = ref({})
const notice = ref('')
const error = ref('')
const now = ref(Date.now())
const loaded = ref(false)

async function load() {
  try {
    const r = await api('/api/v1/deployments?limit=200')
    list.value = r.deployments ?? []
    now.value = Date.now()
    const targets = [...new Set(list.value.map((d) => d.target))]
    const out = {}
    await Promise.all(targets.map(async (t) => {
      out[t] = (await api(`/api/v1/deployments?target=${encodeURIComponent(t)}&limit=1`)).learned
    }))
    learned.value = out
    error.value = ''
  } catch (e) {
    error.value = e.message
  } finally {
    loaded.value = true
  }
}
const { refresh } = usePoll(load, 10000)
// The countdowns on running deployments tick between loads.
usePoll(() => (now.value = Date.now()), 1000)

const running = computed(() => list.value.filter((d) => d.state === 'running'))
const byTarget = computed(() => {
  const out = new Map()
  for (const d of list.value) {
    if (d.state === 'running') continue
    if (!out.has(d.target)) out.set(d.target, [])
    out.get(d.target).push(d)
  }
  return [...out.entries()].sort((a, b) => a[0].localeCompare(b[0]))
})

const week = computed(() => list.value.filter((d) => d.state !== 'running' && (d.ended_ms ?? d.started_ms) >= now.value - 7 * 8.64e7))
const failedWeek = computed(() => week.value.filter((d) => d.state === 'failed' || d.state === 'expired').length)
const medianTook = computed(() => {
  const v = week.value.map((d) => d.duration_seconds).filter((x) => x != null).sort((a, b) => a - b)
  return v.length ? formatDuration(v[Math.floor(v.length / 2)]) : 'n/a'
})

// minutes keeps the wording the learned line and the deadline have always used.
const minutes = (s) => (s == null ? 'n/a' : s < 120 ? `${s} s` : `${Math.round(s / 60)} min`)
function left(d) {
  const s = Math.round((d.deadline_ms - now.value) / 1000)
  return s >= 0 ? `${minutes(s)} left` : `${minutes(-s)} past`
}
const clock = (ms) => new Date(ms).toLocaleTimeString([], { hour: '2-digit', minute: '2-digit' })

// progress lays a running deployment on one bar: elapsed fill, a tick at the estimate, the end at the
// deadline (or at now, once past it).
function progress(d) {
  const elapsed = now.value - d.started_ms
  const est = d.estimate_seconds * 1000
  const deadline = d.deadline_ms - d.started_ms
  const scale = Math.max(deadline, elapsed, 1)
  const tone = elapsed > deadline ? 'critical' : elapsed > est ? 'warning' : 'accent-fill'
  const state = elapsed > deadline ? 'past its deadline' : elapsed > est ? 'past its estimate' : 'within its estimate'
  return { fill: (elapsed / scale) * 100, est: (est / scale) * 100, deadline: (deadline / scale) * 100, tone, state, elapsed }
}
function scope(d) {
  const s = d.scope ?? {}
  const parts = []
  if (s.sources?.length) parts.push(s.sources.join(', '))
  if (s.groups?.length) parts.push(`groups ${s.groups.join(', ')}`)
  if (s.probes?.length) parts.push(`probes ${s.probes.join(', ')}`)
  return parts.join('; ')
}
// A hook call's dot and words on a running deployment: waiting, answered, or not answered (and whether the
// deploy tool was told).
const hookStatus = (c) => ({ pending: 'running', answered: 'up' })[c.state] ?? (c.on_timeout === 'hold' ? 'down' : 'late')
function hookLabel(c) {
  const host = (() => { try { return new URL(c.url).host } catch { return c.url } })()
  if (c.state === 'pending') return `${host}: waiting`
  if (c.state === 'answered') return `${host}: answered`
  return `${host}: ${c.state}${c.on_timeout === 'hold' ? ', deploy tool told' : ', went ahead'}`
}
// toLive is how long a deployment took to come up, from its start to the deploy tool saying it was live.
const toLive = (d) => (d.live_ms == null ? null : Math.max(0, Math.round((d.live_ms - d.started_ms) / 1000)))
// A deployment's alarms: how many fired, how many of them were firing as it ended, and each one's times.
function alarmCount(d) {
  const left = d.alarms.filter((a) => a.cleared_ms == null).length
  return `${d.alarms.length} fired${left ? `, ${left} not cleared` : ''}`
}
const alarmTimes = (a) =>
  `fired ${a.times > 1 ? `${a.times} times from ` : ''}${clock(a.fired_ms)}, ${a.cleared_ms == null ? 'still firing at the end' : `cleared ${clock(a.cleared_ms)}`}`
const outcome = (d) => (d.outcome && d.state !== 'done' && d.outcome !== d.state ? `${d.state}, ${d.outcome}` : d.state)

async function extend(d, mins) {
  notice.value = ''
  try {
    await api(`/api/v1/deployments/${d.id}/extend`, { method: 'POST', body: { seconds: mins * 60, reason: 'extended from the dashboard' } })
    notice.value = `Extended ${d.target} by ${mins} minutes.`
    await refresh()
  } catch (e) {
    notice.value = e.message
  }
}
</script>

<template>
  <section>
    <PageHeader title="Deployments" sub="Windows deploy tools open while they work. Alarm email for what they touch is held until each one settles; clients waiting on a window can carry on once it is live." />

    <p v-if="notice" class="notice mb-4" role="status" data-testid="notice"><Icon name="info" />{{ notice }}</p>
    <p v-if="error" class="notice notice-error mb-4" role="alert"><Icon name="warn" />{{ error }}</p>

    <div class="mb-5 grid grid-cols-2 gap-3 lg:grid-cols-4">
      <Stat label="Running" :value="running.length" :tone="running.length ? 'warning' : undefined" :sub="running.length ? 'holding alarm email' : 'none right now'" />
      <Stat label="Last 7 days" :value="week.length" sub="finished deployments" />
      <Stat label="Failed or expired" :value="failedWeek" :tone="failedWeek ? 'critical' : undefined" sub="in the last 7 days" />
      <Stat label="Median took" :value="medianTook" sub="in the last 7 days" />
    </div>

    <div class="space-y-5">
      <Section id="deployments:running" title="Running">
        <template #head><span v-if="running.length" class="badge">{{ running.length }}</span></template>
        <EmptyState v-if="loaded && !running.length" icon="deploy" title="No deployment is running" text="Deploy tools open a window with a deploy token; it shows here while it runs." />
        <Paged v-else v-slot="{ items }" :items="running" :size="20" label="running deployments">
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="d in items" :key="d.id" class="space-y-2.5 px-4 py-3.5" :data-deployment="d.target">
            <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
              <StatusDot status="running" pill />
              <span class="font-semibold">{{ d.target }}</span>
              <span v-if="d.version" class="badge font-mono">{{ d.version }}</span>
              <span v-if="d.live_ms" class="badge" data-testid="live" :title="`live at ${clock(d.live_ms)}: clients waiting until live have carried on`">live, settling</span>
              <span v-if="scope(d)" class="text-xs muted">{{ scope(d) }}</span>
              <div v-if="isAdmin" class="flex gap-2 sm:ml-auto">
                <button class="btn btn-sm" @click="extend(d, 10)">Extend 10 min</button>
                <button class="btn btn-sm" @click="extend(d, 30)">Extend 30 min</button>
              </div>
            </div>
            <div>
              <div class="relative h-2 rounded-full bg-[var(--color-surface-3)]" role="progressbar" :aria-valuenow="Math.round(progress(d).fill)" aria-valuemin="0" aria-valuemax="100"
                :aria-label="`${d.target}: ${formatDuration(progress(d).elapsed / 1000)} elapsed, ${progress(d).state}`">
                <span class="absolute inset-y-0 left-0 rounded-full" :style="{ width: Math.min(100, progress(d).fill) + '%', background: `var(--color-${progress(d).tone})` }" />
                <span class="absolute -inset-y-1 w-0.5 rounded bg-[var(--color-text-2)]" :style="{ left: `calc(${Math.min(100, progress(d).est)}% - 1px)` }" title="estimate" />
                <span v-if="progress(d).deadline < 99.5" class="absolute -inset-y-1 w-0.5 rounded bg-[var(--color-critical)]" :style="{ left: `calc(${progress(d).deadline}% - 1px)` }" title="deadline" />
              </div>
              <div class="mt-1.5 flex flex-wrap justify-between gap-x-4 gap-y-1 text-xs">
                <span class="muted">started {{ clock(d.started_ms) }}, {{ formatDuration(progress(d).elapsed / 1000) }} ago, {{ progress(d).state }}</span>
                <span class="num" :class="progress(d).tone === 'critical' ? 'font-medium text-[var(--color-critical-text)]' : ''" data-testid="deadline">deadline {{ clock(d.deadline_ms) }}, {{ left(d) }}</span>
              </div>
            </div>
            <div class="text-xs muted">estimate {{ minutes(d.estimate_seconds) }}, by {{ d.caller || d.created_by }}<template v-if="d.description">: {{ d.description }}</template></div>
            <ul v-if="d.hooks?.length" class="flex flex-wrap gap-2 text-xs" data-testid="hooks" :aria-label="`${d.target}'s deploy hooks`">
              <li v-for="c in d.hooks" :key="c.hook_id" class="badge" :title="`${c.url}: ${c.detail || 'waiting'}`">
                <StatusDot :status="hookStatus(c)" :label="hookLabel(c)" />
              </li>
            </ul>
          </li>
        </ul>
        </Paged>
      </Section>

      <Section id="deployments:timeline" title="Last 7 days">
        <template #head><span class="text-xs muted">hover a bar for its times</span></template>
        <DeployTimeline :deployments="list" :now="now" />
      </Section>

      <Section id="deployments:history" title="History by target" plain>
        <div v-if="loaded && !byTarget.length" class="card"><EmptyState icon="log" title="No deployment has ended yet" /></div>
        <div class="space-y-4">
          <Section v-for="[target, ds] in byTarget" :id="`deployments:target:${target}`" :key="target" :title="target" :level="3" :data-target="target">
            <template #head>
              <p v-if="learned[target]" class="text-xs muted" data-testid="learned">
                Expects {{ minutes(learned[target].estimate_seconds) }}, settles over {{ minutes(learned[target].settle_window_seconds) }}<template v-if="learned[target].history < 5">: defaults until 5 have finished ({{ learned[target].history }} so far)</template><template v-else>, learned from {{ learned[target].history }}</template>.
              </p>
            </template>
            <Paged v-slot="{ items }" :items="ds" :label="`${target} deployments`">
            <div class="overflow-x-auto">
              <table class="tbl">
                <thead><tr><th>Started</th><th>Version</th><th>Outcome</th><th class="r">Took</th><th class="r">Estimate</th><th class="r">To live</th><th class="r">To normal</th><th>Alarms</th><th>By</th></tr></thead>
                <tbody>
                  <tr v-for="d in items" :key="d.id">
                    <td class="whitespace-nowrap" :title="new Date(d.started_ms).toLocaleString()">{{ formatWhen(d.started_ms, now) }}</td>
                    <td class="font-mono text-xs">{{ d.version || '' }}</td>
                    <td class="whitespace-nowrap"><StatusDot :status="d.state" :label="outcome(d)" /></td>
                    <td class="r whitespace-nowrap" :class="d.duration_seconds > d.estimate_seconds ? 'text-[var(--color-warning-text)]' : ''"
                      :title="d.duration_seconds > d.estimate_seconds ? 'longer than its estimate' : undefined">{{ minutes(d.duration_seconds) }}</td>
                    <td class="r whitespace-nowrap muted">{{ minutes(d.estimate_seconds) }}</td>
                    <td class="r whitespace-nowrap">{{ minutes(toLive(d)) }}</td>
                    <td class="r whitespace-nowrap">{{ minutes(d.time_to_normal_seconds) }}</td>
                    <td class="whitespace-nowrap" data-testid="alarms">
                      <span v-if="!d.alarms.length" class="muted">none</span>
                      <details v-else>
                        <summary class="cursor-pointer">{{ alarmCount(d) }}</summary>
                        <ul class="mt-1 w-72 space-y-1 whitespace-normal text-xs [overflow-wrap:anywhere]">
                          <li v-for="a in d.alarms" :key="a.rule + a.key" :title="a.key"><span class="font-medium">{{ a.rule }}</span> on {{ a.source }} <span class="muted">{{ alarmTimes(a) }}</span></li>
                        </ul>
                      </details>
                    </td>
                    <td class="muted">{{ d.caller || d.created_by }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
            </Paged>
          </Section>
        </div>
      </Section>
    </div>
  </section>
</template>

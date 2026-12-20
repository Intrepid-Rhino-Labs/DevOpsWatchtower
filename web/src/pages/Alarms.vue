<script setup>
import { ref, inject, computed, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from '../api.js'
import PageHeader from '../components/PageHeader.vue'
import Section from '../components/Section.vue'
import Paged from '../components/Paged.vue'
import Stat from '../components/Stat.vue'
import StatusDot from '../components/StatusDot.vue'
import EmptyState from '../components/EmptyState.vue'
import Icon from '../components/Icon.vue'
import AlarmTimeline from '../components/AlarmTimeline.vue'
import SourceBeside from '../components/SourceBeside.vue'
import { nameOf, loadNames } from '../lib/names.js'
import AlarmSilenceDialog from '../components/AlarmSilenceDialog.vue'
import { usePoll } from '../lib/ui.js'
import { useShortcuts } from '../lib/keys.js'
import { formatDuration, formatWhen } from '../lib/format.js'

const me = inject('me')
// The home organization's rules come from the collector's rules file; every other organization's from Settings.
const fromFile = computed(() => !me.value?.multi_org || me.value?.org?.home)
const route = useRoute()
const router = useRouter()
const isAdmin = computed(() => me.value?.role === 'admin')
const data = ref(null)
const error = ref('')
const notice = ref('')
const now = ref(Date.now())

async function load() {
  loadNames()
  try {
    data.value = await api('/api/v1/alarms')
    now.value = Date.now()
    error.value = ''
  } catch (e) {
    error.value = e.message
  }
}
const { refresh } = usePoll(load, 5000)

const tabs = [
  { key: 'overview', label: 'Overview' },
  { key: 'rules', label: 'Rules' },
  { key: 'mail', label: 'Who gets mail' },
  { key: 'history', label: 'History' },
]
const tab = computed(() => (tabs.some((t) => t.key === route.query.tab) ? route.query.tab : 'overview'))
const setTab = (key) => router.replace({ query: { ...route.query, tab: key === 'overview' ? undefined : key } })

const alarms = computed(() => data.value?.alarms ?? [])
const silences = computed(() => data.value?.silences ?? [])
const rules = computed(() => data.value?.rules ?? [])
const history = computed(() => data.value?.history ?? [])
// A silenced alarm still breaches, but sends no email: it is listed apart, after what is firing.
const firing = computed(() => alarms.value.filter((a) => a.state === 'firing' && !a.silenced))
const pending = computed(() => alarms.value.filter((a) => a.state === 'pending' && !a.silenced))
const quiet = computed(() => alarms.value.filter((a) => (a.state === 'firing' || a.state === 'pending') && a.silenced))
const active = computed(() => [...firing.value, ...pending.value, ...quiet.value])

const matches = (pattern, v) => pattern === '*' || pattern === v
const silenceFor = (a) => silences.value.find((s) => matches(s.rule, a.rule) && matches(s.source, a.source))

const ageSeconds = (sinceSec) => (now.value - sinceSec * 1000) / 1000
const value = (v) => (v == null ? '' : String(Number(v.toPrecision(4))))
const hostLink = (a) => ({ path: `/hosts/${encodeURIComponent(a.source)}`, query: { from: String(a.since * 1000 - 30 * 60000), to: 'now' } })

const mailKinds = [
  { key: 'alarms', label: 'Alarms', icon: 'bell' },
  { key: 'deploy_start', label: 'Deployment started', icon: 'deploy' },
  { key: 'deploy_end', label: 'Deployment finished', icon: 'check' },
]

// What a rule watches, in a line.
const dur = (ns) => (ns ? formatDuration(ns / 1e9) : '')
function condition(r) {
  const over = r.window ? ` over ${dur(r.window)}` : ''
  const of = r.divide_by ? `${r.metric} / ${r.divide_by}` : r.metric
  const agg = r.aggregate ? `${r.aggregate}(${of}${over})` : `${of}${over}`
  const hold = r.for ? `, for ${dur(r.for)}` : ''
  switch (r.kind) {
    case 'threshold':
      return `${agg} ${r.op} ${r.value}${hold}`
    case 'increase':
      return `increase(${of}${over}) ${r.op} ${r.value}${hold}`
    case 'absence':
      return `no push for ${dur(r.after) || 'a while'}`
    case 'age':
      return `${r.metric} older than ${dur(r.older_than)}`
    case 'probe':
      return `probe ${r.probe} fails${r.failures ? ` ${r.failures} times` : ''}`
    default:
      return [r.metric, r.op, r.value].filter((x) => x != null && x !== '').join(' ')
  }
}
function scope(r) {
  const parts = []
  if (r.groups?.length) parts.push(`groups ${r.groups.join(', ')}`)
  if (r.exclude_groups?.length) parts.push(`every group but ${r.exclude_groups.join(', ')}`)
  if (r.match) parts.push(Object.entries(r.match).map(([k, v]) => `${k}=${v}`).join(', '))
  return parts.join('; ') || 'every source'
}
const stateCount = (name, state) => alarms.value.filter((a) => a.rule === name && a.state === state).length

// The silence dialog, opened from a row, the header, or /alarms?silence=1 (the command palette).
const dialogOpen = ref(false)
const dialogInitial = ref({})
function openSilence(a) {
  dialogInitial.value = a ? { rule: a.rule, source: a.source } : {}
  dialogOpen.value = true
}
watch(
  () => route.query.silence,
  (v) => {
    if (v && isAdmin.value) openSilence(null)
  },
  { immediate: true },
)
watch(dialogOpen, (open) => {
  if (!open && route.query.silence) router.replace({ query: { ...route.query, silence: undefined } })
})
async function saveSilence(form) {
  notice.value = ''
  try {
    await api('/api/v1/admin/silences', { method: 'POST', body: form })
    notice.value = `Silenced ${form.rule} on ${form.source}.`
    dialogOpen.value = false
    await refresh()
  } catch (e) {
    notice.value = e.message
    throw e
  }
}
async function endSilence(s) {
  notice.value = ''
  try {
    await api(`/api/v1/admin/silences/${s.id}/end`, { method: 'POST' })
    notice.value = `Ended the silence on ${s.rule} for ${s.source}.`
    await refresh()
  } catch (e) {
    notice.value = e.message
  }
}

useShortcuts([
  ...(isAdmin.value ? [{ keys: 's', label: 'Silence an alarm', group: 'Alarms', run: () => openSilence(null) }] : []),
])
</script>

<template>
  <section>
    <PageHeader title="Alarms" :sub="fromFile ? 'Rules come from the rules file the collector was started with. Silences and email choices are made here.' : 'Rules are set in Settings, under Rules. Silences and email choices are made here.'">
      <template #actions>
        <button v-if="isAdmin" class="btn" @click="openSilence(null)"><Icon name="mute" />New silence</button>
      </template>
    </PageHeader>

    <p v-if="notice" class="notice mb-4" role="status" data-testid="notice"><Icon name="info" />{{ notice }}</p>
    <p v-if="error" class="notice notice-error mb-4" role="alert"><Icon name="warn" />{{ error }}</p>

    <div class="mb-5 grid grid-cols-2 gap-3 lg:grid-cols-4">
      <Stat label="Firing" :value="firing.length" :tone="firing.length ? 'critical' : 'good'" :sub="firing.length ? 'alarm email is going out' : 'all quiet'" />
      <Stat label="Pending" :value="pending.length" :tone="pending.length ? 'warning' : undefined" sub="breaching, not yet long enough" />
      <Stat label="Silenced" :value="quiet.length" :sub="quiet.length ? 'breaching, no email' : silences.length ? `${silences.length} ${silences.length === 1 ? 'silence' : 'silences'}, nothing breaching` : 'no silences'" />
      <Stat label="Rules" :value="rules.length" :sub="fromFile ? 'from the rules file' : 'from Settings'" />
    </div>

    <div class="mb-4 overflow-x-auto">
      <div class="seg" role="tablist" aria-label="Alarm views">
        <button v-for="t in tabs" :key="t.key" role="tab" :aria-selected="tab === t.key" @click="setTab(t.key)">
          {{ t.label }}<span v-if="t.key === 'rules'" class="muted">{{ rules.length }}</span>
        </button>
      </div>
    </div>

    <!-- Overview: what is wrong now, the last day, and what is silenced. -->
    <div v-if="tab === 'overview'" class="space-y-5">
      <Section id="alarms:active" title="Active">
        <template #head>
          <span class="text-xs muted">{{ active.length ? `${firing.length} firing, ${pending.length} pending${quiet.length ? `, ${quiet.length} silenced` : ''}` : '' }}</span>
        </template>
        <EmptyState v-if="data && !active.length" icon="ok" title="Nothing is firing" text="Every rule is within its limits." />
        <Paged v-else v-slot="{ items }" :items="active" :size="20" label="active alarms">
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="a in items" :key="a.rule + a.key" class="flex flex-wrap items-center gap-x-4 gap-y-2 px-4 py-3"
            :class="a.state === 'firing' && !a.silenced ? 'bg-[var(--color-critical-wash)]' : ''" :data-alarm="a.rule + '/' + a.source">
            <StatusDot :status="a.silenced ? 'silenced' : a.state" pill />
            <div class="min-w-0 flex-1">
              <div class="flex flex-wrap items-baseline gap-x-2">
                <span class="font-semibold">{{ a.rule }}</span>
                <span class="muted">on</span>
                <RouterLink :to="hostLink(a)" class="link font-medium">{{ nameOf(a.source) }}</RouterLink>
                <SourceBeside :source="a.source" always class="text-xs" />
              </div>
              <div class="mt-0.5 flex flex-wrap gap-x-3 text-xs muted">
                <span :title="new Date(a.since * 1000).toLocaleString()">for {{ formatDuration(ageSeconds(a.since)) }}, since {{ formatWhen(a.since * 1000, now) }}</span>
                <span v-if="a.value != null" class="num">value {{ value(a.value) }}</span>
              </div>
            </div>
            <span v-if="silenceFor(a)" class="badge" :title="silenceFor(a).reason"><Icon name="mute" :size="12" />silenced, {{ formatDuration(silenceFor(a).until - now / 1000) }} left</span>
            <button v-if="isAdmin" class="btn btn-sm" @click="openSilence(a)"><Icon name="mute" :size="14" />Silence</button>
            <RouterLink v-if="isAdmin && a.state === 'firing' && !a.silenced" class="btn btn-sm btn-ghost" :to="{ path: '/settings/status', query: { incident: `${a.rule} on ${a.source}`, source: a.source } }"
              :aria-label="`Open a status page incident for ${a.rule} on ${a.source}`"><Icon name="external" :size="14" />Open an incident</RouterLink>
          </li>
        </ul>
        </Paged>
      </Section>

      <Section id="alarms:timeline" title="Last 24 hours">
        <template #head>
          <span class="text-xs muted">from the most recent {{ history.length }} state changes</span>
        </template>
        <AlarmTimeline :history="history" :alarms="alarms" :now="now" />
      </Section>

      <Section id="alarms:silences" title="Silences">
        <template #head>
          <span class="text-xs muted">{{ silences.length || '' }}</span>
          <button v-if="isAdmin" class="btn btn-sm btn-ghost ml-auto" @click="openSilence(null)"><Icon name="plus" :size="14" />New silence</button>
        </template>
        <p v-if="!silences.length" class="px-4 py-5 text-sm muted">None. Alarm email goes out as the rules say.</p>
        <Paged v-else v-slot="{ items }" :items="silences" label="silences">
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="s in items" :key="s.id" class="flex flex-wrap items-center gap-x-4 gap-y-1 px-4 py-2.5" :data-silence="s.rule + '/' + s.source">
            <Icon name="mute" class="muted" />
            <div class="min-w-0 flex-1">
              <div><span class="font-medium">{{ s.rule === '*' ? 'every rule' : s.rule }}</span> <span class="muted">on</span> {{ s.source === '*' ? 'every source' : nameOf(s.source) }} <SourceBeside :source="s.source" always class="text-xs" /></div>
              <div class="text-xs muted">{{ s.reason }}, by {{ s.created_by }}</div>
            </div>
            <span class="num text-xs" :title="`until ${new Date(s.until * 1000).toLocaleString()}`">ends in {{ formatDuration(s.until - now / 1000) }}</span>
            <button v-if="isAdmin" class="btn btn-sm" @click="endSilence(s)">End</button>
          </li>
        </ul>
        </Paged>
      </Section>
    </div>

    <!-- Rules: what each watches and how many are breaching now. -->
    <Section v-else-if="tab === 'rules'" id="alarms:rules" title="Rules">
      <template #head>
        <span v-if="fromFile" class="text-xs muted">Read only. Change them in the rules file.</span>
        <RouterLink v-else-if="me?.role === 'admin'" to="/settings/rules" class="link text-xs">Change them in Settings</RouterLink>
      </template>
      <Paged v-slot="{ items }" :items="rules" :size="20" label="rules">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead><tr><th>Name</th><th>Kind</th><th>Condition</th><th>Applies to</th><th>Now</th></tr></thead>
          <tbody>
            <tr v-for="r in items" :key="r.name" :data-rule="r.name">
              <td class="font-medium">{{ r.name }}</td>
              <td><span class="badge">{{ r.kind }}</span></td>
              <td class="font-mono text-xs">{{ condition(r) }}</td>
              <td class="muted">{{ scope(r) }}</td>
              <td class="whitespace-nowrap">
                <StatusDot v-if="stateCount(r.name, 'firing')" status="firing" :label="`${stateCount(r.name, 'firing')} firing`" />
                <StatusDot v-else-if="stateCount(r.name, 'pending')" status="pending" :label="`${stateCount(r.name, 'pending')} pending`" />
                <StatusDot v-else status="ok" label="ok" />
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <!-- Who gets mail, and why. -->
    <div v-else-if="tab === 'mail'" data-testid="recipients">
      <p class="mb-3 text-sm muted">{{ fromFile ? "From the rules file's notify list and each person's own choices in Settings, where a person's choice wins." : "Each person's own choices, in Settings under Profile." }}</p>
      <div class="grid items-start gap-4 lg:grid-cols-3">
        <Section v-for="k in mailKinds" :id="`alarms:mail:${k.key}`" :key="k.key" :title="k.label" :level="3" :data-kind="k.key">
          <template #lead><Icon :name="k.icon" class="muted" /></template>
          <template #head><span class="ml-auto text-xs muted">{{ data?.recipients?.[k.key]?.length ?? 0 }}</span></template>
          <p v-if="!data?.recipients?.[k.key]?.length" class="px-4 py-4 text-sm muted">Nobody.</p>
          <Paged v-else v-slot="{ items }" :items="data.recipients[k.key]" :size="20" :label="`${k.label} recipients`">
          <ul class="divide-y divide-[var(--color-border)] text-sm">
            <li v-for="r in items" :key="r.email" class="flex flex-wrap items-center gap-x-2 gap-y-1 px-4 py-2">
              <span class="min-w-0 flex-1 break-all">{{ r.email }}</span>
              <span class="badge">{{ r.from }}</span>
            </li>
          </ul>
          </Paged>
        </Section>
      </div>
    </div>

    <!-- History: the latest state changes. -->
    <Section v-else id="alarms:history" title="History">
      <template #head><span class="text-xs muted">the most recent {{ history.length }} state changes</span></template>
      <p v-if="!history.length" class="px-4 py-5 text-sm muted">No alarm has changed state yet.</p>
      <Paged v-else v-slot="{ items }" :items="history" :size="20" label="state changes">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead><tr><th>When</th><th>Rule</th><th>Source</th><th>State</th><th class="r">Value</th></tr></thead>
          <tbody>
            <tr v-for="(h, i) in items" :key="i">
              <td class="whitespace-nowrap muted" :title="new Date(h.at * 1000).toLocaleString()">{{ formatWhen(h.at * 1000, now) }}</td>
              <td class="font-medium">{{ h.rule }}</td>
              <td><RouterLink :to="hostLink({ source: h.source, since: h.at })" class="link">{{ nameOf(h.source) }}</RouterLink> <SourceBeside :source="h.source" always class="text-xs" /></td>
              <td><StatusDot :status="h.state" /></td>
              <td class="r num">{{ value(h.value) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <AlarmSilenceDialog v-if="isAdmin" v-model:open="dialogOpen" :initial="dialogInitial" :alarms="alarms" :rules="rules" :save="saveSilence" />
  </section>
</template>

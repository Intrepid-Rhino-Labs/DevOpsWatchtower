<script setup>
import { ref, computed, onMounted, onBeforeUnmount } from 'vue'
import { useRoute } from 'vue-router'
import { api } from '../api.js'
import Icon from '../components/Icon.vue'
import StatusDot from '../components/StatusDot.vue'
import StatusHistory from '../components/StatusHistory.vue'
import { headline, stateColor, impactWords, fmtTime } from '../lib/statuspage.js'
import { theme, cycleTheme } from '../lib/ui.js'

// The public status page: anyone can read it and subscribe, with no account. It refreshes every minute.
// slug and base come from the router on a status subdomain, where the page is the root; on the
// collector's own name the page is /status/<slug>.
// own: this address's page, at /status; otherwise /status/<slug> on the collector.
const props = defineProps({ own: Boolean })
const route = useRoute()
const slug = computed(() => route.params.slug)
const base = computed(() => (props.own ? '/status' : `/status/${slug.value}`))
const apiBase = computed(() => (props.own ? '/api/v1/page' : `/api/v1/status/${slug.value}`))
const page = ref(null)
const missing = ref(false)
const sub = ref({ email: '', incidents: true, maintenance: true, deployments: false })
const subMessage = ref('')
const subError = ref('')
const subscribing = ref(false)

async function load() {
  try {
    page.value = await api(apiBase.value)
    document.title = `${page.value.title} status`
  } catch {
    missing.value = !page.value
  }
}
let timer
onMounted(() => {
  load()
  timer = setInterval(load, 60000)
})
onBeforeUnmount(() => clearInterval(timer))

const nameOf = (id) => page.value?.components.find((c) => c.id === id)?.name
const names = (ids) => ids.map(nameOf).filter(Boolean).join(', ')
const firstDay = computed(() => page.value?.days[0])
const legend = [
  { key: 'operational', label: 'Up (99.9% or more)' },
  { key: 'degraded', label: 'Degraded' },
  { key: 'partial_outage', label: 'Partial outage' },
  { key: 'major_outage', label: 'Major outage' },
  { key: 'maintenance', label: 'Maintenance' },
  { key: 'unknown', label: 'No data' },
]

async function subscribe() {
  subError.value = ''
  try {
    const r = await api(`${apiBase.value}/subscribe`, { method: 'POST', body: sub.value })
    subMessage.value = `${r.status}: ${sub.value.email}.`
    subscribing.value = false
  } catch (e) {
    subError.value = e.message
  }
}
const themeIcon = computed(() => ({ system: 'system', light: 'sun', dark: 'moon' })[theme.value])
</script>

<template>
  <div class="mx-auto max-w-3xl px-0 py-8 sm:px-4">
    <p v-if="missing" class="card px-4 py-10 text-center muted">There is no status page here.</p>
    <template v-else-if="page">
      <header class="mb-6 flex flex-wrap items-center gap-3">
        <h1 class="min-w-0 flex-1 text-2xl font-semibold" data-testid="status-title">{{ page.title }}</h1>
        <button class="btn btn-ghost btn-icon" :aria-label="`Theme: ${theme}`" @click="cycleTheme"><Icon :name="themeIcon" /></button>
        <button class="btn btn-primary" data-testid="subscribe-open" @click="subscribing = !subscribing"><Icon name="mail" />Subscribe</button>
      </header>
      <p v-if="page.description" class="-mt-3 mb-6 text-sm muted">{{ page.description }}</p>

      <section v-if="subscribing" class="card mb-6">
        <form class="space-y-3 px-4 py-4" @submit.prevent="subscribe">
          <label class="field">Email
            <input v-model="sub.email" type="email" required autocomplete="email" class="input" aria-label="Email to subscribe" />
          </label>
          <fieldset class="flex flex-wrap gap-x-5 gap-y-2 text-sm">
            <legend class="mb-1 text-xs muted">Email me about</legend>
            <label class="flex items-center gap-2"><input v-model="sub.incidents" type="checkbox" />Incidents</label>
            <label class="flex items-center gap-2"><input v-model="sub.maintenance" type="checkbox" />Planned maintenance</label>
            <label class="flex items-center gap-2"><input v-model="sub.deployments" type="checkbox" />Deployments</label>
          </fieldset>
          <p v-if="subError" class="notice notice-error" role="alert"><Icon name="warn" />{{ subError }}</p>
          <div class="flex flex-wrap items-center gap-3">
            <button type="submit" class="btn btn-primary">Subscribe</button>
            <span class="text-xs muted">We send a link to confirm first. Every email has a link to stop.</span>
          </div>
        </form>
      </section>
      <p v-if="subMessage" class="notice mb-6" role="status" data-testid="subscribe-message"><Icon name="check" />{{ subMessage }}</p>

      <section class="mb-6 flex items-center gap-3 rounded-lg px-4 py-4 text-white" :style="{ background: stateColor[page.state] }" data-testid="overall" :data-state="page.state">
        <Icon :name="page.state === 'operational' ? 'check' : page.state === 'maintenance' ? 'clock' : 'warn'" :size="22" />
        <span class="text-lg font-semibold" :class="page.state === 'degraded' ? 'text-[#0b0b0b]' : ''">{{ headline[page.state] }}</span>
      </section>

      <section v-for="in_ in page.active" :key="in_.id" class="card mb-4" data-testid="active-incident">
        <div class="card-head flex-wrap">
          <h2 class="card-title">{{ in_.title }}</h2>
          <StatusDot :status="in_.status" pill />
          <span v-if="in_.kind === 'incident'" class="badge">{{ impactWords[in_.impact] }}</span>
        </div>
        <ol class="space-y-3 px-4 py-3">
          <li v-for="u in in_.updates" :key="u.at_ms" class="text-sm">
            <p><span class="font-semibold capitalize">{{ u.status.replace('_', ' ') }}</span> <span class="muted">· {{ fmtTime(u.at_ms) }}</span></p>
            <p class="whitespace-pre-line">{{ u.body }}</p>
          </li>
        </ol>
        <p v-if="in_.components.length" class="border-t border-[var(--color-border)] px-4 py-2 text-xs muted">Affects {{ names(in_.components) }}</p>
      </section>

      <section v-if="page.upcoming.length" class="card mb-6">
        <div class="card-head"><Icon name="calendar" class="muted" /><h2 class="card-title">Planned maintenance</h2></div>
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="m in page.upcoming" :key="m.id" class="px-4 py-3 text-sm" data-testid="upcoming">
            <p class="font-medium">{{ m.title }}</p>
            <p class="muted">{{ fmtTime(m.starts_ms) }} to {{ fmtTime(m.ends_ms) }}<template v-if="m.components.length"> · {{ names(m.components) }}</template></p>
            <p v-if="m.updates[0]" class="mt-1 whitespace-pre-line">{{ m.updates[0].body }}</p>
          </li>
        </ul>
      </section>

      <p v-if="page.deployments.length" class="notice mb-6" data-testid="deploying"><Icon name="deploy" />
        Deploying now: {{ page.deployments.map((d) => `${d.target} (${names(d.components)})`).join('; ') }}
      </p>

      <section class="card mb-6">
        <div class="card-head">
          <h2 class="card-title">Components</h2>
          <span class="ml-auto text-xs muted">Last 90 days</span>
        </div>
        <p v-if="!page.components.length" class="px-4 py-6 text-sm muted">Nothing listed yet.</p>
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="c in page.components" :key="c.id" class="space-y-2 px-4 py-3" :data-component="c.name">
            <div class="flex flex-wrap items-center gap-x-3 gap-y-1">
              <span class="min-w-0 flex-1 font-medium" :title="c.description">{{ c.name }}</span>
              <span v-if="c.deploying" class="badge">deploying</span>
              <span v-if="c.uptime_pct != null" class="num text-xs muted">{{ c.uptime_pct }}% uptime</span>
              <StatusDot :status="c.state" />
            </div>
            <StatusHistory :days="page.days" :history="c.history" />
          </li>
        </ul>
        <div class="flex justify-between border-t border-[var(--color-border)] px-4 py-2 text-[11px] muted">
          <span class="max-sm:hidden">{{ firstDay }}</span><span class="sm:hidden">45 days ago</span><span>Today</span>
        </div>
        <div class="flex flex-wrap items-center gap-x-4 gap-y-1 border-t border-[var(--color-border)] px-4 py-2 text-[11px] muted" data-testid="legend">
          <span v-for="k in legend" :key="k.key" class="inline-flex items-center gap-1.5"><span class="inline-block h-2.5 w-2.5 rounded-[2px]" :style="{ background: stateColor[k.key] }" />{{ k.label }}</span>
          <span class="basis-full">Each bar is a day: its uptime (checks passed, or hours a service had tasks running or a host reported), or the worst incident or maintenance that day. Hover a bar for its day.</span>
        </div>
      </section>

      <section class="card mb-6">
        <div class="card-head"><h2 class="card-title">Past incidents</h2><span class="ml-auto text-xs muted">Last 14 days</span></div>
        <p v-if="!page.recent.length" class="px-4 py-4 text-sm muted">No incidents in the last 14 days.</p>
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="in_ in page.recent" :key="in_.id" class="px-4 py-3 text-sm" data-testid="recent-incident">
            <p class="font-medium">{{ in_.title }} <span class="text-xs font-normal muted">· {{ in_.kind === 'maintenance' ? 'maintenance' : impactWords[in_.impact] }}</span></p>
            <p v-if="in_.updates[0]" class="muted">{{ in_.updates[0].body }} <span class="text-xs">· {{ fmtTime(in_.updates[0].at_ms) }}</span></p>
          </li>
        </ul>
      </section>

      <footer class="flex flex-wrap items-center justify-between gap-2 text-xs muted">
        <span>Updated {{ fmtTime(page.updated_ms) }}. Refreshes every minute.</span>
        <a :href="`${base}/feed.atom`" class="link">Atom feed</a>
        <span>Powered by DevOpsWatchtower</span>
      </footer>
    </template>
  </div>
</template>

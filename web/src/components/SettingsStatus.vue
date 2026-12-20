<script setup>
import { ref, computed, onMounted, inject } from 'vue'
import { useRoute } from 'vue-router'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import StatusDot from './StatusDot.vue'
import SettingsConfirm from './SettingsConfirm.vue'
import { impactWords, fmtTime } from '../lib/statuspage.js'

// The organization's public status page: its address and words, the components it shows and what each
// follows, incidents and planned maintenance with their updates, and who is subscribed.
const route = useRoute()
const me = inject('me')
const data = ref(null)
const preview = ref(null)
const page = ref({})
const notice = ref('')
const error = ref(false)
const auto = ref({ auto: false, auto_kinds: [], exclude: [] })
const excludeText = ref('')
const pick = ref('')
const manualName = ref('')
const kinds = [
  { key: 'probe', label: 'Uptime checks' },
  { key: 'service', label: 'ECS services' },
  { key: 'source', label: 'Hosts and apps' },
  { key: 'group', label: 'Groups' },
]
const blankIncident = () => ({ kind: 'incident', title: '', impact: 'minor', body: '', components: [], notify: true, starts: '', ends: '' })
const draft = ref(blankIncident())
const updates = ref({})
const deleting = ref(null)
const subscribers = ref(null)

async function run(fn, done) {
  notice.value = ''
  error.value = false
  try {
    await fn()
    if (done) notice.value = done
  } catch (e) {
    notice.value = e.message
    error.value = true
  }
}

async function load() {
  data.value = await api('/api/v1/admin/status')
  page.value = { ...data.value.page }
  if (!page.value.slug) page.value.slug = ''
  auto.value = { auto: data.value.page.auto, auto_kinds: [...(data.value.page.auto_kinds ?? [])], exclude: data.value.page.exclude ?? [] }
  excludeText.value = (data.value.page.exclude ?? []).join('\n')
  preview.value = await api('/api/v1/admin/status/preview').catch(() => null)
}
onMounted(() => run(async () => {
  await load()
  // Opened from an alarm: a draft incident about it, on the components that follow its source.
  if (route.query.incident) {
    draft.value.title = String(route.query.incident)
    const src = String(route.query.source ?? '')
    const probe = src.startsWith('watchtower/') ? src.slice('watchtower/'.length) : ''
    draft.value.components = data.value.components.filter((c) => (probe && c.kind === 'probe' && c.ref === probe) || (c.kind === 'source' && c.ref === src)).map((c) => c.id)
  }
}))

const stateOf = (id) => preview.value?.components.find((c) => c.id === id)?.state
// The fleet's things not on the page, by kind, for adding.
const offered = computed(() => {
  const q = pick.value.toLowerCase()
  return kinds
    .map((k) => ({ ...k, items: (data.value?.candidates ?? []).filter((c) => c.kind === k.key && !c.shown && (!q || c.name.toLowerCase().includes(q))) }))
    .filter((g) => g.items.length)
})
const kindWords = { probe: 'uptime check', source: 'source', group: 'group', manual: 'set by hand' }
const active = computed(() => (data.value?.incidents ?? []).filter((i) => !i.resolved_ms && !(i.kind === 'maintenance' && i.ends_ms && i.ends_ms < Date.now())))
const closed = computed(() => (data.value?.incidents ?? []).filter((i) => !active.value.includes(i)).slice(0, 10))
const statuses = (kind) => (kind === 'maintenance' ? ['scheduled', 'in_progress', 'completed'] : ['investigating', 'identified', 'monitoring', 'resolved'])

const savePage = () => run(async () => {
  await api('/api/v1/admin/status/page', { method: 'PUT', body: page.value })
  await load()
}, 'Saved.')
const saveAuto = () => run(async () => {
  const exclude = excludeText.value.split('\n').map((l) => l.trim()).filter(Boolean)
  await api('/api/v1/admin/status/auto', { method: 'PUT', body: { auto: auto.value.auto, auto_kinds: auto.value.auto_kinds, exclude } })
  await load()
})
const useRecommended = () => run(async () => {
  await api('/api/v1/admin/status/auto', { method: 'PUT', body: { auto: true, auto_kinds: data.value.recommended, exclude: auto.value.exclude } })
  await load()
}, 'The page lists your uptime checks and ECS services, and keeps up with them.')
const show = (c) => run(async () => {
  await api('/api/v1/admin/status/show', { method: 'POST', body: { kind: c.kind, ref: c.ref, shown: true } })
  await load()
})
// A component that follows something in the fleet comes off through the fleet, so an automatic one stays
// off; one set by hand is deleted.
const takeOff = (c) => run(async () => {
  const cand = data.value.candidates.find((x) => x.component === c.id)
  if (cand) await api('/api/v1/admin/status/show', { method: 'POST', body: { kind: cand.kind, ref: cand.ref, shown: false } })
  else await api(`/api/v1/admin/status/components/${c.id}`, { method: 'DELETE' })
  await load()
})
// A component that follows something in the fleet takes its name from the fleet, so renaming it renames
// the thing everywhere; one set by hand just changes.
const rename = (c, name) => run(async () => {
  const cand = data.value.candidates.find((x) => x.component === c.id)
  if (cand) await api('/api/v1/admin/status/show', { method: 'POST', body: { kind: cand.kind, ref: cand.ref, name, shown: true } })
  else await api(`/api/v1/admin/status/components/${c.id}`, { method: 'PUT', body: { ...c, name } })
  await load()
})
const sortByName = () => run(async () => {
  await api('/api/v1/admin/status/components/sort', { method: 'POST' })
  await load()
})
const addManual = () => run(async () => {
  await api('/api/v1/admin/status/components', { method: 'POST', body: { name: manualName.value, kind: 'manual' } })
  manualName.value = ''
  await load()
})
const saveComponent = (c) => run(async () => {
  await api(`/api/v1/admin/status/components/${c.id}`, { method: 'PUT', body: c })
  await load()
})
const move = (i, by) => run(async () => {
  const list = data.value.components
  const a = list[i], b = list[i + by]
  if (!b) return
  await api(`/api/v1/admin/status/components/${a.id}`, { method: 'PUT', body: { ...a, position: b.position } })
  await api(`/api/v1/admin/status/components/${b.id}`, { method: 'PUT', body: { ...b, position: a.position === b.position ? b.position + by : a.position } })
  await load()
})
const create = () => run(async () => {
  const d = draft.value
  const body = { kind: d.kind, title: d.title, impact: d.kind === 'maintenance' ? 'none' : d.impact, body: d.body, components: d.components, notify: d.notify }
  if (d.kind === 'maintenance') {
    body.starts_ms = new Date(d.starts).getTime()
    body.ends_ms = new Date(d.ends).getTime()
  }
  await api('/api/v1/admin/status/incidents', { method: 'POST', body })
  draft.value = blankIncident()
  await load()
}, 'Posted.')
const post = (i) => run(async () => {
  const u = updates.value[i.id]
  await api(`/api/v1/admin/status/incidents/${i.id}/updates`, { method: 'POST', body: { status: u.status, body: u.body, notify: u.notify } })
  delete updates.value[i.id]
  await load()
}, 'Update posted.')
const startUpdate = (i) => (updates.value[i.id] = { status: i.status, body: '', notify: true })
const removeIncident = () => run(async () => {
  const i = deleting.value
  deleting.value = null
  await api(`/api/v1/admin/status/incidents/${i.id}`, { method: 'DELETE' })
  await load()
})
const loadSubscribers = () => run(async () => {
  subscribers.value = (await api('/api/v1/admin/status/subscribers')).subscribers
})
const removeSubscriber = (s) => run(async () => {
  await api(`/api/v1/admin/status/subscribers/${s.id}`, { method: 'DELETE' })
  await loadSubscribers()
  await load()
})
</script>

<template>
  <div v-if="data" class="space-y-5">
    <p v-if="notice" class="notice whitespace-pre-line" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:status:the-page" title="The page" :level="3">
      <template #lead><Icon name="external" class="muted" /></template>
      <template #head>
        <a v-if="data.page.enabled" :href="data.url" target="_blank" rel="noopener" class="link ml-auto text-sm" data-testid="status-link">Open it</a>
      </template>
      <form class="grid gap-3 px-4 py-3 sm:grid-cols-2" @submit.prevent="savePage">
        <label class="field">Title
          <input v-model="page.title" required maxlength="100" class="input" aria-label="Status page title" />
        </label>
        <p v-if="me?.hosts" class="field text-sm">At <a :href="data.url" class="link" data-testid="status-url">{{ data.url.replace(/^https?:\/\//, '') }}</a>
          <span class="text-xs muted">Your organization's address, set in Settings → Organization.</span></p>
        <label v-else class="field">Address
          <span class="flex items-center gap-1">
            <input v-model="page.slug" required pattern="[a-z0-9][a-z0-9-]{1,38}[a-z0-9]" class="input min-w-0 flex-1" aria-label="Status page address" placeholder="acme" /></span>
          <span class="text-xs muted" data-testid="status-url">{{ data.page.slug === page.slug && data.page.slug ? data.url : 'Your organization\'s own: lower-case letters, digits and dashes.' }}</span>
        </label>
        <label class="field sm:col-span-2">Description
          <textarea v-model="page.description" maxlength="1000" rows="2" class="input" aria-label="Status page description" />
        </label>
        <label class="flex items-center gap-2 text-sm"><input v-model="page.enabled" type="checkbox" aria-label="Published" />Published: anyone with the address can see it</label>
        <label class="flex items-center gap-2 text-sm"><input v-model="page.show_deployments" type="checkbox" />Show deployments in progress</label>
        <div class="sm:col-span-2"><button type="submit" class="btn btn-primary">Save</button></div>
      </form>
    </Section>

    <Section id="settings:status:components" title="Components" :level="3" data-testid="components">
      <template #lead><Icon name="tiles" class="muted" /></template>
      <template #head>
        <span class="text-xs muted">What the page lists, from your fleet.</span>
        <button v-if="!data.page.auto" class="btn btn-sm btn-primary ml-auto" data-testid="recommended" @click="useRecommended">Use the recommended view</button>
      </template>

      <div class="space-y-3 border-b border-[var(--color-border)] px-4 py-3">
        <label class="flex items-center gap-2 text-sm font-medium"><input v-model="auto.auto" type="checkbox" aria-label="List the fleet automatically" @change="saveAuto" />
          List my fleet automatically</label>
        <template v-if="auto.auto">
          <fieldset class="flex flex-wrap gap-x-5 gap-y-1 text-sm">
            <legend class="mb-1 text-xs muted">Everything of these kinds goes on the page, and leaves it when it leaves the fleet. Recommended: uptime checks and ECS services, what customers reach.</legend>
            <label v-for="k in kinds" :key="k.key" class="flex items-center gap-2"><input v-model="auto.auto_kinds" type="checkbox" :value="k.key" @change="saveAuto" />{{ k.label }}</label>
          </fieldset>
          <label class="field">Leave out
            <textarea v-model="excludeText" rows="2" class="input font-mono text-[13px]" aria-label="Leave out patterns" placeholder="*-staging&#10;internal-*" @change="saveAuto" />
            <span class="text-xs muted">One name pattern a line; * matches anything. Taking something off the page below adds its name here.</span>
          </label>
        </template>
      </div>

      <div class="flex flex-wrap items-center gap-3 px-4 pb-1 pt-3">
        <h4 class="text-xs font-medium uppercase tracking-wide muted">On the page</h4>
        <span class="text-xs muted">A name you give something here is its name across DevOpsWatchtower.</span>
        <button v-if="data.components.length > 1" class="btn btn-sm ml-auto" data-testid="sort" @click="sortByName">Sort A–Z</button>
      </div>
      <p v-if="!data.components.length" class="px-4 pb-3 text-sm muted">Nothing yet. Use the recommended view, or add from your fleet below.</p>
      <Paged v-slot="{ items }" :items="data.components.map((c, i) => ({ c, i }))" :size="20" label="components">
      <ul class="divide-y divide-[var(--color-border)]">
        <li v-for="{ c, i } in items" :key="c.id" class="flex flex-wrap items-center gap-x-3 gap-y-2 px-4 py-2" :data-component="c.name">
          <span class="min-w-[10rem] flex-1">
            <input class="input h-8 w-full font-medium" :value="c.name" :aria-label="`Name of ${c.name} on the page`" @change="rename(c, $event.target.value)" />
            <span class="mt-0.5 block text-xs muted">{{ kindWords[c.kind] }}<template v-if="c.ref">: {{ c.ref.replace('ecs-service:', '') }}</template><template v-if="c.auto"> · listed automatically</template></span>
          </span>
          <StatusDot v-if="stateOf(c.id)" :status="stateOf(c.id)" />
          <select class="select h-8" :value="c.override || ''" :aria-label="`Override ${c.name}`" @change="saveComponent({ ...c, override: $event.target.value })">
            <option value="">as worked out</option><option value="operational">operational</option><option value="degraded">degraded</option>
            <option value="partial_outage">partial outage</option><option value="major_outage">major outage</option><option value="maintenance">maintenance</option>
          </select>
          <span class="flex">
            <button class="btn btn-ghost btn-icon btn-sm" :disabled="i === 0" :aria-label="`Move ${c.name} up`" @click="move(i, -1)"><Icon name="up" /></button>
            <button class="btn btn-ghost btn-icon btn-sm" :disabled="i === data.components.length - 1" :aria-label="`Move ${c.name} down`" @click="move(i, 1)"><Icon name="down" /></button>
            <button class="btn btn-ghost btn-icon btn-sm" :aria-label="`Take ${c.name} off the page`" title="Take it off the page" @click="takeOff(c)"><Icon name="x" /></button>
          </span>
        </li>
      </ul>
      </Paged>

      <div class="flex flex-wrap items-center gap-3 border-t border-[var(--color-border)] px-4 pb-1 pt-3">
        <h4 class="text-xs font-medium uppercase tracking-wide muted">Add from your fleet</h4>
        <input v-model="pick" type="search" class="input ml-auto h-8 w-full sm:w-56" placeholder="Filter" aria-label="Filter your fleet" />
      </div>
      <div v-for="g in offered" :key="g.key" class="px-4 py-2">
        <p class="mb-1 text-xs muted">{{ g.label }}</p>
        <Paged v-slot="{ items }" :items="g.items" :size="40" :label="`${g.label} to add`" :reset="pick">
        <ul class="flex flex-wrap gap-2">
          <li v-for="c in items" :key="c.ref">
            <button class="btn btn-sm" :data-candidate="c.name" :title="c.excluded ? 'Left out by a pattern; adding it takes the pattern away' : `Put ${c.name} on the page`" @click="show(c)">
              <Icon name="plus" :size="14" />{{ c.name }}<span v-if="c.excluded" class="text-[11px] muted">left out</span>
            </button>
          </li>
        </ul>
        </Paged>
      </div>
      <p v-if="!offered.length" class="px-4 py-2 text-sm muted">{{ pick ? 'Nothing matches.' : 'Everything in your fleet is on the page.' }}</p>
      <form class="flex flex-wrap items-end gap-3 border-t border-[var(--color-border)] px-4 py-3" @submit.prevent="addManual">
        <label class="field min-w-[12rem] flex-1">Or add one you set by hand
          <input v-model="manualName" required maxlength="80" class="input" aria-label="Name of a component set by hand" placeholder="Billing" />
        </label>
        <button type="submit" class="btn">Add</button>
      </form>
    </Section>

    <Section id="settings:status:incidents-and-maintenance" title="Incidents and maintenance" :level="3">
      <template #lead><Icon name="warn" class="muted" /></template>
      <Paged v-slot="{ items }" :items="active" label="open incidents">
      <ul class="divide-y divide-[var(--color-border)]">
        <li v-for="i in items" :key="i.id" class="space-y-2 px-4 py-3" :data-incident="i.title">
          <div class="flex flex-wrap items-center gap-2">
            <span class="min-w-0 flex-1 font-medium">{{ i.title }}</span>
            <span class="badge">{{ i.kind === 'maintenance' ? 'maintenance' : impactWords[i.impact] }}</span>
            <StatusDot :status="i.status" pill />
            <button class="btn btn-sm" @click="startUpdate(i)">Post an update</button>
            <button class="btn btn-ghost btn-icon btn-sm" :aria-label="`Delete ${i.title}`" @click="deleting = i"><Icon name="x" /></button>
          </div>
          <p class="text-xs muted">{{ fmtTime(i.starts_ms) }}<template v-if="i.ends_ms"> to {{ fmtTime(i.ends_ms) }}</template> · latest: {{ i.updates[0]?.body }}</p>
          <form v-if="updates[i.id]" class="flex flex-wrap items-end gap-3" @submit.prevent="post(i)">
            <label class="field">Status
              <select v-model="updates[i.id].status" class="select" aria-label="Update status">
                <option v-for="s in statuses(i.kind)" :key="s" :value="s">{{ s.replace('_', ' ') }}</option>
              </select>
            </label>
            <label class="field min-w-[14rem] flex-1">Message
              <input v-model="updates[i.id].body" required class="input" aria-label="Update message" />
            </label>
            <label class="flex items-center gap-2 text-sm"><input v-model="updates[i.id].notify" type="checkbox" />Email subscribers</label>
            <button type="submit" class="btn btn-primary">Post</button>
          </form>
        </li>
        <li v-if="!active.length" class="px-4 py-3 text-sm muted">Nothing open.</li>
      </ul>
      </Paged>
      <form class="grid gap-3 border-t border-[var(--color-border)] px-4 py-3 sm:grid-cols-2" @submit.prevent="create">
        <div class="seg sm:col-span-2" role="tablist" aria-label="Kind">
          <button type="button" role="tab" :aria-selected="draft.kind === 'incident'" @click="draft.kind = 'incident'">Open an incident</button>
          <button type="button" role="tab" :aria-selected="draft.kind === 'maintenance'" @click="draft.kind = 'maintenance'">Plan maintenance</button>
        </div>
        <label class="field sm:col-span-2">Title
          <input v-model="draft.title" required maxlength="200" class="input" aria-label="Incident title" />
        </label>
        <label v-if="draft.kind === 'incident'" class="field">Impact
          <select v-model="draft.impact" class="select" aria-label="Impact">
            <option value="minor">Minor: degraded</option><option value="major">Major: partial outage</option><option value="critical">Critical: major outage</option><option value="none">None</option>
          </select>
        </label>
        <template v-else>
          <label class="field">Starts<input v-model="draft.starts" type="datetime-local" required class="input" aria-label="Maintenance starts" /></label>
          <label class="field">Ends<input v-model="draft.ends" type="datetime-local" required class="input" aria-label="Maintenance ends" /></label>
        </template>
        <fieldset class="text-sm sm:col-span-2">
          <legend class="mb-1 text-xs muted">Affects</legend>
          <span class="flex flex-wrap gap-x-4 gap-y-1">
            <label v-for="c in data.components" :key="c.id" class="flex items-center gap-2"><input v-model="draft.components" type="checkbox" :value="c.id" />{{ c.name }}</label>
            <span v-if="!data.components.length" class="muted">Add components above first.</span>
          </span>
        </fieldset>
        <label class="field sm:col-span-2">Message
          <textarea v-model="draft.body" required rows="3" class="input" aria-label="Incident message" placeholder="What people see, and what you are doing about it." />
        </label>
        <div class="flex flex-wrap items-center gap-4 sm:col-span-2">
          <button type="submit" class="btn btn-primary">{{ draft.kind === 'maintenance' ? 'Plan it' : 'Open it' }}</button>
          <label class="flex items-center gap-2 text-sm"><input v-model="draft.notify" type="checkbox" />Email {{ data.subscribers }} subscriber{{ data.subscribers === 1 ? '' : 's' }}</label>
        </div>
      </form>
      <details v-if="closed.length" class="border-t border-[var(--color-border)]">
        <summary class="cursor-pointer px-4 py-2 text-sm muted">Closed ({{ closed.length }})</summary>
        <Paged v-slot="{ items }" :items="closed" label="closed incidents">
        <ul class="divide-y divide-[var(--color-border)]">
          <li v-for="i in items" :key="i.id" class="flex flex-wrap items-center gap-2 px-4 py-2 text-sm">
            <span class="min-w-0 flex-1">{{ i.title }}</span><span class="text-xs muted">{{ fmtTime(i.starts_ms) }}</span>
            <button class="btn btn-ghost btn-icon btn-sm" :aria-label="`Delete ${i.title}`" @click="deleting = i"><Icon name="x" /></button>
          </li>
        </ul>
        </Paged>
      </details>
    </Section>

    <Section id="settings:status:subscribers" title="Subscribers" :level="3">
      <template #lead><Icon name="mail" class="muted" /></template>
      <template #head>
        <span class="text-xs muted" data-testid="subscriber-count">{{ data.subscribers }} confirmed<template v-if="data.waiting">, {{ data.waiting }} waiting to confirm</template></span>
        <button v-if="!subscribers" class="btn btn-sm ml-auto" @click="loadSubscribers">Show</button>
      </template>
      <Paged v-if="subscribers" v-slot="{ items }" :items="subscribers" :size="20" label="subscribers">
      <ul class="divide-y divide-[var(--color-border)]">
        <li v-for="s in items" :key="s.id" class="flex flex-wrap items-center gap-2 px-4 py-2 text-sm">
          <span class="min-w-0 flex-1 truncate">{{ s.email }}</span>
          <span class="text-xs muted">{{ [s.incidents && 'incidents', s.maintenance && 'maintenance', s.deployments && 'deployments'].filter(Boolean).join(', ') }}</span>
          <span v-if="!s.confirmed" class="badge">waiting</span>
          <button class="btn btn-ghost btn-icon btn-sm" :aria-label="`Remove ${s.email}`" @click="removeSubscriber(s)"><Icon name="x" /></button>
        </li>
        <li v-if="!subscribers.length" class="px-4 py-2 text-sm muted">Nobody yet.</li>
      </ul>
      </Paged>
    </Section>

    <SettingsConfirm :open="!!deleting" :title="`Delete ${deleting?.title}?`" action="Delete" @update:open="deleting = null" @confirm="removeIncident">
      <p>It goes from the page and its history. Subscribers are not told.</p>
    </SettingsConfirm>
  </div>
</template>

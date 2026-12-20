<script setup>
import { ref, computed, watch, onMounted, nextTick } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import EmptyState from './EmptyState.vue'
import SecretReveal from './SecretReveal.vue'
import Modal from './Modal.vue'
import StatusDot from './StatusDot.vue'
import SettingsConfirm from './SettingsConfirm.vue'
import { formatWhen } from '../lib/format.js'

// Admins: every machine token, and making new ones. Hosts get push tokens by enrolling; apps, deploy
// tools and minters get theirs here, in a dialog that opens empty. A secret is shown once, in a dialog of
// its own, and the form it came from is cleared.
const tokens = ref(null)
const notice = ref('')
const error = ref(false)
const secret = ref(null)
const q = ref('')
const kindFilter = ref('')
const showRevoked = ref(false)
const confirming = ref(null)
const making = ref(false)
const formError = ref('')
const busy = ref(false)
const kind = ref('app')
const names = ref({})
// What a new read token may read, the deployment targets it is kept to and the source groups whose
// sources it is kept to (blank: every one).
const readScopes = ref({})
const readTargets = ref('')
const readGroups = ref('')
function clearForm() {
  kind.value = 'app'
  names.value = { app: '', deploy: '', minter: '', read: '' }
  readScopes.value = { sources: true, deployments: false, history: false, alarms: false }
  readTargets.value = ''
  readGroups.value = ''
  formError.value = ''
}
clearForm()
function openNew() {
  clearForm()
  making.value = true
}
// Groups keep what a token reads of sources: the fleet, history and alarms.
const readsSources = computed(() => readScopes.value.sources || readScopes.value.history || readScopes.value.alarms)
const list = (v) => v.split(',').map((x) => x.trim()).filter(Boolean)

const kinds = [
  {
    key: 'app', label: 'App push', icon: 'live', inputLabel: 'App name', example: 'agents-api', button: 'Make an app push token', path: '/api/v1/admin/app-tokens', field: 'name', prefix: 'Push token for the app',
    text: 'Pushes JSON metrics and events for one app source, for apps that do not run the agent.',
  },
  {
    key: 'deploy', label: 'Deploy', icon: 'deploy', inputLabel: 'Deploy tool name', example: 'devopsfoundry', button: 'Make a deploy token', path: '/api/v1/admin/deploy-tokens', field: 'name', prefix: 'Deploy token',
    text: 'Opens, extends and closes deployment windows, which hold alarm email while a deploy runs.',
  },
  {
    key: 'minter', label: 'Minter', icon: 'key', inputLabel: 'Minter name', example: 'scheduler', button: 'Make a minter token', path: '/api/v1/admin/minters', field: 'name', prefix: 'Minter token',
    text: 'Trades for push tokens for computers it names, for a scheduler that starts short-lived machines.',
  },
  {
    key: 'read', label: 'Read', icon: 'search', inputLabel: 'Reader name', example: 'coverage', button: 'Make a read token', path: '/api/v1/admin/read-tokens', field: 'name', prefix: 'Read token',
    text: 'Reads, for a script or another system, and can change nothing: the fleet\'s sources and ECS tasks, the deployment windows, the metrics\' history or the alarms (never who gets the email), in any mix. Kept to some source groups, it reads only those groups\' sources, and no ECS tasks.',
  },
]
const current = computed(() => kinds.find((k) => k.key === kind.value))
watch(kind, () => (formError.value = ''))

// kindOf names a token for people: host and app push tokens share the kind "source" and differ by group.
const kindOf = (t) => (t.kind === 'source' ? (t.group === 'apps' ? 'app push' : 'host push') : t.kind)
// groupOf is the Group column: a read token shows what it reads there.
const groupOf = (t) => (t.kind === 'read'
  ? (t.scopes ?? []).join(', ') + (t.targets?.length ? ` of ${t.targets.join(', ')}` : '') + (t.groups?.length ? ` in ${t.groups.join(', ')}` : '')
  : t.group)
const kindNames = computed(() => [...new Set((tokens.value ?? []).map(kindOf))].sort())

async function load() {
  tokens.value = (await api('/api/v1/admin/tokens')).tokens ?? []
}
async function run(fn) {
  notice.value = ''
  error.value = false
  try {
    await fn()
  } catch (e) {
    notice.value = e.message
    error.value = true
  }
}
onMounted(() => run(load))

const shown = computed(() => {
  const needle = q.value.trim().toLowerCase()
  // Newest first, so one just made is on the first page.
  return (tokens.value ?? []).filter((t) =>
    (showRevoked.value || !t.revoked) &&
    (!kindFilter.value || kindOf(t) === kindFilter.value) &&
    (!needle || [t.id, t.source, groupOf(t), kindOf(t)].some((x) => String(x ?? '').toLowerCase().includes(needle))))
    .sort((a, b) => (b.created ?? 0) - (a.created ?? 0))
})
const revokedCount = computed(() => (tokens.value ?? []).filter((t) => t.revoked).length)

const nameInput = ref(null)
// The dialog's body renders as it opens, after showModal, so autofocus alone can miss it.
watch(making, async (open) => {
  if (open) {
    await nextTick()
    nameInput.value?.focus()
  }
})
watch(kind, async () => {
  if (making.value) {
    await nextTick()
    nameInput.value?.focus()
  }
})

// make sends the form; on success it closes and clears the form and shows the secret. A refusal stays
// in the form, which keeps what was typed.
async function make() {
  const k = current.value
  const name = names.value[k.key].trim()
  const body = { [k.field]: name }
  formError.value = ''
  if (k.key === 'read') {
    body.scopes = Object.keys(readScopes.value).filter((sc) => readScopes.value[sc])
    if (!body.scopes.length) {
      formError.value = 'Choose what the read token may read.'
      return
    }
    if (readScopes.value.deployments) body.targets = list(readTargets.value)
    if (readsSources.value) body.groups = list(readGroups.value)
  }
  busy.value = true
  try {
    const r = await api(k.path, { method: 'POST', body })
    making.value = false
    clearForm()
    secret.value = { title: `${k.prefix} ${name}`, label: 'Shown once', value: r.token }
  } catch (e) {
    formError.value = e.message
    return
  } finally {
    busy.value = false
  }
  await run(load)
}
const revoke = () => run(async () => {
  const t = confirming.value
  confirming.value = null
  await api(`/api/v1/admin/tokens/${t.id}/revoke`, { method: 'POST' })
  notice.value = `Revoked ${t.source}. Its next request is refused.`
  showRevoked.value = true
  await load()
})
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:tokens:machine-tokens" title="Machine tokens" :reveal="!!q.trim()" :level="3">
      <template #lead><Icon name="key" class="muted" /></template>
      <template #head>
        <span v-if="tokens" class="text-xs muted">{{ tokens.length - revokedCount }} active</span>
        <div class="flex w-full flex-wrap items-center gap-2 sm:ml-auto sm:w-auto">
          <input v-model="q" type="search" class="input h-8 min-w-0 flex-1 sm:w-48 sm:flex-none" placeholder="Filter tokens" aria-label="Filter tokens" />
          <select v-model="kindFilter" class="select h-8" aria-label="Kind">
            <option value="">All kinds</option>
            <option v-for="k in kindNames" :key="k" :value="k">{{ k }}</option>
          </select>
          <label class="inline-flex items-center gap-2 text-xs muted"><input v-model="showRevoked" type="checkbox" class="accent-[var(--color-accent-fill)]" />Revoked ({{ revokedCount }})</label>
          <button class="btn btn-primary btn-sm" @click="openNew"><Icon name="plus" />New token</button>
        </div>
      </template>
      <EmptyState v-if="tokens && !shown.length" icon="key" title="No tokens match." :text="tokens.length ? 'Change the filters, or show revoked tokens.' : 'Enroll a host, or make one with New token.'" />
      <Paged v-else v-slot="{ items }" :items="shown" :size="20" label="tokens" :reset="`${q}|${kindFilter}|${showRevoked}`">
      <div class="overflow-x-auto" data-testid="tokens">
        <table class="tbl">
          <thead><tr><th>Name</th><th>Kind</th><th>Group</th><th>Token</th><th>Created</th><th>Status</th><th></th></tr></thead>
          <tbody>
            <tr v-for="t in items" :key="t.id" :data-token="t.source" :class="t.revoked ? 'opacity-60' : ''">
              <td class="max-w-[14rem] truncate font-medium" :title="t.source">{{ t.source }}</td>
              <td><span class="badge">{{ kindOf(t) }}</span></td>
              <td class="muted">{{ groupOf(t) }}</td>
              <td class="font-mono text-xs muted">{{ t.id }}</td>
              <td class="whitespace-nowrap muted">{{ t.created ? formatWhen(t.created * 1000) : '' }}</td>
              <td><StatusDot :status="t.revoked ? 'revoked' : 'up'" :label="t.revoked ? 'revoked' : 'active'" /></td>
              <td class="r"><button v-if="!t.revoked" class="btn btn-sm btn-danger" @click="confirming = t">Revoke</button></td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <Modal v-model:open="making" title="New token" wide>
      <div class="space-y-3">
        <div class="seg max-w-full overflow-x-auto" role="tablist" aria-label="Kind of token">
          <button v-for="k in kinds" :key="k.key" type="button" role="tab" :aria-selected="kind === k.key" @click="kind = k.key"><Icon :name="k.icon" />{{ k.label }}</button>
        </div>
        <p class="text-sm muted">{{ current.text }}</p>
        <form id="new-token" class="space-y-3" @submit.prevent="make">
          <label class="field">{{ current.inputLabel }}
            <input ref="nameInput" v-model="names[current.key]" required autofocus class="input" :placeholder="current.example" :aria-label="current.inputLabel" />
          </label>
          <template v-if="current.key === 'read'">
            <fieldset class="flex flex-wrap items-center gap-3 text-sm">
              <legend class="mb-1 text-sm">What it may read</legend>
              <label class="inline-flex items-center gap-2"><input v-model="readScopes.sources" type="checkbox" class="accent-[var(--color-accent-fill)]" />Sources</label>
              <label class="inline-flex items-center gap-2"><input v-model="readScopes.deployments" type="checkbox" class="accent-[var(--color-accent-fill)]" />Deployments</label>
              <label class="inline-flex items-center gap-2" title="Each host's charts over any window, back two years through the rollups, and any metric's series"><input v-model="readScopes.history" type="checkbox" class="accent-[var(--color-accent-fill)]" />History</label>
              <label class="inline-flex items-center gap-2" title="The alarms now and their recent history, with the silences on them, never who gets the email"><input v-model="readScopes.alarms" type="checkbox" class="accent-[var(--color-accent-fill)]" />Alarms</label>
            </fieldset>
            <label v-if="readScopes.deployments" class="field">Targets (blank for every one)
              <input v-model="readTargets" class="input" placeholder="agents-api, agents-web" aria-label="Deployment targets" />
            </label>
            <label v-if="readsSources" class="field">Source groups (blank for every one)
              <input v-model="readGroups" class="input" placeholder="servers, checks" aria-label="Source groups" />
            </label>
          </template>
          <p v-if="formError" class="notice notice-error" role="alert" data-testid="form-error"><Icon name="warn" />{{ formError }}</p>
        </form>
      </div>
      <template #footer>
        <button type="button" class="btn" @click="making = false">Cancel</button>
        <button type="submit" form="new-token" class="btn btn-primary" :disabled="busy">{{ current.button }}</button>
      </template>
    </Modal>

    <Modal :open="!!secret" :title="secret?.title ?? ''" persistent @update:open="(v) => !v && (secret = null)">
      <SecretReveal v-if="secret" :label="secret.label" :value="secret.value" :dismissable="false" hint="Copy it now. Only a hash is kept, so it cannot be shown again; if it is lost, revoke it and make another." />
      <template #footer>
        <button type="button" class="btn btn-primary" @click="secret = null">Done</button>
      </template>
    </Modal>

    <SettingsConfirm :open="!!confirming" :title="`Revoke ${confirming?.source ?? ''}?`" @update:open="(v) => !v && (confirming = null)" @confirm="revoke">
      <p>The {{ confirming && kindOf(confirming) }} token <span class="font-mono">{{ confirming?.id }}</span> stops working from its next request. This cannot be undone.</p>
      <p v-if="confirming?.kind === 'source' && confirming?.group !== 'apps'" class="muted">The host stops pushing until it enrolls again. Its silence raises its absence alarm, unless it said goodbye.</p>
    </SettingsConfirm>
  </div>
</template>

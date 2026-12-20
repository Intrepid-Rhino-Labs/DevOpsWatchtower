<script setup>
import { ref, computed, watch, onMounted, nextTick } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import EmptyState from './EmptyState.vue'
import SecretReveal from './SecretReveal.vue'
import SettingsConfirm from './SettingsConfirm.vue'
import Modal from './Modal.vue'
import { formatWhen } from '../lib/format.js'

// Admins: the deploy hooks. A window opened for a hook's target calls it before the deploy restarts
// anything, so the service can tell its front ends; the deploy tool waits until each has answered or timed
// out. A hook is added in a dialog that opens empty; the secret that signs its calls is shown once, in a
// dialog of its own, and the form is cleared.
const hooks = ref(null)
const isPrivate = ref(false)
const notice = ref('')
const error = ref(false)
const secret = ref(null)
const confirming = ref(null)
const testing = ref('')
const adding = ref(false)
const busy = ref(false)
const formError = ref('')
const form = ref({})
const targetInput = ref(null)
function clearForm() {
  form.value = { target: '', url: '', timeout_seconds: 30, on_timeout: 'proceed' }
  formError.value = ''
}
clearForm()
function openNew() {
  clearForm()
  adding.value = true
}
// The dialog's body renders as it opens, after showModal, so autofocus alone can miss it.
watch(adding, async (open) => {
  if (open) {
    await nextTick()
    targetInput.value?.focus()
  }
})

async function load() {
  const r = await api('/api/v1/admin/deploy-hooks')
  hooks.value = r.hooks ?? []
  isPrivate.value = !!r.private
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

// errorOf reads the API's {"error": ...} answer out of a failed call's message.
function errorOf(e) {
  try {
    return JSON.parse(e.message).error ?? e.message
  } catch {
    return e.message
  }
}

// add sends the form; on success it closes and clears the form and shows the secret. A refusal stays in
// the form, which keeps what was typed.
async function add() {
  formError.value = ''
  busy.value = true
  try {
    const r = await api('/api/v1/admin/deploy-hooks', { method: 'POST', body: { ...form.value, timeout_seconds: Number(form.value.timeout_seconds) } })
    adding.value = false
    clearForm()
    secret.value = { title: `Signing secret for ${r.hook.target}'s hook`, label: `Hook ${r.hook.id}; shown once`, value: r.secret }
  } catch (e) {
    formError.value = errorOf(e)
    return
  } finally {
    busy.value = false
  }
  await run(load)
}
const test = (h) => run(async () => {
  testing.value = h.id
  try {
    const c = await api(`/api/v1/admin/deploy-hooks/${h.id}/test`, { method: 'POST' })
    notice.value = c.state === 'answered' ? `${h.url} answered (${c.detail}, ${c.took_ms} ms).` : `${h.url} did not answer: ${c.detail}.`
    error.value = c.state !== 'answered'
  } catch (e) {
    throw new Error(errorOf(e))
  } finally {
    testing.value = ''
  }
})
const remove = () => run(async () => {
  const h = confirming.value
  confirming.value = null
  await api(`/api/v1/admin/deploy-hooks/${h.id}`, { method: 'DELETE' })
  notice.value = `Deleted ${h.target}'s hook ${h.id}. Windows no longer call it.`
  await load()
})
const placeholder = computed(() => (isPrivate.value ? 'https://app.example.com/hooks/watchtower, or http:// on a private address' : 'https://app.example.com/hooks/watchtower'))
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:hooks:deploy-hooks" title="Deploy hooks" :level="3">
      <template #lead><Icon name="deploy" class="muted" /></template>
      <template #head>
        <span v-if="hooks" class="text-xs muted">{{ hooks.length }}</span>
        <button class="btn btn-primary btn-sm ml-auto" @click="openNew"><Icon name="plus" />New hook</button>
      </template>
      <p class="border-b border-[var(--color-border)] px-4 py-3 text-sm muted">
        When a deploy tool opens a window for a hook's target, DevOpsWatchtower posts <span class="font-mono">deployment.starting</span> to its URL, signed with the hook's secret,
        and the window is ready once the service answers 2xx or the timeout passes. The deploy tool waits for ready before it restarts anything.
        The service also hears <span class="font-mono">deployment.live</span> and <span class="font-mono">deployment.ended</span>.
      </p>
      <EmptyState v-if="hooks && !hooks.length" icon="deploy" title="No hooks yet." text="Add one with New hook for each service that should hear before its target is deployed." />
      <Paged v-else v-slot="{ items }" :items="hooks ?? []" :size="20" label="hooks">
      <div class="overflow-x-auto" data-testid="hooks">
        <table class="tbl">
          <thead><tr><th>Target</th><th>URL</th><th class="r">Timeout</th><th>If not answered</th><th>Added</th><th></th></tr></thead>
          <tbody>
            <tr v-for="h in items" :key="h.id" :data-hook="h.id">
              <td class="font-medium">{{ h.target }}</td>
              <td class="max-w-[22rem] truncate font-mono text-xs" :title="h.url">{{ h.url }}</td>
              <td class="r num">{{ h.timeout_seconds }} s</td>
              <td>{{ h.on_timeout === 'hold' ? 'tell the deploy tool' : 'go ahead' }}</td>
              <td class="whitespace-nowrap muted" :title="h.created_by">{{ formatWhen(h.created_ms) }}</td>
              <td class="r whitespace-nowrap">
                <button class="btn btn-sm" :disabled="testing === h.id" @click="test(h)">{{ testing === h.id ? 'Testing' : 'Test' }}</button>
                <button class="btn btn-sm btn-danger ml-2" @click="confirming = h">Delete</button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <Modal v-model:open="adding" title="New hook">
      <form id="new-hook" class="space-y-3" @submit.prevent="add">
        <label class="field">Target
          <input ref="targetInput" v-model="form.target" required autofocus class="input" placeholder="agents-api" aria-label="Target" />
        </label>
        <label class="field">URL
          <input v-model="form.url" required type="url" class="input" :placeholder="placeholder" aria-label="URL" />
        </label>
        <div class="flex flex-wrap gap-3">
          <label class="field w-28">Timeout (s)
            <input v-model="form.timeout_seconds" required type="number" min="1" max="300" class="input" aria-label="Timeout in seconds" />
          </label>
          <label class="field">If not answered
            <select v-model="form.on_timeout" class="select" aria-label="If not answered">
              <option value="proceed">Go ahead</option>
              <option value="hold">Tell the deploy tool</option>
            </select>
          </label>
        </div>
        <p v-if="formError" class="notice notice-error" role="alert" data-testid="form-error"><Icon name="warn" />{{ formError }}</p>
      </form>
      <template #footer>
        <button type="button" class="btn" @click="adding = false">Cancel</button>
        <button type="submit" form="new-hook" class="btn btn-primary" :disabled="busy">Add hook</button>
      </template>
    </Modal>

    <Modal :open="!!secret" :title="secret?.title ?? ''" persistent @update:open="(v) => !v && (secret = null)">
      <SecretReveal v-if="secret" :label="secret.label" :value="secret.value" :dismissable="false" hint="Copy it into the service's secrets now; it checks each call's Watchtower-Signature with it. It cannot be shown again: if it is lost, delete the hook and add another." />
      <template #footer>
        <button type="button" class="btn btn-primary" @click="secret = null">Done</button>
      </template>
    </Modal>

    <SettingsConfirm :open="!!confirming" action="Delete" :title="`Delete ${confirming?.target ?? ''}'s hook?`" @update:open="(v) => !v && (confirming = null)" @confirm="remove">
      <p>Windows for {{ confirming?.target }} stop calling <span class="font-mono">{{ confirming?.url }}</span>. A window already waiting on it still finishes its call.</p>
    </SettingsConfirm>
  </div>
</template>

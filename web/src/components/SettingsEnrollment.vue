<script setup>
import { ref, computed, watch, onMounted, nextTick } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import EmptyState from './EmptyState.vue'
import SecretReveal from './SecretReveal.vue'
import StatusDot from './StatusDot.vue'
import SettingsConfirm from './SettingsConfirm.vue'
import SettingsCopyBlock from './SettingsCopyBlock.vue'
import EnrollMac from './EnrollMac.vue'
import Modal from './Modal.vue'
import { useRoute } from 'vue-router'
import { formatWhen } from '../lib/format.js'

// Admins: bringing hosts in. A one-time code for a single host, or a group key that many hosts of one
// group (an autoscaling group, a fleet of spot hosts) trade for their own push tokens at boot. Each is made
// in a dialog that opens empty; the code or key then shows once, with its command, in a dialog of its own,
// and the form is cleared.
const origin = window.location.origin
// ?mac opens Enroll a Mac, as the command palette's Enroll my Mac does.
const enrollingMac = ref(useRoute().query.mac !== undefined)
const notice = ref('')
const error = ref(false)
const keys = ref(null)
const codeGroup = ref('')
const sourceName = ref('')
const code = ref(null)
const keyForm = ref({})
const madeKey = ref(null)
// Which form is open: 'code', 'key' or ''.
const making = ref('')
const busy = ref(false)
const formError = ref('')
const codeInput = ref(null)
const keyInput = ref(null)
function clearForms() {
  codeGroup.value = ''
  keyForm.value = { group: '', expires_in: '720h' }
  formError.value = ''
}
clearForms()
function openForm(which) {
  clearForms()
  making.value = which
}
// The dialog's body renders as it opens, after showModal, so autofocus alone can miss it.
watch(making, async (which) => {
  if (which) {
    await nextTick()
    ;(which === 'code' ? codeInput : keyInput).value?.focus()
  }
})
// submit sends the open form; on success it closes and clears it and shows the secret. A refusal stays in
// the form, which keeps what was typed.
async function submit(fn) {
  formError.value = ''
  busy.value = true
  try {
    await fn()
    making.value = ''
    clearForms()
  } catch (e) {
    formError.value = e.message
  } finally {
    busy.value = false
  }
}
const showRevoked = ref(false)
const confirming = ref(null)
const lifetimes = [
  { key: '24h', label: '1 day' },
  { key: '168h', label: '7 days' },
  { key: '720h', label: '30 days' },
]

async function load() {
  keys.value = (await api('/api/v1/admin/group-keys')).group_keys ?? []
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

const now = Date.now()
const keyState = (k) => (k.revoked ? 'revoked' : k.expires * 1000 < now ? 'expired' : 'up')
const keyLabel = (k) => ({ revoked: 'revoked', expired: 'expired', up: 'active' })[keyState(k)]
const shownKeys = computed(() => (keys.value ?? []).filter((k) => showRevoked.value || keyState(k) === 'up'))
const hiddenKeys = computed(() => (keys.value ?? []).length - shownKeys.value.length)

const enrollCommand = computed(() => code.value &&
  `watchtower-agent enroll --collector ${origin} --code ${code.value.value} --source ${sourceName.value.trim() || '<host name>'}`)
const keyCommand = computed(() => madeKey.value &&
  `WATCHTOWER_GROUP_KEY=${madeKey.value.value} watchtower-agent enroll --collector ${origin}`)

const newCode = () => submit(async () => {
  const group = codeGroup.value.trim()
  const r = await api('/api/v1/admin/enrollment-codes', { method: 'POST', body: { group } })
  sourceName.value = ''
  code.value = { title: `Enrollment code for ${group}`, label: 'Valid 10 minutes, single use', value: r.code }
})
const newKey = () => submit(async () => {
  const body = { ...keyForm.value, group: keyForm.value.group.trim() }
  const r = await api('/api/v1/admin/group-keys', { method: 'POST', body })
  madeKey.value = { title: `Group key for ${body.group}`, label: 'Shown once', value: r.key }
  await run(load)
})
const revoke = () => run(async () => {
  const k = confirming.value
  confirming.value = null
  await api(`/api/v1/admin/group-keys/${k.id}/revoke`, { method: 'POST' })
  notice.value = `Revoked the group key ${k.id} for ${k.group}. Hosts already enrolled keep their own tokens.`
  await load()
})
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:enrollment:enroll-a-host" title="Enroll a host" :level="3">
      <template #lead><Icon name="server" class="muted" /></template>
      <template #head>
        <span class="text-xs muted">One host, single use, valid 10 minutes</span>
      </template>
      <div class="px-4 py-3">
        <button class="btn btn-primary" @click="openForm('code')"><Icon name="plus" />Make an enrollment code</button>
      </div>
    </Section>

    <Section id="settings:enrollment:enroll-a-mac" title="Enroll a Mac" :level="3">
      <template #lead><Icon name="laptop" class="muted" /></template>
      <template #head>
        <span class="text-xs muted">One command in Terminal: downloads, checks and installs the agent</span>
      </template>
      <div class="px-4 py-3">
        <button class="btn btn-primary" data-testid="enroll-a-mac" @click="enrollingMac = true"><Icon name="laptop" />Enroll a Mac</button>
      </div>
    </Section>
    <EnrollMac v-model:open="enrollingMac" />

    <Section id="settings:enrollment:group-keys" title="Group keys" :level="3">
      <template #lead><Icon name="key" class="muted" /></template>
      <template #head>
        <span class="text-xs muted">Reusable, for hosts that come and go</span>
        <button class="btn btn-primary btn-sm ml-auto" @click="openForm('key')"><Icon name="plus" />Make a group key</button>
      </template>
      <div class="flex items-center gap-3 px-4 py-2 text-xs">
        <label class="inline-flex items-center gap-2 muted"><input v-model="showRevoked" type="checkbox" class="accent-[var(--color-accent-fill)]" />Show revoked and expired</label>
        <span v-if="!showRevoked && hiddenKeys" class="muted">{{ hiddenKeys }} hidden</span>
      </div>
      <EmptyState v-if="keys && !shownKeys.length" icon="key" title="No active group keys." />
      <Paged v-else v-slot="{ items }" :items="shownKeys" label="group keys" :reset="String(showRevoked)">
      <div class="overflow-x-auto border-t border-[var(--color-border)]">
        <table class="tbl">
          <thead><tr><th>Key</th><th>Group</th><th>Created</th><th>Expires</th><th>Status</th><th></th></tr></thead>
          <tbody>
            <tr v-for="k in items" :key="k.id" :data-group-key="k.id">
              <td class="font-mono text-xs">{{ k.id }}</td>
              <td>{{ k.group }}</td>
              <td class="whitespace-nowrap muted">{{ k.created ? formatWhen(k.created * 1000) : '' }}</td>
              <td class="whitespace-nowrap">{{ formatWhen(k.expires * 1000) }}</td>
              <td><StatusDot :status="keyState(k)" :label="keyLabel(k)" /></td>
              <td class="r"><button v-if="keyState(k) === 'up'" class="btn btn-sm btn-danger" @click="confirming = k">Revoke</button></td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>

    <Modal :open="making === 'code'" title="New enrollment code" @update:open="(v) => !v && (making = '')">
      <form id="new-code" class="space-y-3" @submit.prevent="newCode">
        <label class="field">Group
          <input ref="codeInput" v-model="codeGroup" required autofocus class="input" placeholder="servers" aria-label="Group for the enrollment code" />
        </label>
        <p v-if="formError" class="notice notice-error" role="alert" data-testid="form-error"><Icon name="warn" />{{ formError }}</p>
      </form>
      <template #footer>
        <button type="button" class="btn" @click="making = ''">Cancel</button>
        <button type="submit" form="new-code" class="btn btn-primary" :disabled="busy">Make the code</button>
      </template>
    </Modal>

    <Modal :open="making === 'key'" title="New group key" @update:open="(v) => !v && (making = '')">
      <form id="new-key" class="space-y-3" @submit.prevent="newKey">
        <label class="field">Group
          <input ref="keyInput" v-model="keyForm.group" required autofocus class="input" placeholder="checks" aria-label="Group for the key" />
        </label>
        <div class="field">Lifetime
          <div class="flex flex-wrap gap-2">
            <div class="seg" role="group" aria-label="Key lifetime presets">
              <button v-for="l in lifetimes" :key="l.key" type="button" :aria-pressed="keyForm.expires_in === l.key" @click="keyForm.expires_in = l.key">{{ l.label }}</button>
            </div>
            <input v-model="keyForm.expires_in" required class="input w-20" aria-label="Key lifetime" title="A duration such as 720h" />
          </div>
        </div>
        <p v-if="formError" class="notice notice-error" role="alert" data-testid="form-error"><Icon name="warn" />{{ formError }}</p>
      </form>
      <template #footer>
        <button type="button" class="btn" @click="making = ''">Cancel</button>
        <button type="submit" form="new-key" class="btn btn-primary" :disabled="busy">Make the key</button>
      </template>
    </Modal>

    <Modal :open="!!code" :title="code?.title ?? ''" persistent wide @update:open="(v) => !v && (code = null)">
      <div v-if="code" class="space-y-3">
        <SecretReveal :label="code.label" :value="code.value" :dismissable="false" hint="Run the command on the host within 10 minutes. The code then turns into a push token for that host only." />
        <label class="field max-w-xs">Host name at the collector
          <input v-model="sourceName" class="input" placeholder="the host's hostname" aria-label="Host name for the command" />
        </label>
        <SettingsCopyBlock label="On the host" :text="enrollCommand" />
      </div>
      <template #footer>
        <button type="button" class="btn btn-primary" @click="code = null">Done</button>
      </template>
    </Modal>

    <Modal :open="!!madeKey" :title="madeKey?.title ?? ''" persistent wide @update:open="(v) => !v && (madeKey = null)">
      <div v-if="madeKey" class="space-y-3">
        <SecretReveal :label="madeKey.label" :value="madeKey.value" :dismissable="false" hint="Put it in the host image or launch template. Each host that boots with it gets a push token for its own source." />
        <SettingsCopyBlock label="At boot, on each host" :text="keyCommand" />
      </div>
      <template #footer>
        <button type="button" class="btn btn-primary" @click="madeKey = null">Done</button>
      </template>
    </Modal>

    <SettingsConfirm :open="!!confirming" :title="`Revoke group key ${confirming?.id ?? ''}?`" @update:open="(v) => !v && (confirming = null)" @confirm="revoke">
      <p>No new host can enroll with it. Hosts that already enrolled keep their own push tokens; revoke those under Tokens.</p>
    </SettingsConfirm>
  </div>
</template>

<script setup>
import { ref, computed, watch, onUnmounted } from 'vue'
import { api } from '../api.js'
import { stored } from '../lib/ui.js'
import Modal from './Modal.vue'
import Icon from './Icon.vue'
import SettingsCopyBlock from './SettingsCopyBlock.vue'

// Admins: put the agent on a Mac in one paste. A fresh one-time code goes into a command that fetches the
// collector's own installer (/api/v1/agent/install-macos.sh), which downloads the Mac agent for the chip,
// checks its SHA-256 and runs install-macos.sh. The dialog then watches the fleet until the Mac reports.
const props = defineProps({ open: Boolean })
const emit = defineEmits(['update:open'])
const origin = window.location.origin
const group = stored('watchtower.mac-group', 'machines')
const source = ref('')
const offered = ref(null) // null while checking, then true or false
const made = ref(null) // { code, expires, group, before: Set of sources }
const error = ref('')
const arrived = ref('')
const now = ref(Date.now())
let timer = null

async function check() {
  try {
    const rel = await api('/api/v1/agent/release')
    offered.value = Object.keys(rel.files ?? {}).some((p) => p.startsWith('darwin_'))
  } catch {
    offered.value = false
  }
}
watch(() => props.open, (open) => {
  if (open) {
    made.value = null
    arrived.value = ''
    error.value = ''
    check()
  } else stop()
}, { immediate: true })

const fleetSources = async () => {
  const f = await api('/api/v1/fleet')
  return new Set([...(f.sources ?? []), ...(f.retired ?? [])].map((s) => s.source))
}
async function make() {
  error.value = ''
  try {
    const before = await fleetSources()
    const r = await api('/api/v1/admin/enrollment-codes', { method: 'POST', body: { group: group.value.trim() } })
    made.value = { code: r.code, expires: Date.now() + r.expires_in_seconds * 1000, group: group.value.trim(), before }
    arrived.value = ''
    stop()
    timer = setInterval(tick, 3000)
  } catch (e) {
    error.value = e.message
  }
}
async function tick() {
  now.value = Date.now()
  if (!made.value) return
  try {
    const f = await api('/api/v1/fleet')
    const fresh = (f.sources ?? []).find((s) => !made.value.before.has(s.source) && s.group === made.value.group)
    if (fresh) {
      arrived.value = fresh.source
      stop()
    }
  } catch {
    /* keep watching */
  }
}
function stop() {
  clearInterval(timer)
  timer = null
}
onUnmounted(stop)

const left = computed(() => (made.value ? Math.max(0, Math.round((made.value.expires - now.value) / 1000)) : 0))
const leftText = computed(() => `${Math.floor(left.value / 60)}:${String(left.value % 60).padStart(2, '0')}`)
const command = computed(() => {
  if (!made.value) return ''
  const name = source.value.trim().toLowerCase()
  const env = `WATCHTOWER_CODE=${made.value.code}` + (name ? ` WATCHTOWER_SOURCE=${name}` : '')
  return `curl -fsSL ${origin}/api/v1/agent/install-macos.sh -o /tmp/watchtower-install.sh && sudo ${env} sh /tmp/watchtower-install.sh`
})
const validName = computed(() => !source.value.trim() || /^[a-z0-9][a-z0-9._-]{0,63}$/i.test(source.value.trim()))
</script>

<template>
  <Modal :open="open" title="Enroll a Mac" @update:open="(v) => emit('update:open', v)">
    <div class="space-y-4 text-sm" data-testid="enroll-mac">
      <p v-if="offered === false" class="notice notice-error" role="alert">
        <Icon name="warn" />This collector's release has no Mac agent. Install DevOpsWatchtower v0.26.0 or later on the collector to enroll Macs.
      </p>
      <template v-else>
        <p class="muted">The Mac reports CPU, memory, disks, network, battery and sleep every 10 seconds, and no process names. It runs as a hidden background user, on macOS 13 or later.</p>
        <form v-if="!made" class="space-y-3" @submit.prevent="make">
          <div class="flex flex-wrap gap-3">
            <label class="field min-w-[8rem] flex-1">Group
              <input v-model="group" required pattern="[a-z0-9][a-z0-9._-]*" class="input" aria-label="Group for the Mac" />
            </label>
            <label class="field min-w-[10rem] flex-1">Name at the collector
              <input v-model="source" class="input" placeholder="its local host name" aria-label="Name for the Mac" :aria-invalid="!validName" />
            </label>
          </div>
          <p v-if="error" class="notice notice-error" role="alert"><Icon name="warn" />{{ error }}</p>
          <button type="submit" class="btn btn-primary" :disabled="offered === null || !validName"><Icon name="laptop" />Make the install command</button>
        </form>
        <template v-else>
          <SettingsCopyBlock label="In Terminal on the Mac (it asks for the Mac's password)" :text="command" />
          <p v-if="arrived" class="notice" role="status" data-testid="mac-arrived">
            <Icon name="check" /><span><RouterLink :to="`/hosts/${arrived}`" class="link font-medium">{{ arrived }}</RouterLink> is reporting in {{ made.group }}.</span>
          </p>
          <p v-else-if="left" class="flex items-center gap-2 muted" role="status">
            <span class="inline-block h-2 w-2 animate-pulse rounded-full bg-[var(--color-accent-fill)]" />
            Waiting for the Mac. The code works once, for {{ leftText }} more.
          </p>
          <p v-else class="notice notice-error" role="alert">
            <Icon name="warn" />The code expired before a Mac used it. <button class="link" @click="made = null">Make a new one</button>
          </p>
        </template>
      </template>
    </div>
  </Modal>
</template>

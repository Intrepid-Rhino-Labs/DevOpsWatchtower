<script setup>
import { ref, inject, computed, onMounted, onBeforeUnmount } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Modal from './Modal.vue'

// The organization you are working in, and a menu to switch to another of yours or make a new one. Shown
// when the collector has organizations turned on. A switch reloads the dashboard, since everything on it
// belongs to the organization.
defineProps({ collapsed: Boolean })
const me = inject('me')
const open = ref(false)
const orgs = ref([])
const making = ref(false)
const name = ref('')
const error = ref('')

const current = computed(() => me.value?.org)
const root = ref(null)
const away = (e) => {
  if (open.value && root.value && !root.value.contains(e.target)) open.value = false
}
const esc = (e) => {
  if (e.key === 'Escape') open.value = false
}
onMounted(() => {
  document.addEventListener('click', away)
  document.addEventListener('keydown', esc)
})
onBeforeUnmount(() => {
  document.removeEventListener('click', away)
  document.removeEventListener('keydown', esc)
})

async function toggle() {
  open.value = !open.value
  if (open.value) orgs.value = (await api('/api/v1/orgs')).orgs ?? []
}

// With addresses, each organization is at its own: switching is going there.
async function switchTo(o) {
  if (o.id === current.value?.id) return (open.value = false)
  if (o.url) return window.location.assign(o.url + '/')
  await api('/api/v1/orgs/switch', { method: 'POST', body: { id: o.id } })
  window.location.assign('/')
}

async function create() {
  error.value = ''
  try {
    const r = await api('/api/v1/orgs', { method: 'POST', body: { name: name.value } })
    window.location.assign(r.url ? r.url + '/' : '/')
  } catch (e) {
    error.value = e.message
  }
}
</script>

<template>
  <div v-if="me?.multi_org" ref="root" class="relative" data-testid="org-switcher">
    <button class="btn w-full font-normal" :class="collapsed ? 'btn-icon' : '!justify-start'" :aria-expanded="open" aria-haspopup="menu"
      :aria-label="`Organization: ${current?.name}. Switch organization`" :title="current?.name" @click="toggle">
      <Icon name="org" class="muted" />
      <template v-if="!collapsed"><span class="flex-1 truncate text-left" data-testid="org-name">{{ current?.name }}</span><Icon name="down" class="muted" /></template>
    </button>
    <div v-if="open" class="pop absolute left-0 z-30 mt-1 w-64 rounded-lg border border-[var(--color-border)] bg-[var(--color-surface)] p-1 shadow-lg" role="menu">
      <p class="px-2.5 pb-1 pt-1.5 text-[11px] font-medium uppercase tracking-wide muted">Your organizations</p>
      <button v-for="o in orgs" :key="o.id" role="menuitem" class="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-sm hover:bg-[var(--color-surface-2)]"
        :data-org="o.name" @click="switchTo(o)">
        <span class="min-w-0 flex-1 truncate">{{ o.name }}</span>
        <span class="text-[11px] muted">{{ o.role }}</span>
        <Icon v-if="o.id === current?.id" name="check" class="text-[var(--color-accent)]" />
      </button>
      <div class="my-1 border-t border-[var(--color-border)]" />
      <button role="menuitem" class="flex w-full items-center gap-2 rounded-md px-2.5 py-2 text-left text-sm hover:bg-[var(--color-surface-2)]" @click="open = false; making = true">
        <Icon name="plus" class="muted" />New organization
      </button>
    </div>
    <Modal v-model:open="making" title="New organization">
      <form id="new-org" class="space-y-3" @submit.prevent="create">
        <label class="field">Name
          <input v-model="name" required maxlength="80" class="input" aria-label="Organization name" placeholder="Acme" />
        </label>
        <p class="text-xs muted">It starts empty, with you as its admin. Its hosts, tokens, alarms and people are its own; nobody in your other organizations sees them.</p>
        <p v-if="error" class="notice notice-error" role="alert"><Icon name="warn" />{{ error }}</p>
      </form>
      <template #footer>
        <button class="btn" @click="making = false">Cancel</button>
        <button type="submit" form="new-org" class="btn btn-primary">Make it</button>
      </template>
    </Modal>
  </div>
</template>

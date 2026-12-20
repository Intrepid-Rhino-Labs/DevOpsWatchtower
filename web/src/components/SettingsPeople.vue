<script setup>
import { ref, computed, onMounted, inject } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import EmptyState from './EmptyState.vue'
import SettingsConfirm from './SettingsConfirm.vue'

// Admins: who has an account, and inviting someone new.
const people = ref(null)
const invite = ref({ email: '', role: 'viewer' })
const notice = ref('')
const error = ref(false)
const q = ref('')

async function load() {
  people.value = (await api('/api/v1/admin/people')).people ?? []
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

const shown = computed(() => (people.value ?? []).filter((p) => !q.value || p.email.toLowerCase().includes(q.value.toLowerCase())))
const admins = computed(() => (people.value ?? []).filter((p) => p.role === 'admin').length)

const me = inject('me')
const removing = ref(null)
const path = (p) => `/api/v1/admin/people/${encodeURIComponent(p.email)}`
const setRole = (p, role) => run(async () => {
  await api(path(p), { method: 'PUT', body: { role } })
  notice.value = `${p.email} is now ${role === 'admin' ? 'an admin' : 'a viewer'}.`
  await load()
})
const remove = () => run(async () => {
  const p = removing.value
  removing.value = null
  await api(path(p), { method: 'DELETE' })
  notice.value = `${p.email} is out of this organization.`
  await load()
})

const sendInvite = () => run(async () => {
  notice.value = (await api('/api/v1/admin/invites', { method: 'POST', body: invite.value })).status
  invite.value.email = ''
  await load()
})
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:people:invite-someone" title="Invite someone" :level="3">
      <template #lead><Icon name="mail" class="muted" /></template>
      <form class="flex flex-wrap items-end gap-3 px-4 py-3" @submit.prevent="sendInvite">
        <label class="field min-w-[14rem] flex-1">Email
          <input v-model="invite.email" type="email" required placeholder="name@example.com" class="input" aria-label="Email to invite" />
        </label>
        <label class="field">Role
          <select v-model="invite.role" class="select" aria-label="Role">
            <option value="viewer">viewer</option><option value="admin">admin</option>
          </select>
        </label>
        <button type="submit" class="btn btn-primary">Send invite</button>
      </form>
      <p class="border-t border-[var(--color-border)] px-4 py-2 text-xs muted">The invite is a one-time link by email. It makes the account when it is first used; after that they sign in with a passkey or an emailed link. Viewers see everything; admins can also silence, extend, invite and make tokens.</p>
    </Section>

    <Section id="settings:people:people" title="People" :reveal="!!q.trim()" :level="3">
      <template #lead><Icon name="users" class="muted" /></template>
      <template #head>
        <span v-if="people" class="text-xs muted">{{ people.length }} accounts, {{ admins }} admin{{ admins === 1 ? '' : 's' }}</span>
        <input v-model="q" type="search" class="input ml-auto h-8 w-full sm:w-56" placeholder="Filter by email" aria-label="Filter people" />
      </template>
      <EmptyState v-if="people && !shown.length" icon="users" :title="q ? 'Nobody matches.' : 'Nobody yet.'" />
      <Paged v-else v-slot="{ items }" :items="shown" :size="20" label="people" :reset="q">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead><tr><th>Email</th><th>Role</th><th class="r max-sm:hidden">Passkeys</th><th class="w-0"><span class="sr-only">Actions</span></th></tr></thead>
          <tbody>
            <tr v-for="p in items" :key="p.email" :data-person="p.email">
              <td class="max-w-[16rem] truncate font-medium max-sm:max-w-[9rem]" :title="p.email">{{ p.email }}</td>
              <td>
                <select v-if="p.email !== me?.email" class="select h-8" :value="p.role" :aria-label="`Role of ${p.email}`" @change="setRole(p, $event.target.value)">
                  <option value="viewer">viewer</option><option value="admin">admin</option>
                </select>
                <span v-else class="badge" :class="p.role === 'admin' ? '!border-[var(--color-accent-fill)] !text-[var(--color-accent)]' : ''">{{ p.role }}</span>
              </td>
              <td class="r num max-sm:hidden">
                <span v-if="p.passkeys">{{ p.passkeys }}</span>
                <span v-else class="muted" title="Signs in with emailed links only">none</span>
              </td>
              <td class="r">
                <button v-if="p.email !== me?.email" class="btn btn-ghost btn-sm btn-icon" :aria-label="`Remove ${p.email}`" title="Remove" @click="removing = p"><Icon name="x" /></button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
    </Section>
    <SettingsConfirm :open="!!removing" :title="`Remove ${removing?.email}?`" action="Remove" @update:open="removing = null" @confirm="remove">
      <p>They lose access to this organization and are signed out of it. Their account and any other organizations they belong to stay.</p>
    </SettingsConfirm>
  </div>
</template>

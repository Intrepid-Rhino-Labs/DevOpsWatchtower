<script setup>
import { ref, inject, computed, onMounted } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import SettingsConfirm from './SettingsConfirm.vue'

// The organization you are working in: its name, the others you belong to, a new one, and deleting it.
const me = inject('me')
const isAdmin = computed(() => me.value?.role === 'admin')
const org = computed(() => me.value?.org ?? {})
const orgs = ref([])
const name = ref(org.value.name ?? '')
// With addresses, an organization but the home one is at <handle>.<domain>; its admins can change the handle.
const address = computed(() => (me.value?.hosts && org.value.url ? new URL(org.value.url) : null))
const handle = ref(address.value && !org.value.home ? address.value.hostname.split('.')[0] : '')
const domain = computed(() => (address.value ? address.value.hostname.split('.').slice(org.value.home ? 0 : 1).join('.') : ''))
const newName = ref('')
const notice = ref('')
const error = ref(false)
const deleting = ref(false)
const confirmName = ref('')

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
onMounted(() => run(async () => {
  orgs.value = (await api('/api/v1/orgs')).orgs ?? []
}))

const rename = () => run(async () => {
  const r = await api('/api/v1/admin/org', { method: 'PUT', body: { name: name.value, handle: org.value.home ? '' : handle.value } })
  if (r.url && new URL(r.url).host !== window.location.host) return window.location.assign(r.url + '/settings/organization')
  me.value = await api('/api/v1/me')
  notice.value = 'Saved.'
})
const switchTo = (o) => run(async () => {
  if (o.url) return window.location.assign(o.url + '/')
  await api('/api/v1/orgs/switch', { method: 'POST', body: { id: o.id } })
  window.location.assign('/')
})
const create = () => run(async () => {
  const r = await api('/api/v1/orgs', { method: 'POST', body: { name: newName.value } })
  window.location.assign(r.url ? r.url + '/' : '/')
})
const remove = () => run(async () => {
  const r = await api('/api/v1/admin/org', { method: 'DELETE', body: { confirm: confirmName.value } })
  if (r.url) return window.location.assign(r.url + '/')
  window.location.assign(r.now ? '/' : '/signin')
})
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>

    <Section id="settings:organization:this-organization" title="This organization" :level="3">
      <template #lead><Icon name="org" class="muted" /></template>
      <template #head>
        <span v-if="org.home" class="badge">home</span>
      </template>
      <form v-if="isAdmin" class="flex flex-wrap items-end gap-3 px-4 py-3" @submit.prevent="rename">
        <label class="field min-w-[14rem] flex-1">Name
          <input v-model="name" required maxlength="80" class="input" aria-label="Organization name" />
        </label>
        <label v-if="address && !org.home" class="field min-w-[14rem] flex-1">Address
          <span class="flex items-center gap-1"><input v-model="handle" required pattern="[a-z0-9][a-z0-9-]{1,38}[a-z0-9]" class="input min-w-0 flex-1" aria-label="Organization address" /><span class="text-xs muted">.{{ domain }}</span></span>
        </label>
        <button type="submit" class="btn" :disabled="name === org.name && (!address || org.home || handle === address.hostname.split('.')[0])">Save</button>
      </form>
      <p v-else class="px-4 py-3 text-sm" data-testid="org-current">{{ org.name }}</p>
      <p class="border-t border-[var(--color-border)] px-4 py-2 text-xs muted">
        Its hosts, tokens, alarms, deployments and people are its own: nobody in another organization sees them, and its tokens push here only.
        <template v-if="address"> Its people sign in at <a :href="org.url" class="link">{{ address.host }}</a>, and its status page is <a :href="org.url + '/status'" class="link">{{ address.host }}/status</a>.</template>
        <template v-if="org.home"> The home organization is the collector's own; its alarm rules come from the collector's rules file.</template>
      </p>
    </Section>

    <Section id="settings:organization:your-organizations" title="Your organizations" :level="3" v-if="me?.multi_org">
      <template #lead><Icon name="users" class="muted" /></template>
      <Paged v-slot="{ items }" :items="orgs" label="organizations">
      <ul class="divide-y divide-[var(--color-border)]">
        <li v-for="o in items" :key="o.id" class="flex items-center gap-3 px-4 py-2.5" :data-org="o.name">
          <span class="min-w-0 flex-1 truncate font-medium">{{ o.name }}</span>
          <span class="badge">{{ o.role }}</span>
          <span v-if="o.id === org.id" class="text-xs muted">working here</span>
          <button v-else class="btn btn-sm" @click="switchTo(o)">{{ o.url ? 'Go there' : 'Switch' }}</button>
        </li>
      </ul>
      </Paged>
      <form class="flex flex-wrap items-end gap-3 border-t border-[var(--color-border)] px-4 py-3" @submit.prevent="create">
        <label class="field min-w-[14rem] flex-1">New organization
          <input v-model="newName" required maxlength="80" class="input" placeholder="Acme" aria-label="New organization name" />
        </label>
        <button type="submit" class="btn btn-primary">Make it</button>
      </form>
    </Section>

    <Section id="settings:organization:delete-this-organization" title="Delete this organization" :level="3" v-if="me?.multi_org && isAdmin && !org.home" class="!border-[var(--color-critical)]">
      <template #lead><Icon name="warn" class="text-[var(--color-critical)]" /></template>
      <div class="space-y-3 px-4 py-3 text-sm">
        <p>Deletes its hosts' and apps' numbers, its tokens, alarms, deployments, events and audit log, and takes everyone out of it. Its agents' tokens stop working. This cannot be undone.</p>
        <button class="btn !border-[var(--color-critical)] !text-[var(--color-critical)]" @click="deleting = true">Delete {{ org.name }}</button>
      </div>
    </Section>
    <SettingsConfirm v-model:open="deleting" :title="`Delete ${org.name}?`" action="Delete for good" @confirm="remove">
      <p>Type its name to confirm.</p>
      <input v-model="confirmName" class="input w-full" :placeholder="org.name" aria-label="Organization name to confirm" />
    </SettingsConfirm>
  </div>
</template>

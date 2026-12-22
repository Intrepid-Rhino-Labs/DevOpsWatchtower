<script setup>
import { computed, inject, watch } from 'vue'
import { useRouter } from 'vue-router'
import Icon from '../components/Icon.vue'
import PageHeader from '../components/PageHeader.vue'
import SettingsProfile from '../components/SettingsProfile.vue'
import SettingsPeople from '../components/SettingsPeople.vue'
import SettingsEnrollment from '../components/SettingsEnrollment.vue'
import SettingsTokens from '../components/SettingsTokens.vue'
import SettingsHooks from '../components/SettingsHooks.vue'
import SettingsAudit from '../components/SettingsAudit.vue'
import SettingsOrganization from '../components/SettingsOrganization.vue'
import SettingsRules from '../components/SettingsRules.vue'
import SettingsStatus from '../components/SettingsStatus.vue'
import { build } from '../lib/brand.js'

// Settings, one section at a time at /settings/<section>. Everyone has Profile; the rest are for admins,
// and a viewer who follows a link to one lands on Profile.
const props = defineProps({ section: { type: String, default: 'profile' } })
const me = inject('me')
const router = useRouter()
const isAdmin = computed(() => me.value?.role === 'admin')

const all = [
  { key: 'profile', label: 'Profile', icon: 'user', sub: 'Your passkeys, the email you get, and the theme.', component: SettingsProfile },
  { key: 'organization', label: 'Organization', icon: 'org', sub: 'Its name, your other organizations, and making a new one.', component: SettingsOrganization },
  { key: 'people', label: 'People', icon: 'users', sub: 'Who can sign in, and inviting someone new.', admin: true, component: SettingsPeople },
  { key: 'enrollment', label: 'Enrollment', icon: 'server', sub: 'Bring hosts in with a one-time code or a group key.', admin: true, component: SettingsEnrollment },
  { key: 'tokens', label: 'Tokens', icon: 'key', sub: 'Push, deploy and minter tokens for machines.', admin: true, component: SettingsTokens },
  { key: 'hooks', label: 'Deploy hooks', icon: 'deploy', sub: 'URLs a deploy calls first, so a service can warn its users before it restarts.', admin: true, component: SettingsHooks },
  { key: 'status', label: 'Status page', icon: 'external', sub: 'The public page: its components, incidents, planned maintenance and subscribers.', admin: true, component: SettingsStatus },
  { key: 'rules', label: 'Rules', icon: 'code', sub: 'Alarm rules and uptime checks for this organization.', admin: true, tenant: true, component: SettingsRules },
  { key: 'audit', label: 'Audit log', icon: 'log', sub: 'Who did what, newest first.', admin: true, component: SettingsAudit },
]
// Rules are edited here only in an organization other than the home one, whose rules are the collector's file.
const sections = computed(() => all.filter((s) => (!s.admin || isAdmin.value) && (!s.tenant || (me.value?.multi_org && !me.value?.org?.home))))
const current = computed(() => sections.value.find((s) => s.key === props.section) ?? sections.value[0])

watch(
  () => [props.section, isAdmin.value],
  () => {
    if (me.value && current.value.key !== props.section) router.replace(`/settings/${current.value.key}`)
  },
  { immediate: true },
)
</script>

<template>
  <section>
    <PageHeader title="Settings" />
    <div class="flex flex-col gap-5 md:flex-row md:items-start">
      <nav class="md:sticky md:top-5 md:w-48 md:shrink-0" aria-label="Settings sections">
        <!-- Phone: a row that scrolls sideways inside itself. Desktop: a list. -->
        <div class="seg flex max-w-full overflow-x-auto md:hidden">
          <RouterLink v-for="s in sections" :key="s.key" :to="`/settings/${s.key}`" :aria-current="s.key === current.key ? 'page' : undefined"><Icon :name="s.icon" />{{ s.label }}</RouterLink>
        </div>
        <ul class="hidden flex-col gap-0.5 md:flex">
          <li v-for="s in sections" :key="s.key">
            <RouterLink :to="`/settings/${s.key}`" :aria-current="s.key === current.key ? 'page' : undefined"
              class="flex h-9 items-center gap-2.5 rounded-md px-2.5 text-[var(--color-text-2)] hover:bg-[var(--color-surface-2)]"
              :class="s.key === current.key ? '!bg-[var(--color-surface)] font-medium !text-[var(--color-text)] shadow-[0_0_0_1px_var(--color-border)]' : ''">
              <Icon :name="s.icon" :class="s.key === current.key ? 'text-[var(--color-accent)]' : ''" />{{ s.label }}
            </RouterLink>
          </li>
          <li v-if="!isAdmin" class="px-2.5 pt-2 text-xs muted">People, enrollment, tokens and the audit log are for admins.</li>
        </ul>
      </nav>
      <div class="min-w-0 max-w-3xl flex-1">
        <div class="mb-4">
          <h2 class="text-base font-semibold">{{ current.label }}</h2>
          <p class="text-sm muted">{{ current.sub }}</p>
        </div>
        <component :is="current.component" :key="current.key" />
        <p v-if="build" class="mt-10 text-xs muted" data-testid="build-settings">Running DevOpsWatchtower <span class="num">{{ build }}</span></p>
      </div>
    </div>
  </section>
</template>

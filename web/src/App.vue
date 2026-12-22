<script setup>
import { ref, provide, watch, computed } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api } from './api.js'
import Icon from './components/Icon.vue'
import Brand from './components/Brand.vue'
import CommandPalette from './components/CommandPalette.vue'
import ShortcutHelp from './components/ShortcutHelp.vue'
import OrgSwitcher from './components/OrgSwitcher.vue'
import { loadBrand, brand, fullName, build } from './lib/brand.js'
import { theme, cycleTheme, useMedia, usePoll, stored } from './lib/ui.js'
import { paletteOpen, helpOpen, counts, refreshCounts } from './lib/shell.js'
import { addShortcuts, isMac } from './lib/keys.js'

const route = useRoute()
const router = useRouter()
const me = ref(null)
const checked = ref(false)
provide('me', me)

loadBrand()

async function load() {
  try {
    me.value = await api('/api/v1/me')
  } catch {
    me.value = null
  }
  checked.value = true
}

watch(
  () => route.fullPath,
  async () => {
    if (!checked.value || !me.value) await load()
    if (!me.value && !route.meta.public) router.replace('/signin')
  },
  { immediate: true },
)

async function signOut() {
  await api('/api/v1/auth/signout', { method: 'POST' })
  me.value = null
  router.replace('/signin')
}

const wide = useMedia('(min-width: 768px)')
const collapsed = stored('watchtower.rail-collapsed', false)
const shell = computed(() => me.value && !route.meta.public)

usePoll(() => (shell.value ? refreshCounts() : null), 15000)
watch(shell, (on) => on && refreshCounts())

const nav = computed(() => [
  { to: '/', label: 'Fleet', icon: 'fleet', match: (p) => p === '/' || p.startsWith('/hosts'), count: counts.value.down, tone: 'critical', countLabel: 'down' },
  { to: '/alarms', label: 'Alarms', icon: 'bell', count: counts.value.firing, tone: 'critical', countLabel: 'firing' },
  { to: '/deployments', label: 'Deployments', icon: 'deploy', count: counts.value.running, tone: 'warning', countLabel: 'running' },
  { to: '/settings/profile', label: 'Settings', icon: 'settings', match: (p) => p.startsWith('/settings') },
])
const isActive = (n) => (n.match ? n.match(route.path) : route.path.startsWith(n.to))

const themeIcon = computed(() => ({ system: 'system', light: 'sun', dark: 'moon' })[theme.value])
const themeLabel = computed(() => ({ system: 'System theme', light: 'Light theme', dark: 'Dark theme' })[theme.value])

addShortcuts([
  { keys: 'mod+k', label: 'Search hosts, pages and actions', run: () => (paletteOpen.value = !paletteOpen.value) },
  { keys: '/', label: 'Search', run: () => (paletteOpen.value = true) },
  { keys: '?', label: 'Keyboard shortcuts', run: () => (helpOpen.value = true) },
  { keys: 'g f', label: 'Fleet', group: 'Go to', run: () => router.push('/') },
  { keys: 'g a', label: 'Alarms', group: 'Go to', run: () => router.push('/alarms') },
  { keys: 'g d', label: 'Deployments', group: 'Go to', run: () => router.push('/deployments') },
  { keys: 'g s', label: 'Settings', group: 'Go to', run: () => router.push('/settings/profile') },
])
</script>

<template>
  <div v-if="shell" class="min-h-screen md:flex">
    <!-- Desktop: a left rail that collapses to icons. -->
    <aside v-if="wide" class="sticky top-0 flex h-screen shrink-0 flex-col border-r border-[var(--color-border)] bg-[var(--color-surface)] transition-[width]"
      :class="collapsed ? 'w-14' : 'w-56'">
      <div class="flex items-center gap-2 py-3" :class="collapsed ? 'justify-center px-1' : 'px-3'">
        <Brand v-if="collapsed" variant="mark" :height="32" to="/" />
        <Brand v-else variant="wordmark" :height="28" to="/" />
        <button v-if="!collapsed" class="btn btn-ghost btn-icon btn-sm ml-auto muted" aria-label="Collapse the sidebar" title="Collapse" @click="collapsed = true">
          <Icon name="panel" />
        </button>
      </div>
      <div v-if="me.multi_org" class="px-2 pb-2">
        <OrgSwitcher :collapsed="collapsed" />
      </div>
      <div class="px-2 pb-2">
        <button class="btn w-full muted" :class="collapsed ? 'btn-icon' : '!justify-start'" :aria-label="collapsed ? 'Search' : undefined" title="Search" @click="paletteOpen = true">
          <Icon name="search" />
          <template v-if="!collapsed"><span class="flex-1 text-left font-normal">Search</span><span class="kbd">{{ isMac ? '⌘' : 'Ctrl' }} K</span></template>
        </button>
      </div>
      <nav class="flex flex-col gap-0.5 px-2" aria-label="Main">
        <RouterLink v-for="n in nav" :key="n.to" :to="n.to" :title="collapsed ? n.label : undefined"
          class="relative flex h-9 items-center gap-2.5 rounded-md px-2.5 text-[var(--color-text-2)] hover:bg-[var(--color-surface-2)]"
          :class="isActive(n) ? '!bg-[var(--color-accent-wash)] font-medium !text-[var(--color-text)]' : ''" :aria-current="isActive(n) ? 'page' : undefined">
          <Icon :name="n.icon" :size="18" :class="isActive(n) ? 'text-[var(--color-accent)]' : ''" />
          <span :class="collapsed ? 'sr-only' : 'flex-1'">{{ n.label }}</span>
          <span v-if="n.count" class="num rounded-full px-1.5 text-[11px] font-semibold leading-[18px]"
            :class="collapsed ? 'absolute right-0.5 top-0.5' : ''" :style="{ background: `var(--color-${n.tone})`, color: n.tone === 'warning' ? '#0b0b0b' : '#fff' }"
            :title="`${n.count} ${n.countLabel}`"><span class="sr-only">, </span>{{ n.count }}<span class="sr-only"> {{ n.countLabel }}</span></span>
        </RouterLink>
      </nav>
      <div class="mt-auto space-y-1 border-t border-[var(--color-border)] p-2">
        <button v-if="collapsed" class="btn btn-ghost btn-icon w-full muted" aria-label="Expand the sidebar" title="Expand" @click="collapsed = false"><Icon name="panel" /></button>
        <button class="btn btn-ghost w-full font-normal muted" :class="collapsed ? 'btn-icon' : '!justify-start'" :title="themeLabel" :aria-label="themeLabel" @click="cycleTheme">
          <Icon :name="themeIcon" /><span v-if="!collapsed">{{ themeLabel }}</span>
        </button>
        <div class="flex items-center gap-2 px-1.5 pt-1">
          <span class="grid h-7 w-7 shrink-0 place-items-center rounded-full bg-[var(--color-surface-3)] text-xs font-semibold uppercase" aria-hidden="true">{{ me.email[0] }}</span>
          <div :class="collapsed ? 'sr-only' : 'min-w-0 flex-1'">
            <div class="truncate text-xs" data-testid="me" :title="me.email">{{ me.email }}</div>
            <div class="text-[11px] muted">{{ me.role }}</div>
          </div>
        </div>
        <button class="btn btn-ghost w-full font-normal muted" :class="collapsed ? 'btn-icon' : '!justify-start'" title="Sign out" :aria-label="collapsed ? 'Sign out' : undefined" @click="signOut">
          <Icon name="logout" /><span v-if="!collapsed">Sign out</span>
        </button>
        <p v-if="!collapsed" class="px-2.5 pt-1 text-xs muted">{{ fullName }}<template v-if="brand.custom"><br />Powered by DevOpsWatchtower</template><template v-if="build"><br /><span class="num" data-testid="build">{{ build }}</span></template></p>
      </div>
    </aside>

    <!-- Phone: a top bar, and tabs along the bottom. -->
    <header v-else class="sticky top-0 z-20 flex h-12 items-center gap-1 border-b border-[var(--color-border)] bg-[var(--color-surface)] px-3">
      <Brand variant="compact" :height="30" to="/" />
      <span class="sr-only" data-testid="me">{{ me.email }}</span>
      <button class="btn btn-ghost btn-icon ml-auto" aria-label="Search" @click="paletteOpen = true"><Icon name="search" :size="18" /></button>
      <button class="btn btn-ghost btn-icon" :aria-label="themeLabel" @click="cycleTheme"><Icon :name="themeIcon" :size="18" /></button>
      <button class="btn btn-ghost btn-icon" aria-label="Sign out" @click="signOut"><Icon name="logout" :size="18" /></button>
    </header>

    <main class="min-w-0 flex-1 px-4 pb-24 pt-5 md:px-6 md:pb-10 lg:px-8">
      <div class="mx-auto max-w-[1500px]">
        <RouterView v-if="checked" @signed-in="load" />
      </div>
    </main>

    <nav v-if="!wide" class="fixed inset-x-0 bottom-0 z-20 grid grid-cols-4 border-t border-[var(--color-border)] bg-[var(--color-surface)] pb-[env(safe-area-inset-bottom)]" aria-label="Main">
      <RouterLink v-for="n in nav" :key="n.to" :to="n.to" class="relative flex flex-col items-center gap-0.5 py-2 text-[11px]"
        :class="isActive(n) ? 'font-medium text-[var(--color-accent)]' : 'text-[var(--color-text-2)]'" :aria-current="isActive(n) ? 'page' : undefined">
        <Icon :name="n.icon" :size="20" />
        <span>{{ n.label }}</span>
        <span v-if="n.count" class="num absolute left-1/2 top-1 ml-2 rounded-full px-1 text-[10px] font-semibold leading-4"
          :style="{ background: `var(--color-${n.tone})`, color: n.tone === 'warning' ? '#0b0b0b' : '#fff' }"><span class="sr-only">, </span>{{ n.count }}<span class="sr-only"> {{ n.countLabel }}</span></span>
      </RouterLink>
    </nav>
  </div>
  <main v-else class="min-h-screen px-4">
    <RouterView v-if="checked && (me || route.meta.public)" @signed-in="load" />
  </main>
  <template v-if="shell">
    <CommandPalette @sign-out="signOut" />
    <ShortcutHelp />
  </template>
</template>

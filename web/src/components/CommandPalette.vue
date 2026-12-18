<script setup>
import { ref, computed, watch, nextTick, inject } from 'vue'
import { useRouter } from 'vue-router'
import Icon from './Icon.vue'
import StatusDot from './StatusDot.vue'
import { paletteOpen, helpOpen, sources, loadSources } from '../lib/shell.js'
import { cycleTheme } from '../lib/ui.js'

// Cmd/Ctrl+K: jump to a page or a host, or run an action, by typing part of its name.
const emit = defineEmits(['sign-out'])
const me = inject('me')
const router = useRouter()
const el = ref(null)
const input = ref(null)
const q = ref('')
const active = ref(0)

const isAdmin = computed(() => me.value?.role === 'admin')

const items = computed(() => {
  const pages = [
    { kind: 'Pages', label: 'Fleet', icon: 'fleet', to: '/' },
    { kind: 'Pages', label: 'Alarms', icon: 'bell', to: '/alarms' },
    { kind: 'Pages', label: 'Deployments', icon: 'deploy', to: '/deployments' },
    { kind: 'Pages', label: 'Settings', icon: 'settings', to: '/settings/profile' },
  ]
  const hosts = sources.value.flatMap((s) => [
    { kind: 'Hosts', label: s.name, hint: s.group || 'ungrouped', status: s.status, to: `/hosts/${encodeURIComponent(s.name)}` },
    { kind: 'Live', label: `${s.name} live`, hint: '1 s', icon: 'live', to: `/hosts/${encodeURIComponent(s.name)}/live` },
  ])
  const actions = [
    { kind: 'Actions', label: 'Switch theme', icon: 'sun', run: cycleTheme },
    { kind: 'Actions', label: 'Keyboard shortcuts', icon: 'keyboard', run: () => (helpOpen.value = true) },
    { kind: 'Actions', label: 'Email choices', icon: 'mail', to: '/settings/profile' },
    { kind: 'Actions', label: 'Add a passkey', icon: 'key', to: '/settings/profile' },
    ...(me.value?.multi_org ? [{ kind: 'Actions', label: 'Switch organization', hint: me.value.org?.name, icon: 'org', to: '/settings/organization' }] : []),
    ...(isAdmin.value
      ? [
          { kind: 'Actions', label: 'Silence an alarm', icon: 'mute', to: '/alarms?silence=1' },
          { kind: 'Actions', label: 'Invite someone', icon: 'users', to: '/settings/people' },
          { kind: 'Actions', label: 'Enroll a host', icon: 'server', to: '/settings/enrollment' },
          { kind: 'Actions', label: 'Enroll my Mac', icon: 'laptop', to: '/settings/enrollment?mac' },
          { kind: 'Actions', label: 'Make a token', icon: 'key', to: '/settings/tokens' },
          { kind: 'Actions', label: 'Audit log', icon: 'log', to: '/settings/audit' },
        ]
      : []),
    { kind: 'Actions', label: 'Sign out', icon: 'logout', run: () => emit('sign-out') },
  ]
  return [...pages, ...hosts, ...actions]
})

// score is a subsequence match: every typed letter in order, closer together and earlier scoring higher.
function score(label, query) {
  const l = label.toLowerCase()
  if (!query) return 1
  if (l.startsWith(query)) return 1000 - l.length
  const at = l.indexOf(query)
  if (at >= 0) return 500 - at
  let i = 0
  let gaps = 0
  for (const c of query) {
    const j = l.indexOf(c, i)
    if (j < 0) return 0
    gaps += j - i
    i = j + 1
  }
  return 100 - gaps
}

const results = computed(() => {
  const query = q.value.trim().toLowerCase()
  const scored = items.value.map((it) => ({ it, s: score(it.label, query) })).filter((x) => x.s > 0)
  // With nothing typed, hide the per-host live rows to keep the list short.
  const list = query ? scored.sort((a, b) => b.s - a.s).map((x) => x.it) : scored.map((x) => x.it).filter((it) => it.kind !== 'Live')
  return list.slice(0, 40)
})
const grouped = computed(() => {
  const out = []
  results.value.forEach((it, i) => {
    let g = out.find((x) => x.kind === it.kind)
    if (!g) out.push((g = { kind: it.kind, rows: [] }))
    g.rows.push({ ...it, i })
  })
  return out
})

watch(q, () => (active.value = 0))
watch(paletteOpen, async (open) => {
  if (open) {
    q.value = ''
    active.value = 0
    el.value?.showModal()
    loadSources()
    await nextTick()
    input.value?.focus()
  } else if (el.value?.open) el.value.close()
})

function choose(it) {
  paletteOpen.value = false
  if (!it) return
  if (it.run) it.run()
  else router.push(it.to)
}
function onKey(e) {
  if (e.key === 'ArrowDown') {
    e.preventDefault()
    active.value = Math.min(active.value + 1, results.value.length - 1)
  } else if (e.key === 'ArrowUp') {
    e.preventDefault()
    active.value = Math.max(active.value - 1, 0)
  } else if (e.key === 'Enter') {
    e.preventDefault()
    choose(results.value[active.value])
  }
  nextTick(() => el.value?.querySelector('[data-active="true"]')?.scrollIntoView({ block: 'nearest' }))
}
</script>

<template>
  <dialog ref="el" class="modal pop !mt-[12vh] !max-w-[min(36rem,calc(100vw-2rem))]" aria-label="Search"
    @close="paletteOpen = false" @click.self="paletteOpen = false">
    <div class="flex items-center gap-2 border-b border-[var(--color-border)] px-3">
      <Icon name="search" class="muted" />
      <input ref="input" v-model="q" class="h-12 flex-1 bg-transparent text-base outline-none" placeholder="Search hosts, pages and actions"
        aria-label="Search hosts, pages and actions" role="combobox" aria-expanded="true" aria-controls="palette-list" @keydown="onKey" />
      <span class="kbd">Esc</span>
    </div>
    <div id="palette-list" class="max-h-[50vh] overflow-y-auto p-1.5" role="listbox">
      <p v-if="!results.length" class="px-3 py-6 text-center text-sm muted">Nothing matches “{{ q }}”.</p>
      <div v-for="g in grouped" :key="g.kind" class="mb-1">
        <div class="eyebrow px-2.5 pb-1 pt-2">{{ g.kind }}</div>
        <button v-for="it in g.rows" :key="it.kind + it.label" role="option" :aria-selected="it.i === active" :data-active="it.i === active"
          class="flex w-full items-center gap-2.5 rounded-md px-2.5 py-2 text-left text-sm"
          :class="it.i === active ? 'bg-[var(--color-accent-wash)]' : ''" @mousemove="active = it.i" @click="choose(it)">
          <StatusDot v-if="it.status" :status="it.status" label="" />
          <Icon v-else :name="it.icon" class="muted" />
          <span class="flex-1 truncate">{{ it.label }}</span>
          <span v-if="it.hint" class="text-xs muted">{{ it.hint }}</span>
        </button>
      </div>
    </div>
    <div class="flex gap-3 border-t border-[var(--color-border)] px-3 py-2 text-xs muted">
      <span><span class="kbd">↑</span> <span class="kbd">↓</span> to move</span><span><span class="kbd">↵</span> to open</span>
    </div>
  </dialog>
</template>

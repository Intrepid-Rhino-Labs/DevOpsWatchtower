<script setup>
import { ref, computed, onMounted } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import Paged from './Paged.vue'
import EmptyState from './EmptyState.vue'
import { formatWhen, formatFull } from '../lib/format.js'

// Admins: who did what, newest first.
const audit = ref(null)
const error = ref('')
const q = ref('')
const action = ref('')

onMounted(async () => {
  try {
    audit.value = (await api('/api/v1/admin/audit')).audit ?? []
  } catch (e) {
    error.value = e.message
  }
})

const actions = computed(() => [...new Set((audit.value ?? []).map((a) => a.action))].sort())
const shown = computed(() => {
  const needle = q.value.trim().toLowerCase()
  return (audit.value ?? []).filter((a) =>
    (!action.value || a.action === action.value) &&
    (!needle || [a.actor, a.action, a.detail].some((x) => String(x ?? '').toLowerCase().includes(needle))))
})
</script>

<template>
  <Section id="settings:audit:audit-log" title="Audit log" :reveal="!!q.trim()" :level="3">
    <template #lead><Icon name="log" class="muted" /></template>
    <template #head>
      <span v-if="audit" class="text-xs muted">{{ shown.length }} of {{ audit.length }}</span>
      <div class="flex w-full flex-wrap gap-2 sm:ml-auto sm:w-auto">
        <input v-model="q" type="search" class="input h-8 min-w-0 flex-1 sm:w-56 sm:flex-none" placeholder="Filter by who or what" aria-label="Filter the audit log" />
        <select v-model="action" class="select h-8" aria-label="Action">
          <option value="">All actions</option>
          <option v-for="a in actions" :key="a" :value="a">{{ a }}</option>
        </select>
      </div>
    </template>
    <p v-if="error" class="notice notice-error m-4" role="alert"><Icon name="warn" />{{ error }}</p>
    <EmptyState v-else-if="audit && !shown.length" icon="log" :title="audit.length ? 'Nothing matches.' : 'Nothing recorded yet.'" />
    <Paged v-else v-slot="{ items }" :items="shown" :size="20" label="audit entries" :reset="`${q}|${action}`">
    <div class="overflow-x-auto">
      <table class="tbl">
        <thead><tr><th>When</th><th>Who</th><th>Action</th><th>Detail</th></tr></thead>
        <tbody>
          <tr v-for="(a, i) in items" :key="i">
            <td class="whitespace-nowrap muted" :title="formatFull(a.at * 1000)">{{ formatWhen(a.at * 1000) }}</td>
            <td class="max-w-[14rem] truncate" :title="a.actor">{{ a.actor }}</td>
            <td><button class="badge hover:border-[var(--color-border-strong)]" :title="`Show only ${a.action}`" @click="action = a.action">{{ a.action }}</button></td>
            <td class="min-w-[12rem] break-words text-[var(--color-text-2)]">{{ a.detail }}</td>
          </tr>
        </tbody>
      </table>
    </div>
    </Paged>
  </Section>
</template>

<script setup>
import { ref, computed } from 'vue'
import { api } from '../api.js'
import { formatAgo, formatDuration, formatBytes } from '../lib/format.js'
import { usePoll } from '../lib/ui.js'
import Section from './Section.vue'
import Paged from './Paged.vue'
import StatusDot from './StatusDot.vue'
import Meter from './Meter.vue'
import Icon from './Icon.vue'

// Standalone ECS tasks (started with RunTask, not by a service), by cluster, as the ECS import last saw
// them: running ones with their tags, and the ones that stopped within the import's keep_stopped, with how
// they ended. Shows nothing on a collector that doesn't track tasks.
const data = ref(null)
const filter = ref({})
const now = ref(Date.now())
const PAGE = 20

usePoll(async () => {
  data.value = await api('/api/v1/ecs/tasks')
  now.value = Date.now()
}, 10000)

const tagText = (t) => Object.entries(t.tags ?? {}).map(([k, v]) => `${k}=${v}`)
const matches = (t, q) => {
  q = (q ?? '').trim().toLowerCase()
  return !q || [t.id, t.family, t.last_status, ...tagText(t)].some((s) => s.toLowerCase().includes(q))
}
const clusters = computed(() =>
  (data.value?.clusters ?? []).map((c) => {
    const tasks = (data.value?.tasks ?? []).filter((t) => t.cluster === c.name && matches(t, filter.value[c.name]))
    // active is every task not stopped (running or still starting); c.running is the server's count.
    return { ...c, active: tasks.filter((t) => t.last_status !== 'STOPPED'), stopped: tasks.filter((t) => t.last_status === 'STOPPED') }
  }),
)
const size = (t) =>
  [t.cpu_units ? `${+(t.cpu_units / 1024).toFixed(2)} vCPU` : '', t.memory_mib ? formatBytes(t.memory_mib * 1024 * 1024) : ''].filter(Boolean).join(' · ')
const status = (t) => (t.last_status === 'RUNNING' ? 'up' : t.last_status === 'STOPPED' ? (t.failed ? 'failed' : 'done') : 'pending')
const ran = (t) => (t.started_ms && t.stopped_ms ? formatDuration((t.stopped_ms - t.started_ms) / 1000) : '–')
// Memory in use as a share of the task's size, for the bar; the bytes are in the title.
const memPct = (t) => (t.mem_bytes != null && t.memory_mib ? (100 * t.mem_bytes) / (t.memory_mib * 1024 * 1024) : null)
const peakMemPct = (t) => (t.peak_mem_bytes != null && t.memory_mib ? (100 * t.peak_mem_bytes) / (t.memory_mib * 1024 * 1024) : null)
const hasUse = (list) => list.some((t) => t.cpu_pct != null || t.peak_cpu_pct != null)
const age = (t) => formatAgo(t.started_ms ?? t.created_ms ?? t.updated_ms, now.value).replace(' ago', '')
</script>

<template>
  <Section v-if="data?.enabled && clusters.length" id="fleet:tasks" title="ECS tasks" plain class="mt-2">
    <Section v-for="c in clusters" :id="`fleet:tasks:${c.name}`" :key="c.name" :title="c.name" :level="3" :reveal="!!filter[c.name]" class="mb-5 overflow-hidden" data-testid="task-cluster" :data-cluster="c.name">
      <template #head>
        <span class="badge">{{ c.running }} running</span>
        <span v-if="c.pending" class="badge"><StatusDot status="pending" :label="`${c.pending} pending`" /></span>
        <span v-if="c.failed" class="badge"><StatusDot status="failed" :label="`${c.failed} failed`" /></span>
        <label class="relative ml-auto flex items-center">
          <Icon name="search" class="pointer-events-none absolute left-2.5 muted" />
          <input v-model="filter[c.name]" class="input h-8 w-52 !pl-8" placeholder="Filter by id, family or tag" :aria-label="`Filter ${c.name} tasks`" />
        </label>
      </template>
      <p v-if="!c.active.length" class="px-4 py-3 text-sm muted">No task is running{{ filter[c.name] ? ' that matches' : '' }}.</p>
      <Paged v-else v-slot="{ items }" :items="c.active" :size="PAGE" :label="`${c.name} tasks`" :reset="filter[c.name]">
      <div class="overflow-x-auto">
        <table class="tbl">
          <thead><tr><th>Task</th><th>Family</th><th>Size</th><th>Status</th><th>Up</th><template v-if="hasUse(c.active)"><th>CPU</th><th>Memory</th></template><th>Tags</th></tr></thead>
          <tbody>
            <tr v-for="t in items" :key="t.arn" data-testid="task-row" :data-task="t.id">
              <td class="font-mono text-xs" :title="t.arn">
                <RouterLink v-if="t.source" :to="`/hosts/${t.source}`" class="link">{{ t.id.slice(0, 12) }}</RouterLink><template v-else>{{ t.id.slice(0, 12) }}</template>
              </td>
              <td>{{ t.family }}</td>
              <td class="whitespace-nowrap muted">{{ size(t) }}<template v-if="t.launch_type"> · {{ t.launch_type }}</template></td>
              <td><StatusDot :status="status(t)" :label="t.last_status.toLowerCase()" /></td>
              <td class="num whitespace-nowrap muted">{{ age(t) }}</td>
              <template v-if="hasUse(c.active)">
                <td data-testid="task-cpu"><Meter v-if="t.cpu_pct != null" :value="t.cpu_pct" label="CPU, of the task's vCPUs" /><span v-else class="muted">–</span></td>
                <td :title="t.mem_bytes != null ? formatBytes(t.mem_bytes) + ' in use' : ''"><Meter v-if="memPct(t) != null" :value="memPct(t)" :warn="85" :crit="95" label="Memory, of the task's size" /><span v-else class="muted">–</span></td>
              </template>
              <td><span class="flex flex-wrap gap-1"><span v-for="tag in tagText(t)" :key="tag" class="badge font-mono !text-[11px]">{{ tag }}</span></span></td>
            </tr>
          </tbody>
        </table>
      </div>
      </Paged>
      <details v-if="c.stopped.length" class="border-t border-[var(--color-border)]" data-testid="stopped-tasks">
        <summary class="cursor-pointer px-4 py-2 text-xs muted hover:text-[var(--color-text)]">
          {{ c.stopped.length }} stopped recently<template v-if="c.stopped.some((t) => t.failed)">, {{ c.stopped.filter((t) => t.failed).length }} failed</template>
        </summary>
        <Paged v-slot="{ items }" :items="c.stopped" :size="PAGE" :label="`stopped ${c.name} tasks`" :reset="filter[c.name]">
        <div class="overflow-x-auto">
          <table class="tbl">
            <thead><tr><th>Task</th><th>Family</th><th>Ran</th><th>Stopped</th><th class="r">Exit</th><th>Why</th><template v-if="hasUse(c.stopped)"><th>Peak CPU</th><th>Peak memory</th></template><th>Tags</th></tr></thead>
            <tbody>
              <tr v-for="t in items" :key="t.arn" data-testid="stopped-task-row" :data-task="t.id" :class="t.failed ? 'bg-[var(--color-critical-wash)]' : ''">
                <td class="font-mono text-xs" :title="t.arn"><StatusDot :status="status(t)" :label="t.id.slice(0, 12)" /></td>
                <td>{{ t.family }}</td>
                <td class="num whitespace-nowrap">{{ ran(t) }}</td>
                <td class="num whitespace-nowrap muted">{{ t.stopped_ms ? formatAgo(t.stopped_ms, now) : '–' }}</td>
                <td class="r num">{{ t.exit_code ?? '–' }}</td>
                <td class="max-w-[22rem]"><span class="font-medium">{{ t.stop_code }}</span><span v-if="t.stopped_reason" class="block truncate text-xs muted" :title="t.stopped_reason">{{ t.stopped_reason }}</span></td>
                <template v-if="hasUse(c.stopped)">
                  <td data-testid="task-peak-cpu"><Meter v-if="t.peak_cpu_pct != null" :value="t.peak_cpu_pct" label="Peak CPU, of the task's vCPUs" /><span v-else class="muted">–</span></td>
                  <td :title="t.peak_mem_bytes != null ? formatBytes(t.peak_mem_bytes) + ' at most' : ''"><Meter v-if="peakMemPct(t) != null" :value="peakMemPct(t)" :warn="85" :crit="95" label="Peak memory, of the task's size" /><span v-else class="muted">–</span></td>
                </template>
                <td><span class="flex flex-wrap gap-1"><span v-for="tag in tagText(t)" :key="tag" class="badge font-mono !text-[11px]">{{ tag }}</span></span></td>
              </tr>
            </tbody>
          </table>
        </div>
        </Paged>
      </details>
    </Section>
  </Section>
</template>

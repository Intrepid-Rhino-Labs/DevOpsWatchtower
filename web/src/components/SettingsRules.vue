<script setup>
import { ref, onMounted } from 'vue'
import { api } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'

// The organization's alarm rules and uptime checks, as YAML. The collector checks them before saving and
// starts using them at once.
const yaml = ref('')
const saved = ref('')
const notice = ref('')
const error = ref(false)
const saving = ref(false)
// Nothing can be typed until the saved rules are here, or their arrival would replace it; if they can't be
// read, saving would replace rules nobody has seen.
const loaded = ref(false)

const example = `# Alarm rules and uptime checks. Each member chooses the email they get in their profile.
rules:
  # A host stopped reporting without saying goodbye.
  - {name: host-silent, kind: absence, after: 3m}
  - {name: disk-over-80, kind: threshold, metric: host.fs.used_bytes, divide_by: host.fs.size_bytes, aggregate: max, window: 5m, op: ">", value: 0.8, for: 10m}
  - {name: memory-over-85, kind: threshold, metric: host.mem.available_bytes, divide_by: host.mem.total_bytes, aggregate: avg, window: 5m, op: "<", value: 0.15, for: 15m}
  - {name: site-down, kind: probe, probe: site, failures: 6}

probes:
  http:
    - {name: site, url: "https://example.com/health", every: 30s, timeout: 10s, expect_status: 200}
`

onMounted(async () => {
  try {
    const r = await api('/api/v1/admin/rules')
    yaml.value = saved.value = r.yaml
    loaded.value = true
  } catch (e) {
    notice.value = e.message
    error.value = true
  }
})

async function save() {
  notice.value = ''
  error.value = false
  saving.value = true
  try {
    await api('/api/v1/admin/rules', { method: 'PUT', body: { yaml: yaml.value } })
    saved.value = yaml.value
    notice.value = 'Saved. The alarms and checks use them now.'
  } catch (e) {
    notice.value = e.message
    error.value = true
  } finally {
    saving.value = false
  }
}
</script>

<template>
  <div class="space-y-5">
    <p v-if="notice" class="notice whitespace-pre-line" :class="error ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="error ? 'warn' : 'check'" />{{ notice }}
    </p>
    <Section id="settings:rules:rules-and-checks" title="Rules and checks" :level="3">
      <template #lead><Icon name="code" class="muted" /></template>
      <template #head>
        <button v-if="loaded && !yaml" class="btn btn-sm ml-auto" @click="yaml = example">Start from an example</button>
      </template>
      <textarea v-model="yaml" :readonly="!loaded" :aria-busy="!loaded && !error" spellcheck="false" rows="18" class="block w-full resize-y border-0 bg-transparent px-4 py-3 font-mono text-[13px] leading-5 outline-none"
        aria-label="Rules YAML" :placeholder="loaded ? 'rules: []' : error ? '' : 'Loading…'" data-testid="rules-yaml" />
      <div class="flex flex-wrap items-center gap-3 border-t border-[var(--color-border)] px-4 py-3">
        <button class="btn btn-primary" :disabled="saving || yaml === saved" @click="save">Save</button>
        <button v-if="yaml !== saved" class="btn btn-ghost" @click="yaml = saved">Undo changes</button>
        <span class="text-xs muted">Kinds: threshold, increase, absence, age, probe. Up to 50 rules and 10 HTTP checks, each at most every 30 s.</span>
      </div>
    </Section>
    <p class="text-xs muted">Checks reach public addresses only. Notify lists, SQL checks and imports are for the collector's own rules file.</p>
  </div>
</template>

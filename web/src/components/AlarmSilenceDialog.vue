<script setup>
import { ref, computed, watch } from 'vue'
import Modal from './Modal.vue'
import StatusDot from './StatusDot.vue'

// The silence form in a dialog: rule and source (a name or *), how long, and why, with a live preview of
// which current alarms it would quiet. The server matches the same way: an exact name, or * for any.
const props = defineProps({
  open: Boolean,
  initial: { type: Object, default: () => ({}) },
  alarms: { type: Array, default: () => [] },
  rules: { type: Array, default: () => [] },
  // save posts the silence; it throws to keep the dialog open.
  save: { type: Function, required: true },
})
const emit = defineEmits(['update:open'])

const presets = ['1h', '4h', '24h', '168h']
const presetLabel = { '1h': '1 hour', '4h': '4 hours', '24h': '1 day', '168h': '1 week' }
const form = ref({ rule: '', source: '', for: '1h', reason: '' })
const busy = ref(false)

watch(
  () => props.open,
  (open) => {
    if (open) form.value = { rule: '', source: '', for: '1h', reason: '', ...props.initial }
    busy.value = false
  },
  { immediate: true },
)

const sources = computed(() => [...new Set(props.alarms.map((a) => a.source))].sort())
const ruleNames = computed(() => props.rules.map((r) => r.name))
const matches = (pattern, v) => pattern.trim() === '*' || pattern.trim() === v
const preview = computed(() => {
  const { rule, source } = form.value
  if (!rule.trim() || !source.trim()) return []
  return props.alarms.filter((a) => matches(rule, a.rule) && matches(source, a.source))
})
const validFor = computed(() => /^(\d+(\.\d+)?(ms|s|m|h))+$/.test(form.value.for.trim()))

async function submit() {
  busy.value = true
  try {
    await props.save({ ...form.value, for: form.value.for.trim() })
  } catch {
    /* the page shows the error */
  } finally {
    busy.value = false
  }
}
</script>

<template>
  <Modal :open="open" title="Silence an alarm" @update:open="emit('update:open', $event)">
    <form id="silence-form" class="space-y-4" @submit.prevent="submit">
      <p class="text-sm muted">Stops alarm email for the matching rule and source until the time runs out. Use * for any.</p>
      <div class="grid gap-3 sm:grid-cols-2">
        <label class="field">Rule
          <input v-model="form.rule" class="input" required placeholder="rule, or *" list="silence-rules" aria-label="Rule to silence" autocomplete="off" />
        </label>
        <label class="field">Source
          <input v-model="form.source" class="input" required placeholder="source, or *" list="silence-sources" aria-label="Source to silence" autocomplete="off" />
        </label>
        <datalist id="silence-rules"><option value="*" /><option v-for="r in ruleNames" :key="r" :value="r" /></datalist>
        <datalist id="silence-sources"><option value="*" /><option v-for="s in sources" :key="s" :value="s" /></datalist>
      </div>
      <div class="field">
        <span>For</span>
        <div class="flex flex-wrap items-center gap-2">
          <div class="seg" role="group" aria-label="Silence length">
            <button v-for="p in presets" :key="p" type="button" :aria-pressed="form.for === p" @click="form.for = p">{{ presetLabel[p] }}</button>
          </div>
          <input v-model="form.for" class="input w-24" required aria-label="Silence for" placeholder="90m" :aria-invalid="!validFor" />
        </div>
        <span v-if="!validFor" class="text-xs text-[var(--color-critical-text)]">A length such as 90m or 2h30m, up to 720h.</span>
      </div>
      <label class="field">Reason
        <input v-model="form.reason" class="input" required placeholder="What you are doing about it" aria-label="Reason" />
      </label>
      <div class="rounded-lg border border-[var(--color-border)] bg-[var(--color-surface-2)] px-3 py-2.5" data-testid="silence-preview">
        <div class="eyebrow mb-1.5">Quiets now</div>
        <p v-if="!form.rule.trim() || !form.source.trim()" class="text-sm muted">Fill in rule and source to see what this matches.</p>
        <p v-else-if="!preview.length" class="text-sm muted">No current alarm matches; it will still apply if one starts.</p>
        <ul v-else class="space-y-1 text-sm">
          <li v-for="a in preview" :key="a.rule + a.key" class="flex items-center gap-2">
            <StatusDot :status="a.state" /><span class="font-medium">{{ a.rule }}</span><span class="muted">{{ a.source }}</span>
          </li>
        </ul>
      </div>
    </form>
    <template #footer>
      <button type="button" class="btn" @click="emit('update:open', false)">Cancel</button>
      <button type="submit" form="silence-form" class="btn btn-primary" :disabled="busy || !validFor">Silence</button>
    </template>
  </Modal>
</template>

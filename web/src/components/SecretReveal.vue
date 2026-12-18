<script setup>
import { ref } from 'vue'
import Icon from './Icon.vue'
import { copyText } from '../lib/ui.js'

// A secret shown once, with a copy button. It stays until dismissed; nothing stores it.
defineProps({ label: String, value: String, hint: String, dismissable: { type: Boolean, default: true } })
const emit = defineEmits(['dismiss'])
const copied = ref(false)
async function copy(v) {
  copied.value = await copyText(v)
  if (copied.value) setTimeout(() => (copied.value = false), 2000)
}
</script>

<template>
  <div class="card space-y-2 border-[var(--color-accent-fill)] px-4 py-3" data-testid="secret" role="status">
    <div class="flex items-start gap-2">
      <Icon name="key" class="mt-0.5 text-[var(--color-accent)]" />
      <p class="text-sm font-medium">{{ label }}</p>
      <button v-if="dismissable" class="btn btn-ghost btn-icon btn-sm ml-auto" aria-label="Dismiss" @click="emit('dismiss')"><Icon name="x" /></button>
    </div>
    <div class="flex items-center gap-2 rounded-md bg-[var(--color-surface-2)] px-3 py-2">
      <code class="min-w-0 flex-1 break-all font-mono text-sm">{{ value }}</code>
      <button class="btn btn-sm" @click="copy(value)"><Icon :name="copied ? 'check' : 'copy'" />{{ copied ? 'Copied' : 'Copy' }}</button>
    </div>
    <p v-if="hint" class="text-xs muted">{{ hint }}</p>
  </div>
</template>

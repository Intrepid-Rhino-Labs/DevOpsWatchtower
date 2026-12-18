<script setup>
import { ref } from 'vue'
import Icon from './Icon.vue'
import { copyText } from '../lib/ui.js'

// A command to paste into a shell, with a copy button.
defineProps({ text: String, label: String })
const copied = ref(false)
async function copy(t) {
  copied.value = await copyText(t)
  if (copied.value) setTimeout(() => (copied.value = false), 2000)
}
</script>

<template>
  <div class="space-y-1">
    <div v-if="label" class="text-xs muted">{{ label }}</div>
    <div class="flex items-start gap-2 rounded-md border border-[var(--color-border)] bg-[var(--color-surface-2)] px-3 py-2">
      <pre class="min-w-0 flex-1 overflow-x-auto whitespace-pre-wrap break-all font-mono text-xs leading-relaxed">{{ text }}</pre>
      <button class="btn btn-sm shrink-0" :aria-label="`Copy: ${label || 'command'}`" @click="copy(text)"><Icon :name="copied ? 'check' : 'copy'" />{{ copied ? 'Copied' : 'Copy' }}</button>
    </div>
  </div>
</template>

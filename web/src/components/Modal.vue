<script setup>
import { ref, watch, onMounted } from 'vue'
import Icon from './Icon.vue'

// A native <dialog>, so focus is trapped and Escape closes it. v-model:open shows and hides it. A
// persistent one, such as a secret shown once, does not close on a click outside it.
const props = defineProps({ open: Boolean, title: String, wide: Boolean, persistent: Boolean })
const emit = defineEmits(['update:open'])
const el = ref(null)
function sync() {
  if (!el.value) return
  if (props.open && !el.value.open) el.value.showModal()
  if (!props.open && el.value.open) el.value.close()
}
watch(() => props.open, sync)
onMounted(sync)
</script>

<template>
  <dialog ref="el" class="modal pop" :class="wide ? '!max-w-[min(48rem,calc(100vw-2rem))]' : ''" :aria-label="title"
    @close="emit('update:open', false)" @click.self="!persistent && emit('update:open', false)">
    <div v-if="open" class="flex max-h-[85vh] flex-col">
      <div class="flex items-center gap-2 border-b border-[var(--color-border)] px-4 py-3">
        <h2 class="font-semibold">{{ title }}</h2>
        <button class="btn btn-ghost btn-icon btn-sm ml-auto" aria-label="Close" @click="emit('update:open', false)"><Icon name="x" /></button>
      </div>
      <div class="overflow-y-auto px-4 py-4"><slot /></div>
      <div v-if="$slots.footer" class="flex flex-wrap justify-end gap-2 border-t border-[var(--color-border)] px-4 py-3"><slot name="footer" /></div>
    </div>
  </dialog>
</template>

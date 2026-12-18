<script setup>
import Modal from './Modal.vue'

// A confirm step for something that cannot be undone, such as revoking a token.
defineProps({ open: Boolean, title: String, action: { type: String, default: 'Revoke' } })
const emit = defineEmits(['update:open', 'confirm'])
</script>

<template>
  <Modal :open="open" :title="title" @update:open="emit('update:open', $event)">
    <div class="space-y-2 text-sm"><slot /></div>
    <template #footer>
      <button class="btn" @click="emit('update:open', false)">Cancel</button>
      <button class="btn btn-primary !border-[var(--color-critical)] !bg-[var(--color-critical)] !text-white" data-testid="confirm" @click="emit('confirm')">{{ action }}</button>
    </template>
  </Modal>
</template>

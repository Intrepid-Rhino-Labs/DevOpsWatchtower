<script setup>
import Icon from './Icon.vue'

defineProps({ icon: { type: String, default: 'ok' }, title: String, text: String })
</script>

<template>
  <div class="flex flex-col items-center gap-1 px-4 py-8 text-center">
    <Icon :name="icon" :size="22" class="mb-1 muted" />
    <p class="text-sm font-medium">{{ title }}</p>
    <p v-if="text" class="max-w-sm text-sm muted">{{ text }}</p>
    <slot />
  </div>
</template>

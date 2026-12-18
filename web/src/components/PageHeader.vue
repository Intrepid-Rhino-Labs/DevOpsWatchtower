<script setup>
// The top of each page: title, a line under it, and actions to the right that wrap under on a phone.
defineProps({ title: String, sub: String })
</script>

<template>
  <header class="mb-5 flex flex-wrap items-end gap-x-4 gap-y-3">
    <div class="min-w-[min(100%,18rem)] flex-1">
      <slot name="pre" />
      <h1 class="text-xl font-semibold tracking-tight">{{ title }}</h1>
      <p v-if="sub || $slots.sub" class="mt-0.5 text-sm muted"><slot name="sub">{{ sub }}</slot></p>
    </div>
    <div v-if="$slots.actions" class="flex flex-wrap items-center gap-2"><slot name="actions" /></div>
  </header>
</template>

<script setup>
// A headline number: label above, value large, an optional line under it. tone colours a left rule for
// state (good, warning, critical) and always comes with the label that names it.
defineProps({ label: String, value: [String, Number], sub: String, tone: String, to: [String, Object] })
</script>

<template>
  <component :is="to ? 'RouterLink' : 'div'" :to="to"
    class="card relative block overflow-hidden px-4 py-3" :class="to ? 'transition-colors hover:border-[var(--color-border-strong)]' : ''">
    <span v-if="tone" class="absolute inset-y-0 left-0 w-1" :style="{ background: `var(--color-${tone})` }" />
    <div class="eyebrow">{{ label }}</div>
    <div class="mt-1 text-2xl font-semibold leading-tight"><slot>{{ value }}</slot></div>
    <div v-if="sub || $slots.sub" class="mt-0.5 line-clamp-2 text-xs muted"><slot name="sub">{{ sub }}</slot></div>
  </component>
</template>

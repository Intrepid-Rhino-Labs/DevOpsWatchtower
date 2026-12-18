<script setup>
import { computed } from 'vue'

// A percentage as a number with a thin bar. The bar turns to warning and critical past the thresholds,
// and the number stays in text ink so it reads without the colour.
const props = defineProps({ value: Number, warn: { type: Number, default: 80 }, crit: { type: Number, default: 90 }, label: String })
const fill = computed(() => {
  const v = props.value
  if (v == null) return 'transparent'
  if (v >= props.crit) return 'var(--color-critical)'
  if (v >= props.warn) return 'var(--color-warning)'
  return 'var(--color-accent-fill)'
})
</script>

<template>
  <span class="inline-flex min-w-[5.5rem] items-center gap-2" :title="label">
    <span class="num w-9 text-right">{{ value == null ? 'n/a' : value.toFixed(0) + '%' }}</span>
    <span class="relative h-1.5 w-12 overflow-hidden rounded-full bg-[var(--color-surface-3)]" aria-hidden="true">
      <span class="absolute inset-y-0 left-0 rounded-full" :style="{ width: Math.min(100, Math.max(0, value ?? 0)) + '%', background: fill }" />
    </span>
  </span>
</template>

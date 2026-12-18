<script setup>
import { computed } from 'vue'

// A small line with no axes. max fixes the top (100 for percentages); auto scales between the line's own
// lowest and highest values. Empty buckets are stepped over, so a source that reports less often than
// the buckets still draws one line.
const props = defineProps({
  values: { type: Array, default: () => [] },
  max: { type: Number, default: 100 },
  auto: Boolean,
  color: { type: String, default: 'var(--color-accent-fill)' },
})
const path = computed(() => {
  const n = props.values.length
  const vals = props.values.filter((v) => v != null)
  if (n < 2 || vals.length < 2) return ''
  let lo = 0
  let hi = props.max
  if (props.auto) {
    lo = Math.min(...vals)
    hi = Math.max(...vals)
    if (hi === lo) {
      lo -= 1
      hi += 1
    }
  }
  let d = ''
  props.values.forEach((v, i) => {
    if (v == null) return
    const x = (i / (n - 1)) * 100
    const y = 24 - ((Math.min(v, hi) - lo) / (hi - lo)) * 22
    d += `${d ? 'L' : 'M'}${x.toFixed(1)},${y.toFixed(1)} `
  })
  return d
})
</script>

<template>
  <svg viewBox="0 0 100 26" preserveAspectRatio="none" class="h-6 w-24" aria-hidden="true">
    <path :d="path" fill="none" :stroke="color" stroke-width="1.5" vector-effect="non-scaling-stroke" />
  </svg>
</template>

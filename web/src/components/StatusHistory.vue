<script setup>
import { computed } from 'vue'
import { stateColor, dayState, dayLabel } from '../lib/statuspage.js'

// A component's last 90 days, one thin bar a day, oldest on the left. A phone shows the last 45. Each bar
// names its day and what happened on hover and to screen readers.
const props = defineProps({ days: { type: Array, required: true }, history: { type: Array, required: true } })
const bars = computed(() => props.history.map((d, i) => ({ key: props.days[i], state: dayState(d), label: dayLabel(props.days[i], d), old: i < props.history.length - 45 })))
</script>

<template>
  <div class="flex h-8 items-stretch gap-[2px] max-sm:gap-[1px]" role="img" :aria-label="`${history.length} days of history`" data-testid="history">
    <span v-for="b in bars" :key="b.key" class="min-w-0 flex-1 rounded-[2px] transition-opacity hover:opacity-70" :class="b.old ? 'max-sm:hidden' : ''"
      :style="{ background: stateColor[b.state] }" :title="b.label" :aria-label="b.label" :data-state="b.state" />
  </div>
</template>

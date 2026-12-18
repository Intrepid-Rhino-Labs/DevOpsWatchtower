<script setup>
import { ref, onMounted, onUnmounted } from 'vue'
import uPlot from 'uplot'
import 'uplot/dist/uPlot.min.css'
import { formatBytes } from '../api.js'

// A chart the live page feeds with setData, so a new point redraws without rebuilding the plot.
const props = defineProps({ title: String, unit: String, names: { type: Array, required: true } })
const el = ref(null)
let plot
let resize

const token = (name) => getComputedStyle(document.documentElement).getPropertyValue(name).trim()
function fmt(v) {
  if (v == null) return ''
  if (props.unit === 'bytes/s') return formatBytes(v) + '/s'
  if (props.unit === '%') return v.toFixed(0) + '%'
  return v.toFixed(2)
}

onMounted(() => {
  const axis = { stroke: token('--color-text-muted'), grid: { stroke: token('--color-grid'), width: 1 }, ticks: { show: false } }
  plot = new uPlot(
    {
      width: el.value.clientWidth,
      height: 150,
      cursor: { drag: { x: false, y: false } },
      scales: { x: { time: true } },
      axes: [axis, { ...axis, size: 70, values: (u, vals) => vals.map(fmt) }],
      series: [{}, ...props.names.map((n, i) => ({ label: n, stroke: token(`--color-series-${(i % 4) + 1}`), width: 1.5, value: (u, v) => fmt(v) }))],
    },
    [[], ...props.names.map(() => [])],
    el.value,
  )
  resize = () => plot.setSize({ width: el.value.clientWidth, height: 150 })
  window.addEventListener('resize', resize)
})
onUnmounted(() => {
  window.removeEventListener('resize', resize)
  plot?.destroy()
})

defineExpose({ setData: (data) => plot?.setData(data) })
</script>

<template>
  <figure class="border-t border-[var(--color-border)] py-3" :data-chart="title">
    <figcaption class="mb-1 text-sm font-semibold">{{ title }}</figcaption>
    <div ref="el" class="w-full overflow-hidden"></div>
  </figure>
</template>

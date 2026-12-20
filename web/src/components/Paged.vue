<script setup>
import { ref, computed, watch } from 'vue'
import Icon from './Icon.vue'

// One page of a list at a time: the default slot gets the page's items, and the controls under it show
// only when there is more than one page. A refresh keeps the page; a change of reset (a filter or a sort)
// goes back to the first.
const props = defineProps({
  items: { type: Array, required: true },
  size: { type: Number, default: 10 },
  label: { type: String, required: true }, // what is listed, for the controls' names
  reset: { type: [String, Number], default: '' },
})
const wanted = ref(0)
const pages = computed(() => Math.max(1, Math.ceil(props.items.length / props.size)))
// A list that got shorter shows its last page rather than an empty one.
const page = computed(() => Math.min(wanted.value, pages.value - 1))
const shown = computed(() => props.items.slice(page.value * props.size, (page.value + 1) * props.size))
watch(() => props.reset, () => (wanted.value = 0))
const go = (by) => (wanted.value = Math.max(0, Math.min(pages.value - 1, page.value + by)))
</script>

<template>
  <slot :items="shown" />
  <!-- aria-disabled, not disabled, so focus stays on the button at either end. -->
  <nav v-if="pages > 1" class="flex items-center justify-end gap-2 border-t border-[var(--color-border)] px-4 py-2 text-xs muted" :aria-label="`Pages of ${label}`" data-testid="pager">
    <span class="num mr-auto" aria-live="polite">{{ page * size + 1 }}–{{ page * size + shown.length }} of {{ items.length }}</span>
    <button type="button" class="btn btn-sm btn-icon" :aria-disabled="page === 0" aria-label="Previous page" title="Previous page" @click="go(-1)"><Icon name="left" :size="14" /></button>
    <span class="num">{{ page + 1 }} / {{ pages }}</span>
    <button type="button" class="btn btn-sm btn-icon" :aria-disabled="page === pages - 1" aria-label="Next page" title="Next page" @click="go(1)"><Icon name="right" :size="14" /></button>
  </nav>
</template>

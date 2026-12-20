<script setup>
import { ref, computed, watch, useId } from 'vue'
import { collapsed } from '../lib/ui.js'
import Icon from './Icon.vue'

// A section that folds to its heading, remembered per browser under its id. The heading line stays, so a
// folded section still shows its counts and states. With a title slot (a link, say) only the chevron
// toggles; otherwise the whole title does. reveal opens it whatever was remembered, while a filter is
// looking for something inside; folding it then lasts until the filter clears.
const props = defineProps({
  id: { type: String, required: true },
  title: { type: String, required: true },
  level: { type: Number, default: 2 },
  plain: Boolean, // a heading over other cards, not a card itself
  reveal: Boolean,
  folded: Boolean, // starts folded, until opened in this browser
})
const bodyId = useId()
const shut = ref(false)
watch(() => props.reveal, () => (shut.value = false))
const open = computed(() => (props.reveal ? !shut.value : !(collapsed.value[props.id] ?? props.folded)))
function set(show) {
  if (props.reveal) shut.value = !show
  else if (show === !props.folded) delete collapsed.value[props.id] // back to how it starts
  else collapsed.value[props.id] = !show
}
</script>

<template>
  <div :class="plain ? '' : 'card'">
    <div :class="plain ? 'mb-2 flex flex-wrap items-center gap-2' : ['card-head', open ? '' : '!border-b-0']">
      <button v-if="$slots.title" type="button" class="section-toggle" :aria-expanded="open" :aria-controls="bodyId" :aria-label="`${title} section`" @click="set(!open)">
        <Icon :name="open ? 'down' : 'right'" :size="14" />
      </button>
      <slot v-if="$slots.title" name="lead" />
      <slot name="title">
        <component :is="`h${level}`" :class="plain ? 'eyebrow' : 'card-title'">
          <button type="button" class="section-toggle" :aria-expanded="open" :aria-controls="bodyId" @click="set(!open)">
            <Icon :name="open ? 'down' : 'right'" :size="14" /><slot name="lead" />{{ title }}
          </button>
        </component>
      </slot>
      <slot name="head" />
    </div>
    <!-- until-found lets the browser's find in page open the section; where it isn't supported it just hides. -->
    <div :id="bodyId" :hidden.attr="open ? null : 'until-found'" @beforematch="set(true)"><slot /></div>
  </div>
</template>

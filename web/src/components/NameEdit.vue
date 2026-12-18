<script setup>
import { ref, nextTick, computed } from 'vue'
import Icon from './Icon.vue'
import { nameOf, reported, reportedOf, setName } from '../lib/names.js'

// A thing's display name, which an admin can change in place: the pencil opens a field, Enter saves,
// Escape cancels, and an empty name brings back the thing's own. The name is the fleet's, so it shows
// everywhere the thing does. The field never starts with a name the server reports for itself: saving that
// would make it an admin's name, which the public status page shows.
const props = defineProps({ nameKey: { type: String, required: true }, own: { type: String, default: '' }, editable: Boolean })
const editing = ref(false)
const draft = ref('')
const error = ref('')
const input = ref(null)
const shown = computed(() => nameOf(props.nameKey, props.own || props.nameKey))
async function start() {
  draft.value = reportedOf(props.nameKey) ? '' : shown.value
  editing.value = true
  error.value = ''
  await nextTick()
  input.value?.select()
}
async function save() {
  try {
    // Its own name is no name to save, unless the server reports another that would show instead.
    const own = (props.own || props.nameKey).replace(/^ecs-service:/, '')
    await setName(props.nameKey, draft.value === own && !reported.value[props.nameKey] ? '' : draft.value)
    editing.value = false
  } catch (e) {
    error.value = e.message
  }
}
</script>

<template>
  <span class="inline-flex min-w-0 items-center gap-1">
    <template v-if="!editing">
      <span class="truncate" :title="nameKey">{{ shown }}</span>
      <button v-if="editable" class="btn btn-ghost btn-icon btn-sm shrink-0 muted" :aria-label="`Rename ${shown}`" title="Rename it everywhere" @click.stop.prevent="start"><Icon name="edit" :size="13" /></button>
    </template>
    <form v-else class="inline-flex items-center gap-1" @submit.prevent="save">
      <input ref="input" v-model="draft" maxlength="80" :placeholder="reportedOf(nameKey)" class="input h-8 w-48 font-normal" :aria-label="`New name for ${shown}`" @keydown.esc="editing = false" />
      <button type="submit" class="btn btn-sm">Save</button>
      <span v-if="error" class="text-xs text-[var(--color-critical-text)]">{{ error }}</span>
    </form>
  </span>
</template>

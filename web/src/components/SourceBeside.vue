<script setup>
import { computed } from 'vue'
import { nameOf, reportedOf } from '../lib/names.js'

// A source's own name in text, to put beside its display name. It always shows beside a name the server
// reports for itself, since whoever can push as that server chooses it and only the source says which
// server it is. With always, it shows beside a name an admin gave too.
const props = defineProps({ source: { type: String, required: true }, always: Boolean })
const shown = computed(() => !!reportedOf(props.source) || (props.always && nameOf(props.source) !== nameOf('', props.source)))
</script>

<template>
  <span v-if="shown" class="font-normal muted [overflow-wrap:anywhere]" data-testid="source">{{ source }}</span>
</template>

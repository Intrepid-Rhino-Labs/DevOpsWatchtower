<script setup>
import { computed } from 'vue'
import Modal from './Modal.vue'
import { helpOpen } from '../lib/shell.js'
import { registry, display } from '../lib/keys.js'

// The ? sheet: every shortcut registered right now, by group.
const groups = computed(() => {
  const out = new Map()
  for (const s of registry) {
    if (!s.label) continue
    if (!out.has(s.group)) out.set(s.group, [])
    out.get(s.group).push(s)
  }
  return [...out.entries()]
})
</script>

<template>
  <Modal v-model:open="helpOpen" title="Keyboard shortcuts">
    <div class="grid gap-x-8 gap-y-5 sm:grid-cols-2">
      <section v-for="[group, list] in groups" :key="group">
        <h3 class="eyebrow mb-2">{{ group }}</h3>
        <dl class="space-y-1.5 text-sm">
          <div v-for="s in list" :key="s.keys" class="flex items-center gap-3">
            <dt class="flex-1">{{ s.label }}</dt>
            <dd class="flex gap-1"><span v-for="(k, i) in display(s.keys)" :key="i" class="kbd">{{ k }}</span></dd>
          </div>
        </dl>
      </section>
    </div>
  </Modal>
</template>

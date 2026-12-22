import { ref, computed } from 'vue'

// The collector's own name and art (its --brand directory), loaded once. Empty, the built-in
// DevOpsWatchtower by IntrepidRhino identity stays.
export const brand = ref({ name: '', custom: false, version: '', commit: '' })
export const productName = computed(() => brand.value.name || 'DevOpsWatchtower')
export const fullName = computed(() => brand.value.name || 'DevOpsWatchtower by IntrepidRhino')
// What is running: the collector's version and the commit it was built from, cut to 7 characters as git
// shows it ("v0.37.0 · 3a656e0"), with "-modified" kept when the tree was not clean. Empty when neither is known.
export const build = computed(() => {
  const commit = (brand.value.commit || '').replace(/^([0-9a-f]{7})[0-9a-f]+/, '$1')
  return [brand.value.version, commit].filter(Boolean).join(' · ')
})

let loading
export function loadBrand() {
  loading ??= fetch('/api/v1/brand')
    .then((r) => (r.ok ? r.json() : null))
    .then((b) => {
      if (b) brand.value = b
      if (b?.name) document.title = b.name
    })
    .catch(() => {})
  return loading
}

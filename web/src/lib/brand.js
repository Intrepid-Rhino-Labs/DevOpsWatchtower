import { ref, computed } from 'vue'

// The collector's own name and art (its --brand directory), loaded once. Empty, the built-in
// DevOpsWatchtower by IntrepidRhino identity stays.
export const brand = ref({ name: '', custom: false })
export const productName = computed(() => brand.value.name || 'DevOpsWatchtower')
export const fullName = computed(() => brand.value.name || 'DevOpsWatchtower by IntrepidRhino')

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

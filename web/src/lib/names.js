import { ref } from 'vue'
import { api } from '../api.js'

// Display names people give things in the fleet: a source by its own name, a check as probe:<name>, a
// group as group:<name>. Loaded with the fleet; shown in place of the thing's own name.
export const names = ref({})

// reported are the names servers report for themselves, and hidden the sources whose reported name isn't
// shown, each with the source (or probe:<name>, group:<name>) that already goes by it. Whoever can push
// as a server chooses its name, so it is only a label: show SourceBeside with it, and never look anything
// up by it.
export const reported = ref({})
export const hidden = ref({})

export async function loadNames() {
  let r = {}
  try {
    r = await api('/api/v1/names')
  } catch {
    /* things go by their own names */
  }
  names.value = r.names ?? {}
  reported.value = r.reported ?? {}
  hidden.value = r.hidden ?? {}
}

// reportedOf is the name a server reports, when that is the one shown: an admin's name comes first.
export const reportedOf = (key) => (names.value[key] ? '' : (reported.value[key] ?? ''))

// nameOf is what to call a thing: the name an admin gave it, else the one the server reports, else its own
// (an ECS service without its prefix).
export const nameOf = (key, own = key) => names.value[key] || reportedOf(key) || own.replace(/^ecs-service:/, '')

export async function setName(key, name) {
  await api('/api/v1/admin/names', { method: 'PUT', body: { key, name } })
  await loadNames()
}

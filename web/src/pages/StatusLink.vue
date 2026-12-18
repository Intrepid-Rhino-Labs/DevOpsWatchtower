<script setup>
import { ref, computed, onMounted } from 'vue'
import { useRoute } from 'vue-router'
import { api } from '../api.js'
import Icon from '../components/Icon.vue'

// Where a status email's confirm and unsubscribe links land. The action runs once the page opens.
const props = defineProps({ own: Boolean })
const route = useRoute()
const action = computed(() => route.meta.action)
const back = computed(() => (props.own ? '/status' : `/status/${route.params.slug}`))
const apiBase = computed(() => (props.own ? '/api/v1/page' : `/api/v1/status/${route.params.slug}`))
const message = ref('')
const error = ref('')
onMounted(async () => {
  try {
    const r = await api(`${apiBase.value}/${action.value}`, { method: 'POST', body: { token: route.query.token } })
    message.value = action.value === 'confirm' ? `Subscribed: ${r.email} gets this page's email now.` : `Unsubscribed: ${r.email} gets no more of this page's email.`
  } catch (e) {
    error.value = e.message
  }
})
</script>

<template>
  <section class="mx-auto mt-16 max-w-md space-y-4">
    <p v-if="message" class="notice" role="status" data-testid="link-result"><Icon name="check" />{{ message }}</p>
    <p v-if="error" class="notice notice-error" role="alert" data-testid="link-result"><Icon name="warn" />{{ error }}</p>
    <RouterLink :to="back" class="link text-sm">Back to the status page</RouterLink>
  </section>
</template>

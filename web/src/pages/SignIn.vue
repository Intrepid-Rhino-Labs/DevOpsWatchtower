<script setup>
import { ref, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, signInWithPasskey } from '../api.js'
import Brand from '../components/Brand.vue'
import { productName } from '../lib/brand.js'
import { ssoMessage, safeNext } from '../lib/sso.js'

const emit = defineEmits(['signed-in'])
const router = useRouter()
const route = useRoute()
const next = safeNext(route.query.next)
// The collector's single sign-on provider, when it has one: { enabled, name }.
const sso = ref({ enabled: false })
const ssoStart = `/auth/sso/start?next=${encodeURIComponent(next)}`
const email = ref('')
const message = ref('')
const error = ref('')
const signup = ref(false)
onMounted(async () => {
  try {
    signup.value = (await api('/api/v1/signup')).enabled
  } catch {
    signup.value = false
  }
  try {
    sso.value = await api('/api/v1/auth/sso')
  } catch {
    sso.value = { enabled: false }
  }
  if (route.query.sso) error.value = ssoMessage(route.query.sso, sso.value.name)
})

async function passkey() {
  error.value = ''
  try {
    await signInWithPasskey()
    emit('signed-in')
    router.replace(next)
  } catch (e) {
    error.value = e.message || 'Passkey sign-in did not finish.'
  }
}

async function sendLink() {
  error.value = ''
  try {
    const r = await api('/api/v1/auth/email', { method: 'POST', body: { email: email.value } })
    message.value = r.status
  } catch (e) {
    error.value = e.message
  }
}
</script>

<template>
  <section class="mx-auto mt-16 max-w-sm space-y-6">
    <Brand variant="full" :height="44" class="mb-2" />
    <h1 class="text-xl font-semibold">Sign in to {{ productName }}</h1>
    <button class="btn btn-primary w-full !min-h-10" data-testid="passkey" @click="passkey">
      Sign in with a passkey
    </button>
    <a v-if="sso.enabled" :href="ssoStart" class="btn w-full !min-h-10" data-testid="sso">Sign in with {{ sso.name }}</a>
    <form class="space-y-3 border-t border-[var(--color-border)] pt-6" @submit.prevent="sendLink">
      <label class="block text-sm text-[var(--color-text-muted)]" for="email">Or get a one-time link by email</label>
      <input id="email" v-model="email" type="email" required autocomplete="email" class="input w-full !min-h-10" />
      <button type="submit" class="btn w-full !min-h-10">Email me a link</button>
    </form>
    <p v-if="message" class="text-sm" data-testid="message">{{ message }}</p>
    <p v-if="error" class="text-sm" role="alert">{{ error }}</p>
    <p v-if="signup" class="border-t border-[var(--color-border)] pt-6 text-sm muted">New here? <RouterLink to="/signup" class="link">Make an organization</RouterLink></p>
  </section>
</template>

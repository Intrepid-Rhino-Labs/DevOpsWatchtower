<script setup>
import { ref } from 'vue'
import { api } from '../api.js'
import Brand from '../components/Brand.vue'

// Making an organization: a name and an address. The address gets a link that creates the organization,
// with them as its admin, when it is opened.
const email = ref('')
const name = ref('')
const message = ref('')
const error = ref('')

async function submit() {
  error.value = ''
  try {
    const r = await api('/api/v1/signup', { method: 'POST', body: { email: email.value, name: name.value } })
    message.value = `Check ${email.value}: ${r.status}. The link works for 15 minutes.`
  } catch (e) {
    error.value = e.status === 404 ? 'This DevOpsWatchtower does not take sign-ups. Ask its admin for an invite.' : e.message
  }
}
</script>

<template>
  <section class="mx-auto mt-16 max-w-sm space-y-6">
    <Brand variant="full" :height="44" class="mb-2" />
    <h1 class="text-xl font-semibold">Make an organization</h1>
    <form v-if="!message" class="space-y-3" @submit.prevent="submit">
      <label class="field">Organization name
        <input v-model="name" required maxlength="80" class="input w-full !min-h-10" autocomplete="organization" aria-label="Organization name" />
      </label>
      <label class="field">Your email
        <input v-model="email" type="email" required autocomplete="email" class="input w-full !min-h-10" aria-label="Your email" />
      </label>
      <button type="submit" class="btn btn-primary w-full !min-h-10">Email me a link</button>
      <p class="text-xs muted">The link makes the organization, with you as its admin, and signs you in. Add a passkey afterwards to sign in without email.</p>
    </form>
    <p v-if="message" class="notice" role="status" data-testid="message">{{ message }}</p>
    <p v-if="error" class="notice notice-error" role="alert">{{ error }}</p>
    <p class="text-sm muted">Already have an account? <RouterLink to="/signin" class="link">Sign in</RouterLink></p>
  </section>
</template>

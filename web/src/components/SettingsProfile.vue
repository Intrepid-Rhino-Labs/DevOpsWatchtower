<script setup>
import { ref, computed, inject, onMounted } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { api, addPasskey } from '../api.js'
import Icon from './Icon.vue'
import Section from './Section.vue'
import { theme } from '../lib/ui.js'
import { ssoMessage } from '../lib/sso.js'

// Everyone's own settings: passkeys, which email they get, and the theme in this browser.
const me = inject('me')
const notice = ref('')
const error = ref(false)
const myMail = ref(null)
const mailKinds = [
  { key: 'alarms', label: 'Alarms', hint: 'An alarm starts firing or resolves.' },
  { key: 'deploy_start', label: 'Deployment started', hint: 'A deploy tool opens a deployment window.' },
  { key: 'deploy_end', label: 'Deployment finished', hint: 'A window closes, settles or expires.' },
]
const themes = [
  { key: 'system', label: 'System', icon: 'system' },
  { key: 'light', label: 'Light', icon: 'sun' },
  { key: 'dark', label: 'Dark', icon: 'moon' },
]

async function run(fn) {
  notice.value = ''
  error.value = false
  try {
    await fn()
  } catch (e) {
    notice.value = e.message || 'That did not finish.'
    error.value = true
  }
}
const route = useRoute()
const router = useRouter()
// Back from the provider after linking: say how it went, once, in the provider's name when me has loaded.
const ssoCode = ref(typeof route.query.sso === 'string' ? route.query.sso : '')
const shown = computed(() => notice.value || ssoMessage(ssoCode.value, me.value?.sso?.name))
const shownError = computed(() => (notice.value ? error.value : ssoCode.value !== '' && ssoCode.value !== 'linked'))
onMounted(() => {
  if (ssoCode.value) router.replace({ query: {} })
  run(async () => (myMail.value = await api('/api/v1/me/notifications')))
})

// Linking leaves for the provider and comes back here.
const linkSSO = () => run(async () => {
  const { url } = await api('/api/v1/me/sso', { method: 'POST' })
  window.location.assign(url)
})
const unlinkSSO = () => run(async () => {
  await api('/api/v1/me/sso', { method: 'DELETE' })
  me.value = await api('/api/v1/me')
  notice.value = `Unlinked from ${me.value.sso?.name}.`
})

const passkey = () => run(async () => {
  await addPasskey()
  me.value = await api('/api/v1/me')
  notice.value = 'Passkey added.'
})
const setMail = (key, on) => run(async () => {
  myMail.value = await api('/api/v1/me/notifications', { method: 'PUT', body: { ...myMail.value, [key]: on } })
  notice.value = 'Email choices saved.'
})
</script>

<template>
  <div class="space-y-5">
    <p v-if="shown" class="notice" :class="shownError ? 'notice-error' : ''" role="status" data-testid="notice">
      <Icon :name="shownError ? 'warn' : 'check'" />{{ shown }}
    </p>

    <Section id="settings:profile:account" title="Account" :level="3">
      <template #lead><Icon name="user" class="muted" /></template>
      <dl class="grid gap-x-6 gap-y-2 px-4 py-3 text-sm sm:grid-cols-[8rem_1fr]">
        <dt class="muted">Email</dt><dd class="min-w-0 break-all">{{ me?.email }}</dd>
        <dt class="muted">Role</dt><dd><span class="badge">{{ me?.role }}</span></dd>
      </dl>
    </Section>

    <Section id="settings:profile:your-passkeys" title="Your passkeys" :level="3">
      <template #lead><Icon name="key" class="muted" /></template>
      <template #head>
        <button class="btn btn-sm ml-auto" @click="passkey"><Icon name="plus" />Add a passkey</button>
      </template>
      <div class="px-4 py-3 text-sm">
        <p><span class="num font-semibold">{{ me?.passkeys ?? 0 }}</span> on this account.</p>
        <p class="mt-1 muted">A passkey signs you in with this device's lock, with no email round trip. Add one on each device you use; an emailed link always works as a fallback.</p>
      </div>
    </Section>

    <Section id="settings:profile:sso" :title="`Sign in with ${me.sso.name}`" :level="3" v-if="me?.sso" data-testid="sso-link">
      <template #lead><Icon name="external" class="muted" /></template>
      <template #head>
        <button v-if="me.sso.linked" class="btn btn-sm ml-auto" @click="unlinkSSO">Unlink</button>
        <button v-else class="btn btn-sm ml-auto" @click="linkSSO">Link your account</button>
      </template>
      <div class="px-4 py-3 text-sm">
        <p v-if="me.sso.linked">Linked to <span class="break-all">{{ me.sso.email || 'your account' }}</span> at {{ me.sso.name }}.</p>
        <p v-else>Not linked.</p>
        <p class="mt-1 muted">Once linked, being signed in to {{ me.sso.name }} signs you in here with nothing to press. Your passkeys keep working when {{ me.sso.name }} is down.</p>
      </div>
    </Section>

    <Section v-if="myMail" id="settings:profile:email" title="Email me about" :level="3" data-testid="email-me">
      <template #lead><Icon name="mail" class="muted" /></template>
      <fieldset class="divide-y divide-[var(--color-border)]" aria-label="Email me about">
        <label v-for="k in mailKinds" :key="k.key" class="flex cursor-pointer items-start gap-3 px-4 py-3 hover:bg-[var(--color-surface-2)]">
          <input type="checkbox" class="mt-0.5 h-4 w-4 accent-[var(--color-accent-fill)]" :checked="myMail[k.key]" @change="setMail(k.key, $event.target.checked)" />
          <span class="text-sm">
            <span class="block font-medium">{{ k.label }}</span>
            <span class="block text-xs muted">{{ k.hint }}</span>
          </span>
        </label>
      </fieldset>
      <p class="border-t border-[var(--color-border)] px-4 py-2 text-xs muted">Your choice here wins over the rules file's notify list. The Alarms page shows who gets each kind.</p>
    </Section>

    <Section id="settings:profile:theme" title="Theme" :level="3">
      <template #lead><Icon name="sun" class="muted" /></template>
      <template #head>
        <span class="text-xs muted">This browser only</span>
      </template>
      <div class="px-4 py-3">
        <div class="seg" role="group" aria-label="Theme">
          <button v-for="t in themes" :key="t.key" :aria-pressed="theme === t.key" @click="theme = t.key"><Icon :name="t.icon" />{{ t.label }}</button>
        </div>
      </div>
    </Section>
  </div>
</template>

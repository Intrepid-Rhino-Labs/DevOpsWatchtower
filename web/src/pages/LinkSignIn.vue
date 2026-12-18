<script setup>
import { useRoute } from 'vue-router'
import Brand from '../components/Brand.vue'

// The link from an email lands here and signs in only when the button posts it, so a mail scanner that
// opens links does not use them up.
const route = useRoute()
const token = route.query.token ?? ''
</script>

<template>
  <section class="mx-auto mt-16 max-w-sm space-y-6">
    <Brand variant="full" :height="44" class="mb-2" />
    <h1 class="text-xl font-semibold">Sign in to DevOpsWatchtower</h1>
    <form method="post" action="/auth/link">
      <input type="hidden" name="token" :value="token" />
      <button type="submit" class="btn btn-primary w-full !min-h-10">Continue</button>
    </form>
  </section>
</template>

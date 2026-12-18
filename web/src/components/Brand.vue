<script setup>
import { RouterLink } from 'vue-router'
import { productName, fullName } from '../lib/brand.js'

// The collector's logo and icon, at the page's own addresses: the collector answers them from its brand
// directory (--brand) where it has them, else with the built-in DevOpsWatchtower art (web/public, from the
// DevOps family logo kit; web/brand/make-icons.py makes the icons). CSS shows the logo that matches the theme,
// so it never sits on a backing card.
//   full      the logo, for the sign-in pages.
//   wordmark  the logo, for the rail; the rail's footer names IntrepidRhino as text.
//   compact   the icon beside the product's name as live text (phone header).
//   mark      the icon alone, for the collapsed navigation.
// The images carry empty alt text: the link (or, unlinked, the wrapper) carries the name.
const props = defineProps({
  variant: { type: String, default: 'full' },
  // height in CSS pixels of the logo or the icon; the width follows the image's own ratio, within the space it has.
  height: { type: Number, default: 40 },
  to: { type: [String, Object], default: null },
})
const logo = props.variant === 'full' || props.variant === 'wordmark'
// compact: the name's cap height is about half the icon's; the app font's cap height is about 0.72 of its size.
const textSize = Math.round(props.height / 2 / 0.72)
</script>

<template>
  <component :is="to ? RouterLink : 'span'" :to="to ?? undefined" class="brand inline-flex min-w-0 shrink items-center gap-2 rounded-md"
    :aria-label="fullName" :role="to ? undefined : 'img'" :title="variant === 'mark' ? fullName : undefined">
    <template v-if="logo">
      <img class="brand-on-light brand-logo" src="/logo-light.svg" alt="" :style="{ height: height + 'px' }" />
      <img class="brand-on-dark brand-logo" src="/logo-dark.svg" alt="" :style="{ height: height + 'px' }" />
    </template>
    <template v-else>
      <img class="block shrink-0" src="/icon.svg" alt="" :width="height" :height="height" />
      <span v-if="variant === 'compact'" class="truncate font-bold leading-none tracking-tight text-[var(--color-text)]" aria-hidden="true"
        :style="{ fontSize: textSize + 'px' }">{{ productName }}</span>
    </template>
  </component>
</template>

<style scoped>
/* A logo wider than its slot shrinks to fit, keeping its shape. */
.brand-logo {
  width: auto;
  max-width: 100%;
  min-width: 0;
  object-fit: contain;
  object-position: left center;
}
</style>

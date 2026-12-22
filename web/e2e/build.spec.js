import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll } from './helpers.js'

// The dev server reports v0.99.0, built from commit 3a656e0d…: the page says which build runs, in the
// sidebar where there is one and at the foot of Settings everywhere, the commit cut to 7 characters.
test('the page says which version and commit are running', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'build'), 'viewer')
  if (testInfo.project.name.endsWith('-desktop')) {
    await expect(page.getByTestId('build')).toHaveText('v0.99.0 · 3a656e0')
  } else {
    await expect(page.getByTestId('build')).toHaveCount(0)
  }
  await page.goto('/settings/profile')
  await expect(page.getByTestId('build-settings')).toHaveText('Running DevOpsWatchtower v0.99.0 · 3a656e0')
  await noSideScroll(page)
})

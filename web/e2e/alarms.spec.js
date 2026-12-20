import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

test('a firing alarm shows, an admin silences it, and the silence ends', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'alarms'))
  await nav(page, 'Alarms').click()
  const alarm = page.locator('[data-alarm="load-high/check-1"]')
  await expect(alarm).toBeVisible({ timeout: 15000 })
  // Rules have their own tab; the overview keeps the active alarms and silences.
  await page.getByRole('tab', { name: /Rules/ }).click()
  await expect(page.locator('[data-rule="server-silent"]')).toContainText('no push for 5m')
  await page.getByRole('tab', { name: 'Overview' }).click()
  await alarm.getByRole('button', { name: 'Silence' }).click()
  const reason = `test ${testInfo.project.name}`
  // The dialog opens filled in from the row, and previews what it will quiet.
  await expect(page.getByLabel('Rule to silence')).toHaveValue('load-high')
  await expect(page.getByTestId('silence-preview')).toContainText('check-1')
  await page.getByLabel('Reason').fill(reason)
  await page.getByRole('button', { name: 'Silence', exact: true }).last().click()
  await expect(page.getByTestId('notice')).toContainText('Silenced load-high on check-1')
  const silence = page.locator('[data-silence="load-high/check-1"]').filter({ hasText: reason })
  await expect(silence).toBeVisible()
  // A silenced alarm is listed apart from what is firing, and offers no incident.
  await expect(alarm.locator('[data-status]').first()).toHaveAttribute('data-status', 'silenced', { timeout: 15000 })
  await expect(alarm.getByRole('link', { name: /Open a status page incident/ })).toHaveCount(0)
  await silence.getByRole('button', { name: 'End' }).click()
  await expect(silence).toHaveCount(0)
  await noSideScroll(page)
})

test('a viewer sees alarms but cannot silence', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'alarm-viewer'), 'viewer')
  await nav(page, 'Alarms').click()
  await expect(page.locator('[data-alarm="load-high/check-1"]')).toBeVisible({ timeout: 15000 })
  await expect(page.getByRole('button', { name: /^(New silence|Silence)$/ })).toHaveCount(0)
})

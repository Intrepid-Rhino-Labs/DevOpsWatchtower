import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

// The dev server's check-1 reports "Check Bertha", the offline check-2 "Check Diana", and runner-1 web-1's
// source in capitals, which must not be shown.
test('a name a server reports shows with its source in text', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'names'), 'viewer')
  const row = page.getByTestId('fleet-row').filter({ hasText: 'Check Bertha' })
  await expect(row.getByRole('link', { name: 'Check Bertha' })).toHaveAttribute('href', '/hosts/check-1', { timeout: 20000 })
  await expect(row.getByTestId('source')).toHaveText('check-1')
  await expect(row.getByTestId('source')).toBeVisible()
  const offline = page.getByTestId('retired-row').filter({ hasText: 'Check Diana' })
  await page.getByTestId('retired').getByRole('button', { name: 'Offline' }).click()
  await expect(offline.getByTestId('source')).toHaveText('check-2')
  // Exact, since text otherwise matches in any case, and web-1 is a real host.
  await expect(page.getByText('WEB-1', { exact: true })).toHaveCount(0)
  await noSideScroll(page)

  await page.goto('/hosts/check-1')
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Check Bertha')
  await expect(page.getByTestId('source')).toHaveText('check-1')
  await noSideScroll(page)

  await page.goto('/hosts/runner-1')
  await expect(page.getByTestId('hidden-name')).toContainText('web-1 already goes by')
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('runner-1')

  await nav(page, 'Alarms').click()
  const alarm = page.locator('[data-alarm="load-high/check-1"]')
  await expect(alarm.getByRole('link', { name: 'Check Bertha' })).toBeVisible({ timeout: 15000 })
  await expect(alarm.getByTestId('source')).toHaveText('check-1')
  await page.getByRole('tab', { name: 'History' }).click()
  const past = page.getByRole('row').filter({ hasText: 'Check Bertha' }).first()
  await expect(past.getByTestId('source')).toHaveText('check-1')
  await noSideScroll(page)
})

// Saving a name the server reports would make it an admin's, which the public status page shows.
test('the rename field does not start with a name the server reports', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'rename'))
  await page.goto('/hosts/check-1')
  await page.getByRole('button', { name: 'Rename Check Bertha' }).click({ timeout: 20000 })
  const field = page.getByLabel('New name for Check Bertha')
  await expect(field).toHaveValue('')
  await expect(field).toHaveAttribute('placeholder', 'Check Bertha')
  const saved = page.waitForRequest((r) => r.url().endsWith('/api/v1/admin/names') && r.method() === 'PUT')
  await page.getByRole('button', { name: 'Save', exact: true }).click()
  expect((await saved).postDataJSON()).toEqual({ key: 'check-1', name: '' })
  await expect(page.getByRole('heading', { level: 1 })).toHaveText('Check Bertha')
})

test('tiles show the source too', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'tiles'), 'viewer')
  // The first fleet load can take more than 5 s on a slow machine running every browser at once.
  await expect(page.getByTestId('fleet-row').first()).toBeVisible({ timeout: 15000 })
  await page.evaluate(() => localStorage.setItem('watchtower.fleet-view', JSON.stringify('tiles')))
  await page.reload()
  const tile = page.getByTestId('fleet-tile').filter({ hasText: 'Check Bertha' })
  await expect(tile.getByTestId('source')).toHaveText('check-1', { timeout: 20000 })
  await expect(tile.getByTestId('source')).toBeVisible()
  await noSideScroll(page)
})

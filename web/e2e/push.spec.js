import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

test('a JSON push and an event show on the host page', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'push'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  const app = `app-${testInfo.project.name}-${Date.now()}`.toLowerCase()
  await page.getByLabel('App name').fill(app)
  await page.getByRole('button', { name: 'Make an app push token' }).click()
  const token = await page.getByTestId('secret').locator('code').textContent()
  await page.getByRole('button', { name: 'Done' }).click()
  expect(token).toMatch(/^wtt_/)

  const headers = { Authorization: `Bearer ${token}` }
  const now = Date.now() / 1000
  for (let i = 0; i < 5; i++) {
    const res = await page.request.post('/api/v1/push', {
      headers,
      data: { source: app, samples: [{ metric: 'demo.queue.depth', labels: { queue: 'runner' }, type: 'gauge', value: i + 1, ts: now - 60 + i * 10 }] },
    })
    expect(res.status()).toBe(200)
  }
  const ev = await page.request.post('/api/v1/events', { headers, data: { source: app, title: 'deploy 1.4.2', at_ms: Math.round((now - 30) * 1000) } })
  expect(ev.status()).toBe(200)

  await page.goto(`/hosts/${app}`)
  // A new app's first chart can take more than 5 s on a slow machine running every browser at once.
  await expect(page.locator('[data-chart="demo.queue.depth"] canvas')).toBeVisible({ timeout: 15000 })
  await expect(page.getByTestId('events')).toContainText('deploy 1.4.2')
  await noSideScroll(page)
})

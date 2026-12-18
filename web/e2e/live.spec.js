import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll } from './helpers.js'

test('the live view draws each new sample within 2 s', async ({ page }, testInfo) => {
  test.setTimeout(90000)
  await signIn(page, uniqueEmail(testInfo, 'live'))
  await page.getByRole('link', { name: 'web-1' }).click()
  await page.getByRole('link', { name: /^Live/ }).click()
  await expect(page.getByTestId('live-state')).toContainText('live')
  for (const name of ['CPU', 'Memory', 'Load', 'Network', 'Disk IO']) {
    await expect(page.locator(`[data-chart="${name}"] canvas`)).toBeVisible()
  }
  const latest = page.getByTestId('live-latest')
  const t0 = Number(await latest.getAttribute('data-t'))
  await expect.poll(async () => Number(await latest.getAttribute('data-t')), { timeout: 5000 }).toBeGreaterThan(t0)

  // Ten new samples, each timed from when the dev server made it to the frame after it was drawn. How
  // long they take to come depends on the machine; how late each is drawn is what is tested.
  await page.evaluate(() => (window.__liveDrawn = []))
  await expect.poll(() => page.evaluate(() => window.__liveDrawn.length), { timeout: 45000 }).toBeGreaterThanOrEqual(10)
  const drawn = await page.evaluate(() => window.__liveDrawn.slice(0, 10))
  const lags = drawn.map((d) => d.drawn - d.t).sort((a, b) => a - b)
  console.log(`${testInfo.project.name} sample to pixel ms: min ${lags[0]} median ${lags[5]} max ${lags[9]}`)
  expect(lags[9]).toBeLessThan(2000)
  await noSideScroll(page)
})

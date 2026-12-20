import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

test('a section folds to its heading, stays folded after a reload, and a filter opens it', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'fold'), 'viewer')
  const servers = page.locator('[data-group="servers"]')
  const row = servers.getByTestId('fleet-row').filter({ hasText: 'web-1' })
  const toggle = servers.getByRole('button', { name: 'servers', exact: true })
  await expect(row).toBeVisible({ timeout: 15000 })
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await expect(servers).toContainText('2 hosts')
  // Only the heading line is left.
  expect((await servers.boundingBox()).height).toBeLessThan(110)
  await noSideScroll(page)

  await page.reload()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false', { timeout: 15000 })
  // Other sections keep their own state.
  await expect(page.getByTestId('checks-card').getByRole('button', { name: 'Uptime checks' })).toHaveAttribute('aria-expanded', 'true')

  await page.getByLabel('Filter sources').fill('web-1')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(row.getByRole('link', { name: 'web-1' })).toBeVisible()
  await page.getByLabel('Filter sources').fill('')
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.press('Enter')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
})

test('a long section shows a page at a time', async ({ page }, testInfo) => {
  // 45 more hosts, copied from web-1 into a group of their own.
  await page.route('**/api/v1/fleet', async (route) => {
    const res = await route.fetch()
    const body = await res.json()
    const web = body.sources.find((s) => s.source === 'web-1')
    for (let i = 1; i <= 45; i++) body.sources.push({ ...web, source: `bulk-${String(i).padStart(2, '0')}`, group: 'bulk' })
    await route.fulfill({ response: res, json: body })
  })
  await signIn(page, uniqueEmail(testInfo, 'pages'), 'viewer')
  const bulk = page.locator('[data-group="bulk"]')
  const rows = bulk.getByTestId('fleet-row')
  const pager = bulk.getByTestId('pager')
  await expect(rows).toHaveCount(20, { timeout: 15000 })
  await expect(pager).toContainText('1–20 of 45')
  await expect(pager.getByRole('button', { name: 'Previous page' })).toHaveAttribute('aria-disabled', 'true')
  await pager.getByRole('button', { name: 'Next page' }).click()
  await pager.getByRole('button', { name: 'Next page' }).click()
  await expect(pager).toContainText('41–45 of 45')
  await expect(rows).toHaveCount(5)
  await noSideScroll(page)
  // A filter starts again at the first page, and one page needs no controls.
  await page.getByLabel('Filter sources').fill('bulk-0')
  await expect(rows).toHaveCount(9)
  await expect(pager).toHaveCount(0)
  await page.getByLabel('Filter sources').fill('')
  await expect(pager).toContainText('1–20 of 45')
  await page.screenshot({ path: testInfo.outputPath('fleet.png'), fullPage: true })
})

test('sections on the host, alarms and deployments pages fold, and charts come back', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'fold-pages'), 'viewer')
  const fold = async (name) => {
    const toggle = page.getByRole('button', { name, exact: true })
    await expect(toggle).toHaveAttribute('aria-expanded', 'true', { timeout: 15000 })
    await toggle.click()
    await expect(toggle).toHaveAttribute('aria-expanded', 'false')
    return toggle
  }
  await page.goto('/hosts/web-1')
  const canvas = page.locator('[data-chart="CPU"] canvas')
  await expect(canvas).toBeVisible({ timeout: 15000 })
  const before = (await canvas.boundingBox()).width
  const charts = await fold('Host metrics')
  // Loaded while folded, the charts still draw at full width when opened.
  await page.reload()
  await expect(charts).toHaveAttribute('aria-expanded', 'false', { timeout: 15000 })
  await charts.click()
  await expect(canvas).toBeVisible()
  await expect.poll(async () => Math.abs((await canvas.boundingBox()).width - before)).toBeLessThan(20)
  for (const name of ['Disks', 'Containers', 'Deployments in this window', 'Events in this window']) await fold(name)
  await noSideScroll(page)
  await page.screenshot({ path: testInfo.outputPath('host.png'), fullPage: true })
  await nav(page, 'Alarms').click()
  for (const name of ['Active', 'Last 24 hours', 'Silences']) await fold(name)
  await page.screenshot({ path: testInfo.outputPath('alarms.png'), fullPage: true })
  await nav(page, 'Deployments').click()
  for (const name of ['Running', 'Last 7 days', 'History by target']) await fold(name)
  await noSideScroll(page)
})

test('Settings sections fold, and the tokens come in pages, newest first', async ({ page }, testInfo) => {
  // 45 tokens, the API's lists by kind joined, so the newest is not first in the answer.
  await page.route('**/api/v1/admin/tokens', async (route) => {
    if (route.request().method() !== 'GET') return route.continue()
    const tokens = Array.from({ length: 45 }, (_, i) => ({ id: `t${i}`, kind: 'source', source: `host-${String(i).padStart(2, '0')}`, group: 'servers', created: 1790000000 + i, revoked: false }))
    await route.fulfill({ json: { tokens } })
  })
  await signIn(page, uniqueEmail(testInfo, 'fold-settings'))
  await page.goto('/settings/tokens')
  const rows = page.getByTestId('tokens').locator('[data-token]')
  const pager = page.getByRole('navigation', { name: 'Pages of tokens' })
  await expect(rows).toHaveCount(20, { timeout: 15000 })
  await expect(rows.first()).toContainText('host-44')
  await pager.getByRole('button', { name: 'Next page' }).click()
  await expect(rows.first()).toContainText('host-24')
  await noSideScroll(page)

  const toggle = page.getByRole('button', { name: 'Machine tokens', exact: true })
  await toggle.click()
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  // A filter opens it, from the first page.
  await page.getByLabel('Filter tokens').fill('host-0')
  await expect(toggle).toHaveAttribute('aria-expanded', 'true')
  await expect(rows).toHaveCount(10)
  await expect(pager).toHaveCount(0)

  // Each Settings page's first section folds, and stays so.
  for (const [path, name] of [['profile', 'Account'], ['people', 'Invite someone'], ['enrollment', 'Enroll a host'], ['hooks', 'Deploy hooks'], ['status', 'The page'], ['audit', 'Audit log']]) {
    await page.goto(`/settings/${path}`)
    const t = page.getByRole('button', { name, exact: true })
    await expect(t).toHaveAttribute('aria-expanded', 'true')
    await page.screenshot({ path: testInfo.outputPath(`${path}.png`), fullPage: true })
    await t.click()
    await page.reload()
    await expect(t).toHaveAttribute('aria-expanded', 'false')
    await noSideScroll(page)
  }
})

import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll } from './helpers.js'

// The page's links go to its subdomain (demo.localhost) or its path on the collector; either way the same
// token works at /status/demo/<path>, which every browser here can reach.
const linkIn = (mail, path) => `/status/demo/${path}?token=` + mail.Data.match(new RegExp(`/${path}\\?token=(\\S+)`))[1]

async function mailTo(page, email, contains) {
  let found
  await expect.poll(async () => {
    const res = await page.request.get(`/__test/mail?to=${encodeURIComponent(email)}&contains=${encodeURIComponent(contains)}`)
    if (!res.ok()) return ''
    found = await res.json()
    return found.Data
  }, { timeout: 15000 }).toContain(contains)
  return found
}

test('anyone sees the status page without signing in: components, history, planned maintenance, past incidents, feed', async ({ browser }) => {
  const ctx = await browser.newContext()
  const page = await ctx.newPage()
  await page.goto('/status/demo')
  await expect(page.getByTestId('status-title')).toHaveText('Demo')
  for (const name of ['Website', 'Web server', 'Servers', 'Billing']) {
    await expect(page.locator(`[data-component="${name}"]`)).toBeVisible()
  }
  // The check runs every 10 s; its first run, before the dev server listens, fails.
  await expect(async () => {
    await page.reload()
    await expect(page.locator('[data-component="Website"] [data-status="operational"]')).toBeVisible({ timeout: 1000 })
  }).toPass({ timeout: 25000 })
  await expect(page.locator('[data-component="Billing"] [data-testid="history"] > span')).toHaveCount(90)
  // Yesterday's resolved incident marks Billing's history and is listed.
  await expect(page.locator('[data-component="Billing"] [data-testid="history"] > span[data-state="degraded"]').first()).toBeAttached()
  await expect(page.getByTestId('recent-incident').filter({ hasText: 'Slow invoices' })).toBeVisible()
  await expect(page.getByTestId('upcoming').filter({ hasText: 'Database upgrade' })).toBeVisible()
  // A host's and a group's days have uptime from the hours they reported, not "no data".
  await expect(page.locator('[data-component="Web server"] [data-testid="history"] > span').last()).not.toHaveAttribute('data-state', 'unknown')
  await expect(page.locator('[data-component="Servers"] [data-testid="history"] > span').last()).not.toHaveAttribute('data-state', 'unknown')
  await expect(page.getByTestId('legend')).toContainText('No data')
  // Not signed in, so no dashboard around it.
  await expect(page.getByRole('navigation', { name: 'Main' })).toHaveCount(0)
  const feed = await page.request.get('/status/demo/feed.atom')
  expect(feed.headers()['content-type']).toContain('application/atom+xml')
  expect(await feed.text()).toContain('Slow invoices')
  expect((await page.request.get('/api/v1/status/nope')).status()).toBe(404)
  await noSideScroll(page)
  await ctx.close()
})

test('a visitor subscribes and confirms, gets the incident an admin opens, and unsubscribes from the email', async ({ page, browser }, testInfo) => {
  const visitor = uniqueEmail(testInfo, 'status-sub')
  const ctx = await browser.newContext()
  const pub = await ctx.newPage()
  await pub.goto('/status/demo')
  await pub.getByTestId('subscribe-open').click()
  await pub.getByLabel('Email to subscribe').fill(visitor)
  await pub.getByRole('button', { name: 'Subscribe', exact: true }).last().click()
  await expect(pub.getByTestId('subscribe-message')).toContainText(visitor)
  const confirm = await mailTo(pub, visitor, '/confirm?token=')
  await pub.goto(linkIn(confirm, 'confirm'))
  await expect(pub.getByTestId('link-result')).toContainText('Subscribed')

  // An admin opens an incident on Billing and emails the subscribers.
  const title = `Checkout errors ${testInfo.project.name} ${Date.now()}`
  await signIn(page, uniqueEmail(testInfo, 'status-admin'), 'admin')
  await page.goto('/settings/status')
  await page.getByLabel('Incident title').fill(title)
  await page.getByLabel('Impact').selectOption('major')
  await page.getByRole('checkbox', { name: 'Billing' }).check()
  await page.getByLabel('Incident message').fill('Some payments fail; we are on it.')
  await page.getByRole('button', { name: 'Open it' }).click()
  await expect(page.getByTestId('notice')).toContainText('Posted')
  await expect(page.locator(`[data-incident="${title}"]`)).toBeVisible()
  await noSideScroll(page)

  // The visitor sees it, and has it by email.
  await pub.goto('/status/demo')
  await expect(pub.getByTestId('active-incident').filter({ hasText: title })).toContainText('Some payments fail')
  await expect(pub.locator('[data-component="Billing"] [data-status="partial_outage"]')).toBeVisible()
  const news = await mailTo(pub, visitor, title)
  expect(news.Data).toContain('Affects: Billing')

  // Resolved, Billing is back to operational.
  const row = page.locator(`[data-incident="${title}"]`)
  await row.getByRole('button', { name: 'Post an update' }).click()
  await row.getByLabel('Update status').selectOption('resolved')
  await row.getByLabel('Update message').fill('Payments work again.')
  await row.getByRole('button', { name: 'Post', exact: true }).click()
  await expect(page.locator(`[data-incident="${title}"]`)).toHaveCount(0)

  // The unsubscribe link in the email works without signing in.
  await pub.goto(linkIn(news, 'unsubscribe'))
  await expect(pub.getByTestId('link-result')).toContainText('Unsubscribed')
  await ctx.close()
})

test('the recommended view lists the fleet by itself; what is taken off stays off until added back', async ({ page }, testInfo) => {
  // A fresh organization, so the other browsers' runs do not change this one's fleet.
  await signIn(page, uniqueEmail(testInfo, 'status-auto'), 'admin')
  await page.goto('/settings/organization')
  await page.getByLabel('New organization name').fill(`Picker ${testInfo.project.name} ${Date.now()}`)
  await page.getByRole('button', { name: 'Make it' }).click()
  await expect(page).toHaveURL(/\/$/)
  await page.goto('/settings/rules')
  await page.getByTestId('rules-yaml').fill('probes:\n  http:\n    - {name: shop, url: "https://example.com/", every: 60s}\n    - {name: api, url: "https://example.com/api", every: 60s}\n')
  await page.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByTestId('notice')).toContainText('Saved')

  await page.goto('/settings/status')
  const comps = page.getByTestId('components')
  await expect(comps.locator('[data-candidate="shop"]')).toBeVisible()
  await comps.getByTestId('recommended').click()
  await expect(page.getByTestId('notice')).toContainText('uptime checks and ECS services')
  await expect(comps.locator('[data-component="shop"]')).toContainText('listed automatically')
  await expect(comps.locator('[data-component="api"]')).toBeVisible()

  // Taken off, an automatic component stays off and its name goes in "Leave out".
  await comps.getByRole('button', { name: 'Take api off the page' }).click()
  await expect(comps.locator('[data-component="api"]')).toHaveCount(0)
  await expect(page.getByLabel('Leave out patterns')).toHaveValue('api')
  await page.reload()
  await expect(comps.locator('[data-component="api"]')).toHaveCount(0)
  await expect(comps.locator('[data-candidate="api"]')).toContainText('left out')

  // Added back from the fleet, with its own name on the page.
  await comps.locator('[data-candidate="api"]').click()
  await expect(comps.locator('[data-component="api"]')).toBeVisible()
  await expect(page.getByLabel('Leave out patterns')).toHaveValue('')
  await comps.getByLabel('Name of api on the page').fill('Public API')
  await comps.getByLabel('Name of api on the page').press('Tab')
  await expect(comps.locator('[data-component="Public API"]')).toBeVisible()
  // The name is the fleet's: the uptime checks table shows it too.
  await comps.getByTestId('sort').click()
  await expect(comps.locator('[data-component]').first()).toHaveAttribute('data-component', 'Public API')
  await noSideScroll(page)
  await page.goto('/')
  await expect(page.locator('[data-check="api"]')).toContainText('Public API', { timeout: 20000 })
})

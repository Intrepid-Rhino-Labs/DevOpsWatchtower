import { test, expect } from '@playwright/test'
import { uniqueEmail, noSideScroll } from './helpers.js'

// The second dev server gives each organization but the home one its own address (acme.localhost:7798),
// where its people sign in and its status page is /status. Chromium resolves *.localhost to this machine.
const home = 'http://localhost:7798'

async function signInAt(page, origin, email) {
  const res = await page.request.get(`${home}/__test/invite?email=${encodeURIComponent(email)}&role=admin`)
  const link = (await res.text()).replace(/^https?:\/\/[^/]+/, origin)
  await page.goto(link)
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByTestId('me')).toHaveText(email)
}

async function mailTo(page, email, contains) {
  let found
  await expect.poll(async () => {
    const res = await page.request.get(`${home}/__test/mail?to=${encodeURIComponent(email)}&contains=${encodeURIComponent(contains)}`)
    if (!res.ok()) return ''
    found = await res.json()
    return found.Data
  }, { timeout: 15000 }).toContain(contains)
  return found
}

test('an organization lives at its own address: its people sign in there, its page is /status, and the collector is home', async ({ page, browser }, testInfo) => {
  test.skip(!testInfo.project.name.startsWith('chromium'), 'only Chromium resolves *.localhost on every platform')
  const email = uniqueEmail(testInfo, 'hosts')
  await signInAt(page, home, email)
  // A new organization takes an address from its name, and the dashboard goes there.
  const name = `Hosts ${testInfo.project.name} ${Date.now()}`
  await page.goto(`${home}/settings/organization`)
  await page.getByLabel('New organization name').fill(name)
  await page.getByRole('button', { name: 'Make it' }).click()
  await expect(page).toHaveURL(/^http:\/\/hosts-[a-z0-9-]+\.localhost:7798\//)
  const addr = new URL(page.url()).origin

  // In development each address signs in by itself (a cookie cannot be shared under localhost): by email.
  if (await page.getByRole('heading', { name: /Sign in/ }).isVisible().catch(() => false)) {
    await page.getByRole('textbox').fill(email)
    await page.getByRole('button', { name: 'Email me a link' }).click()
    const mail = await mailTo(page, email, `${addr}/auth/link?token=`)
    await page.goto(mail.Data.match(/https?:\/\/\S+\/auth\/link\?token=\S+/)[0])
    await page.getByRole('button', { name: 'Continue' }).click()
  }
  await expect(page.getByTestId('me')).toHaveText(email)
  await page.goto(`${addr}/settings/organization`)
  await expect(page.getByLabel('Organization name', { exact: true })).toHaveValue(name)
  await expect(page.getByText(`${new URL(addr).host}/status`)).toBeVisible()

  // Its status page, published, is /status at its address, for anyone.
  await page.goto(`${addr}/settings/status`)
  await page.getByLabel('Status page title').fill('Hosts status')
  await page.getByLabel('Published').check()
  // The address shows before the page is published, so wait for the save itself.
  const saved = page.waitForResponse((r) => r.url().endsWith('/api/v1/admin/status/page') && r.request().method() === 'PUT')
  await page.getByRole('button', { name: 'Save' }).first().click()
  expect((await saved).status()).toBe(200)
  await expect(page.getByTestId('status-url')).toContainText('/status')
  const stranger = await browser.newPage()
  await stranger.goto(`${addr}/status`)
  await expect(stranger.getByTestId('status-title')).toHaveText('Hosts status')
  await expect(stranger.getByRole('navigation', { name: 'Main' })).toHaveCount(0)
  // Someone not in it cannot sign in at its address.
  const other = uniqueEmail(testInfo, 'hosts-other')
  await (await stranger.request.get(`${home}/__test/invite?email=${encodeURIComponent(other)}&role=admin`)).text()
  await stranger.goto(`${addr}/signin`)
  await stranger.getByRole('textbox').fill(other)
  await stranger.getByRole('button', { name: 'Email me a link' }).click()
  await expect(stranger.getByTestId('message')).toBeVisible()
  await stranger.waitForTimeout(500)
  const sent = await stranger.request.get(`${home}/__test/mail?to=${encodeURIComponent(other)}&contains=${encodeURIComponent(addr)}`)
  expect(sent.status()).toBe(404)
  await stranger.close()

  // The collector's own address is the home organization: its fleet, and its page at /status.
  await page.goto(`${home}/`)
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-1' })).toBeVisible()
  await page.goto(`${home}/status`)
  await expect(page.getByTestId('status-title')).toHaveText('Demo')
  await noSideScroll(page)
})

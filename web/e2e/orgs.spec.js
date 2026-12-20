import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

const settings = (page, section) => page.goto(`/settings/${section}`)

test('an admin makes an organization that starts empty, works in it, switches back and deletes it', async ({ page }, testInfo) => {
  const email = uniqueEmail(testInfo, 'orgs')
  await signIn(page, email, 'admin')
  // The home organization has the demo hosts.
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-1' })).toBeVisible()
  const name = `Acme ${testInfo.project.name} ${Date.now()}`
  await settings(page, 'organization')
  await page.getByLabel('New organization name').fill(name)
  await page.getByRole('button', { name: 'Make it' }).click()
  // A new organization: an empty fleet, and you its admin.
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByRole('heading', { name: 'Fleet', level: 1 })).toBeVisible()
  await expect(page.getByTestId('fleet-row')).toHaveCount(0)
  await expect(page.getByText('web-1')).toHaveCount(0)
  if (!testInfo.project.name.includes('phone')) {
    await expect(page.getByTestId('org-name')).toHaveText(name)
  }
  await settings(page, 'organization')
  await expect(page.locator(`[data-org="${name}"]`)).toContainText('working here')
  // Its own rules, checked before saving.
  // Rules that are slow to load can't be typed over before they arrive.
  let arrive
  const held = new Promise((resolve) => (arrive = resolve))
  await page.route('**/api/v1/admin/rules', async (route) => {
    if (route.request().method() === 'GET') await held
    await route.continue()
  })
  await settings(page, 'rules')
  await expect(page.getByTestId('rules-yaml')).not.toBeEditable()
  await expect(page.getByRole('button', { name: 'Start from an example' })).toHaveCount(0)
  arrive()
  await expect(page.getByTestId('rules-yaml')).toBeEditable()
  await page.getByRole('button', { name: 'Start from an example' }).click()
  await page.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByTestId('notice')).toContainText('Saved')
  await page.getByTestId('rules-yaml').fill('notify: [someone@example.com]\n')
  await page.getByRole('button', { name: 'Save' }).click()
  await expect(page.getByTestId('notice')).toContainText('notify')
  await nav(page, 'Alarms').click()
  await page.getByRole('tab', { name: /^Rules/ }).click()
  await expect(page.getByText('host-silent').first()).toBeVisible()
  await expect(page.getByRole('link', { name: 'Change them in Settings' })).toBeVisible()
  await noSideScroll(page)

  // Back home, the demo hosts are there again.
  await settings(page, 'organization')
  await page.locator('[data-org="Home"]').getByRole('button', { name: 'Switch' }).click()
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-1' })).toBeVisible()
  await settings(page, 'organization')
  await expect(page.getByRole('heading', { name: 'Delete this organization' })).toHaveCount(0)
  await page.locator(`[data-org="${name}"]`).getByRole('button', { name: 'Switch' }).click()
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByRole('heading', { name: 'Fleet', level: 1 })).toBeVisible()
  await expect(page.getByTestId('fleet-row')).toHaveCount(0)

  // Deleting it needs its name, and leaves you home.
  await settings(page, 'organization')
  await page.getByRole('button', { name: `Delete ${name}` }).click()
  await page.getByLabel('Organization name to confirm').fill(name)
  await page.getByTestId('confirm').click()
  await expect(page).toHaveURL(/\/$/)
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-1' })).toBeVisible()
  await settings(page, 'organization')
  await expect(page.locator(`[data-org="${name}"]`)).toHaveCount(0)
})

test('anyone can sign up for an organization, and its admin invites a viewer who sees only it', async ({ page, browser }, testInfo) => {
  const email = uniqueEmail(testInfo, 'signup')
  const name = `Signup ${testInfo.project.name} ${Date.now()}`
  await page.goto('/signin')
  await page.getByRole('link', { name: 'Make an organization' }).click()
  await page.getByLabel('Organization name').fill(name)
  await page.getByLabel('Your email').fill(email)
  await page.getByRole('button', { name: 'Email me a link' }).click()
  await expect(page.getByTestId('message')).toContainText(email)
  const mail = await (await page.request.get(`/__test/mail?to=${encodeURIComponent(email)}`)).json()
  const link = mail.Data.match(/https?:\/\/\S+\/auth\/link\?token=\S+/)[0]
  await page.goto(link.replace(/^https?:\/\/[^/]+/, ''))
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByTestId('me')).toHaveText(email)
  await expect(page.getByTestId('fleet-row')).toHaveCount(0)
  await settings(page, 'organization')
  await expect(page.getByLabel('Organization name', { exact: true })).toHaveValue(name)

  // The admin invites a viewer; the viewer lands in this organization and has no way into Home.
  const viewer = uniqueEmail(testInfo, 'signup-viewer')
  await settings(page, 'people')
  await page.getByLabel('Email to invite').fill(viewer)
  await page.getByRole('button', { name: 'Send invite' }).click()
  await expect(page.getByTestId('notice')).toContainText(viewer)
  const invite = await (await page.request.get(`/__test/mail?to=${encodeURIComponent(viewer)}`)).json()
  expect(invite.Data).toContain(name)
  const other = await browser.newPage()
  await other.goto(invite.Data.match(/https?:\/\/\S+\/auth\/link\?token=\S+/)[0].replace(/^https?:\/\/[^/]+/, ''))
  await other.getByRole('button', { name: 'Continue' }).click()
  await expect(other.getByTestId('me')).toHaveText(viewer)
  await expect(other.getByTestId('fleet-row')).toHaveCount(0)
  await other.goto('/settings/organization')
  await expect(other.locator('[data-org="Home"]')).toHaveCount(0)
  await expect(other.locator(`[data-org="${name}"]`)).toContainText('viewer')
  await other.close()

  // The admin makes the viewer an admin, then removes them.
  await page.reload()
  await page.getByLabel(`Role of ${viewer}`).selectOption('admin')
  await expect(page.getByTestId('notice')).toContainText('an admin')
  await expect(page.getByLabel(`Role of ${viewer}`)).toHaveValue('admin')
  await page.getByRole('button', { name: `Remove ${viewer}` }).click()
  await page.getByTestId('confirm').click()
  await expect(page.getByTestId('notice')).toContainText('is out of this organization')
  await expect(page.locator(`[data-person="${viewer}"]`)).toHaveCount(0)
  await noSideScroll(page)
})

import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll } from './helpers.js'

// The dev server offers a stand-in OpenID Connect provider called "Stand-in". Each test signs its own
// browser in there with a subject of its own, so parallel tests do not share a person.
async function providerSignIn(page, subject, amr = 'hwk,mfa') {
  const idp = await (await page.request.get('/__test/sso')).text()
  await page.goto(`${idp}/login?sub=${encodeURIComponent(subject)}&amr=${encodeURIComponent(amr)}`)
}

test('a person links their account, then a provider sign-in alone gets them in, with no step on a later visit', async ({ page, browser, baseURL }, testInfo) => {
  const email = uniqueEmail(testInfo, 'sso')
  const subject = `sub-${email}`
  await signIn(page, email, 'admin')
  await providerSignIn(page, subject)
  await page.goto('/settings/profile')
  const card = page.getByTestId('sso-link')
  await expect(card).toContainText('Not linked.')
  await card.getByRole('button', { name: 'Link your account' }).click()
  await expect(page.getByTestId('notice')).toContainText('Linked to Stand-in')
  await expect(card).toContainText('Linked to')
  await noSideScroll(page)

  // Another browser, signed in at the provider only: the sign-in page's button signs them in.
  const other = await browser.newContext({ baseURL })
  const tab = await other.newPage()
  await providerSignIn(tab, subject)
  await tab.goto('/signin')
  await tab.getByTestId('sso').click()
  await expect(tab.getByTestId('me').first()).toHaveText(email)

  // That browser signs out, and the next browser session opens the dashboard: in, with nothing to press.
  const state = await other.storageState()
  await other.close()
  const later = await browser.newContext({ baseURL, storageState: { ...state, cookies: state.cookies.filter((c) => c.name !== 'wt_session') } })
  const again = await later.newPage()
  await again.goto('/alarms')
  await expect(again).toHaveURL(/\/alarms$/)
  await expect(again.getByTestId('me').first()).toHaveText(email)
  await later.close()
})

test('an unlinked provider sign-in is refused, and a silent attempt without one falls back to the sign-in page once', async ({ page, baseURL }, testInfo) => {
  const email = uniqueEmail(testInfo, 'sso-unlinked')
  await providerSignIn(page, `nobody-${email}`)
  await page.goto('/signin')
  await page.getByTestId('sso').click()
  await expect(page).toHaveURL(/\/signin\?sso=unlinked/)
  await expect(page.getByRole('alert')).toContainText('No account here is linked')
  await expect(page.getByTestId('passkey')).toBeVisible()
  await noSideScroll(page)

  // A browser that linked before, with nobody signed in at the provider: the normal sign-in page, no loop.
  const context = page.context()
  await context.clearCookies()
  await context.addCookies([{ name: 'wt_sso_linked', value: '1', url: baseURL }])
  await page.goto('/hosts/web-1')
  await expect(page).toHaveURL(/\/signin\?next=%2Fhosts%2Fweb-1$/)
  await expect(page.getByRole('alert')).toHaveCount(0)
  await page.goto('/hosts/web-1')
  await expect(page).toHaveURL(/\/signin$/)
})

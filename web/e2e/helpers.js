import { expect, test } from '@playwright/test'

let n = 0
export const uniqueEmail = (testInfo, tag) => `${tag}-${testInfo.project.name}-${Date.now()}-${n++}@example.com`

// signIn uses an invite link the way a new person would: open it, press Continue, land on the fleet.
export async function signIn(page, email, role = 'admin') {
  const link = await (await page.request.get(`/__test/invite?email=${encodeURIComponent(email)}&role=${role}`)).text()
  await page.goto(link.replace(/^https?:\/\/[^/]+/, ''))
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByTestId('me')).toHaveText(email)
}

export async function noSideScroll(page) {
  // clientWidth, not innerWidth: an emulated phone zooms out to fit wide content, which hides the overflow
  // in innerWidth.
  const [sw, cw] = await page.evaluate(() => [document.documentElement.scrollWidth, document.documentElement.clientWidth])
  expect(sw, 'page scrolls sideways').toBeLessThanOrEqual(cw)
}

// nav clicks a link in the main navigation (the left rail, or the bottom tabs on a phone). Pages have
// other links with the same words, such as the fleet's "Alarms firing" tile.
export const nav = (page, name) => page.getByRole('navigation', { name: 'Main' }).getByRole('link', { name })

// settingsTab opens a Settings section from the tabs, by touch where the project emulates a phone. The tab
// row scrolls sideways there, and WebKit can send a mouse click's press to the tab and its release to the
// row behind it just after a scripted scroll, so nothing is clicked. Taps aren't split like that.
export async function settingsTab(page, name) {
  const tab = page.getByRole('navigation', { name: 'Settings sections' }).getByRole('link', { name })
  await (test.info().project.use.hasTouch ? tab.tap() : tab.click())
}

// turnTo goes through a paged section from its first page until item shows, and says whether it did.
export async function turnTo(section, item) {
  await expect(section.getByRole('listitem').first()).toBeVisible()
  const button = (name) => section.getByRole('button', { name })
  const more = async (name) => (await button(name).count()) > 0 && (await button(name).getAttribute('aria-disabled')) !== 'true'
  while (await more('Previous page')) await button('Previous page').click()
  while (!(await item.count())) {
    if (!(await more('Next page'))) return false
    await button('Next page').click()
  }
  return true
}

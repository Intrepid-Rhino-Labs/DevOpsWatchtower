import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

test('an invite link signs in, and an emailed link signs in again', async ({ page }, testInfo) => {
  const email = uniqueEmail(testInfo, 'link')
  await signIn(page, email, 'viewer')
  await page.getByRole('button', { name: 'Sign out' }).click()
  await expect(page).toHaveURL(/\/signin$/)

  await page.getByLabel('Or get a one-time link by email').fill(email)
  await page.getByRole('button', { name: 'Email me a link' }).click()
  await expect(page.getByTestId('message')).toContainText('If that address has an account')
  const mail = await (await page.request.get(`/__test/mail?to=${encodeURIComponent(email)}`)).json()
  const link = mail.Data.match(/https?:\/\/\S+\/auth\/link\?token=\S+/)[0]
  await page.goto(link.replace(/^https?:\/\/[^/]+/, ''))
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByTestId('me')).toHaveText(email)

  // The link worked once; opened again it is refused.
  await page.goto(link.replace(/^https?:\/\/[^/]+/, ''))
  await page.getByRole('button', { name: 'Continue' }).click()
  await expect(page.getByText('This link is used or expired')).toBeVisible()
})

test('fleet groups sources with their live numbers', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'fleet'))
  await expect(page.getByRole('heading', { name: 'Fleet' })).toBeVisible()
  const rows = page.getByTestId('fleet-row')
  // Other tests push app sources in parallel, so look for the dev server's three hosts rather than a count.
  for (const name of ['web-1', 'web-2', 'check-1']) {
    await expect(rows.filter({ hasText: name })).toHaveCount(1)
  }
  await expect(page.getByRole('heading', { name: 'checks', exact: true })).toBeVisible()
  await expect(page.getByRole('heading', { name: 'servers', exact: true })).toBeVisible()
  const web1 = rows.filter({ hasText: 'web-1' })
  await expect(web1.locator('[data-status="up"]')).toBeVisible()
  await expect(web1).toContainText('%')
  expect(await web1.locator('svg path').getAttribute('d')).toMatch(/^M[\d.]+,[\d.]+ L/)
  // The nearly full EFI partition is not the fullest disk.
  await expect(web1).not.toContainText('/boot/efi')
  await expect(web1.getByTestId('size')).toHaveText('t4g.xlarge · 4 vCPU · 8.0 GB · 100 GB disk')
  await noSideScroll(page)
})

test('host history draws every chart and switches range', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'host'))
  await page.getByRole('link', { name: 'web-1' }).click()
  await expect(page.getByRole('heading', { name: 'web-1' })).toBeVisible()
  await expect(page.getByText('Ubuntu 24.04.1 LTS')).toBeVisible()
  // The host's size: instance type, vCPUs and model, memory and disk, and each disk in its own row.
  await expect(page.getByTestId('specs')).toContainText('t4g.xlarge')
  await expect(page.getByTestId('specs')).toContainText('4 vCPU (Arm Neoverse N1)')
  await expect(page.getByTestId('specs')).toContainText('8.0 GB memory')
  await expect(page.getByTestId('disks').locator('[data-disk="/"]')).toContainText('100 GB')
  await expect(page.getByTestId('disks').locator('[data-disk="/boot/efi"]')).toContainText('boot')
  const table = page.getByTestId('containers')
  await expect(table.locator('[data-container]')).toHaveCount(3)
  await expect(table.locator('[data-container="worker"]')).toContainText('running')
  await expect(table.locator('[data-container="postgres"] td').nth(4)).toHaveText('2')
  for (const name of ['CPU', 'Load', 'Memory', 'Network', 'Disk IO', 'Disk space']) {
    await expect(page.locator(`[data-chart="${name}"] canvas`)).toBeVisible()
  }
  // Ranges are picked from the time picker; the choice is kept in the URL.
  const pick = async (label) => {
    await page.getByTestId('time-range').click()
    await page.getByRole('button', { name: label }).click()
    await expect(page.getByTestId('time-range')).toContainText(label)
  }
  await pick('Last 6 hours')
  await expect(page).toHaveURL(/from=now-6h/)
  await expect(page.locator('[data-chart="CPU"] canvas')).toBeVisible()
  await expect(page.getByTestId('tier')).toHaveCount(0)

  // Past 6 hours the charts come from the rollup tiers; the dev server holds 8 days.
  await pick('Last 7 days')
  await expect(page.getByTestId('tier')).toContainText('minute rollups')
  await expect(page.locator('[data-chart="CPU"] canvas')).toBeVisible()
  await pick('Last 1 year')
  await expect(page.getByTestId('tier')).toContainText('hour rollups')
  await noSideScroll(page)
})

test('the time controls zoom, step, compare and keep the window in the URL', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'time'))
  await page.goto('/hosts/web-1?from=now-3h&to=now')
  const cpu = page.locator('[data-chart="CPU"]')
  await expect(cpu.locator('canvas')).toBeVisible()
  await expect(page.getByTestId('time-range')).toContainText('Last 3h')

  if (!testInfo.project.name.endsWith('phone')) {
    // Dragging across a chart zooms every chart to that stretch, as a fixed window.
    // Raw mouse moves don't scroll, so bring the chart into view first.
    await cpu.locator('.u-over').scrollIntoViewIfNeeded()
    const box = await cpu.locator('.u-over').boundingBox()
    await page.mouse.move(box.x + box.width * 0.2, box.y + box.height / 2)
    await page.mouse.down()
    await page.mouse.move(box.x + box.width * 0.5, box.y + box.height / 2, { steps: 6 })
    await page.mouse.up()
    await expect(page).toHaveURL(/from=\d{13}&to=\d{13}/)
    const from = Number(new URL(page.url()).searchParams.get('from'))
    const to = Number(new URL(page.url()).searchParams.get('to'))
    expect(to - from).toBeGreaterThan(30 * 60000)
    expect(to - from).toBeLessThan(80 * 60000)

    // Earlier moves the window back by its own length.
    await page.getByRole('button', { name: 'Earlier' }).click()
    await expect.poll(() => Number(new URL(page.url()).searchParams.get('to'))).toBe(from)
    await page.goBack()
    await expect.poll(() => Number(new URL(page.url()).searchParams.get('to'))).toBe(to)
  }

  // A typed range: two hours ending an hour ago.
  await page.getByTestId('time-range').click()
  await page.getByLabel('From', { exact: true }).fill('now-3h')
  await page.getByLabel('To', { exact: true }).fill('now-1h')
  await page.getByRole('button', { name: 'Apply' }).click()
  await expect(page).toHaveURL(/from=now-3h&to=now-1h/)
  await expect(page.getByRole('button', { name: 'Later' })).toBeEnabled()

  // Comparing draws yesterday's lines too, named in the tooltip; the choice is in the URL.
  await page.getByLabel('Compare with').selectOption('1d')
  await expect(page).toHaveURL(/compare=1d/)
  await expect(cpu.locator('canvas')).toBeVisible()

  // t then - zooms out to twice the span.
  await page.locator('h1').click()
  await page.keyboard.press('t')
  await page.keyboard.press('-')
  await expect(page.getByTestId('time-range')).toContainText('Last 4h')
  await noSideScroll(page)
})

test('an admin makes codes and keys and revokes a token; a viewer sees none of it', async ({ page, browser }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'admin'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Enrollment' }).click()
  // Each opens an empty form in a dialog, and shows what it made in another, with its command.
  await page.getByRole('button', { name: 'Make an enrollment code' }).click()
  const codeForm = page.getByRole('dialog', { name: 'New enrollment code' })
  await expect(codeForm.getByLabel('Group for the enrollment code')).toHaveValue('')
  await codeForm.getByLabel('Group for the enrollment code').fill('servers')
  await codeForm.getByRole('button', { name: 'Make the code' }).click()
  const madeCode = page.getByRole('dialog', { name: 'Enrollment code for servers' })
  await expect(madeCode.getByTestId('secret').locator('code')).toHaveText(/^[A-Z2-9]{5}(-[A-Z2-9]{5}){3}$/)
  await madeCode.getByLabel('Host name for the command').fill('web-9')
  await expect(madeCode).toContainText('--source web-9')
  await madeCode.getByRole('button', { name: 'Done' }).click()
  await page.getByRole('button', { name: 'Make an enrollment code' }).click()
  await expect(codeForm.getByLabel('Group for the enrollment code')).toHaveValue('')
  await codeForm.getByRole('button', { name: 'Cancel' }).click()
  await page.getByRole('button', { name: 'Make a group key' }).click()
  const keyForm = page.getByRole('dialog', { name: 'New group key' })
  await expect(keyForm.getByLabel('Group for the key')).toHaveValue('')
  await keyForm.getByLabel('Group for the key').fill('checks')
  await keyForm.getByRole('button', { name: 'Make the key' }).click()
  const madeKey = page.getByRole('dialog', { name: 'Group key for checks' })
  await expect(madeKey.getByTestId('secret').locator('code')).toHaveText(/^wtg_/)
  await expect(madeKey).toContainText('WATCHTOWER_GROUP_KEY=wtg_')
  await madeKey.getByRole('button', { name: 'Done' }).click()

  // Enroll a Mac: one command with a fresh code that fetches the collector's own installer.
  await page.getByTestId('enroll-a-mac').click()
  const mac = page.getByTestId('enroll-mac')
  await mac.getByLabel('Name for the Mac').fill('Tester-Mac')
  await mac.getByRole('button', { name: 'Make the install command' }).click()
  await expect(mac.locator('pre')).toHaveText(/^curl -fsSL http:\/\/localhost:7799\/api\/v1\/agent\/install-macos\.sh -o \/tmp\/watchtower-install\.sh && sudo WATCHTOWER_CODE=[A-Z2-9]{5}(-[A-Z2-9]{5}){3} WATCHTOWER_SOURCE=tester-mac sh \/tmp\/watchtower-install\.sh$/)
  await expect(mac).toContainText('Waiting for the Mac')
  const installer = await page.request.get('/api/v1/agent/install-macos.sh')
  expect(installer.status()).toBe(200)
  expect(await installer.text()).toContain("'Darwin arm64') name='watchtower-agent_v0.99.0_darwin_arm64.tar.gz'")
  await page.keyboard.press('Escape')

  await noSideScroll(page)
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  const name = `minter-${testInfo.project.name}-${Date.now()}`
  await page.getByRole('tab', { name: 'Minter' }).click()
  await page.getByLabel('Minter name').fill(name)
  await page.getByRole('button', { name: 'Make a minter token' }).click()
  await expect(page.getByTestId('secret').locator('code')).toHaveText(/^wtm_/)
  await page.getByRole('button', { name: 'Done' }).click()
  const row = page.locator(`[data-token="${name}"]`)
  await row.getByRole('button', { name: 'Revoke' }).click()
  // Revoking asks first.
  await page.getByTestId('confirm').click()
  await expect(row).toContainText('revoked')
  await noSideScroll(page)

  const viewer = await browser.newPage()
  await signIn(viewer, uniqueEmail(testInfo, 'viewer'), 'viewer')
  await nav(viewer, 'Settings').click()
  await expect(viewer.getByRole('heading', { name: 'Your passkeys' })).toBeVisible()
  await expect(viewer.getByRole('heading', { name: 'Machine tokens' })).toHaveCount(0)
  // The admin sections are not offered, and a link to one lands on the viewer's profile.
  await expect(viewer.getByRole('link', { name: 'Tokens' })).toHaveCount(0)
  await viewer.goto('/settings/tokens')
  await expect(viewer).toHaveURL(/\/settings\/profile$/)
  await expect(viewer.getByRole('heading', { name: 'Your passkeys' })).toBeVisible()
  await viewer.close()
})

test('a passkey is added and then signs in', async ({ page }, testInfo) => {
  test.skip(testInfo.project.name.startsWith('firefox') || testInfo.project.name.startsWith('webkit'),
    'Playwright offers a virtual authenticator only in Chromium, through the DevTools protocol')
  const cdp = await page.context().newCDPSession(page)
  await cdp.send('WebAuthn.enable')
  await cdp.send('WebAuthn.addVirtualAuthenticator', {
    options: { protocol: 'ctap2', transport: 'internal', hasResidentKey: true, hasUserVerification: true, isUserVerified: true },
  })
  const email = uniqueEmail(testInfo, 'passkey')
  await signIn(page, email)
  await nav(page, 'Settings').click()
  await page.getByRole('button', { name: 'Add a passkey' }).click()
  await expect(page.getByTestId('notice')).toHaveText('Passkey added.')
  await page.getByRole('button', { name: 'Sign out' }).click()
  await page.getByTestId('passkey').click()
  await expect(page.getByTestId('me')).toHaveText(email)
})

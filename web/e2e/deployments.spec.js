import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav, settingsTab, turnTo } from './helpers.js'

// startDeployment opens a deployment window as the signed-in admin, as the dashboard's own requests do.
async function startDeployment(page, body) {
  const origin = new URL(page.url()).origin
  const res = await page.request.post('/api/v1/deployments', { data: body, headers: { Origin: origin } })
  expect(res.status()).toBe(201)
  return res.json()
}

test('email choices save, and the alarms page lists who gets each kind', async ({ page }, testInfo) => {
  const email = uniqueEmail(testInfo, 'mail')
  await signIn(page, email, 'viewer')
  await nav(page, 'Settings').click()
  const box = page.getByTestId('email-me')
  await expect(box.getByLabel('Alarms')).not.toBeChecked()
  await expect(box.getByLabel('Deployment started')).not.toBeChecked()
  await box.getByLabel('Deployment finished').check()
  await expect(page.getByTestId('notice')).toHaveText('Email choices saved.')
  await page.reload()
  await expect(page.getByTestId('email-me').getByLabel('Deployment finished')).toBeChecked()
  await expect(page.getByTestId('email-me').getByLabel('Alarms')).not.toBeChecked()
  await noSideScroll(page)

  await nav(page, 'Alarms').click()
  await page.getByRole('tab', { name: 'Who gets mail' }).click()
  const ends = page.getByTestId('recipients').locator('[data-kind="deploy_end"]')
  await turnTo(ends, ends.getByRole('listitem').filter({ hasText: email }))
  await expect(ends.getByRole('listitem').filter({ hasText: email })).toContainText('own choice')
  // Every page of the alarms list: ops@example.com is on one of them, and this person on none.
  const alarms = page.getByTestId('recipients').locator('[data-kind="alarms"]')
  expect(await turnTo(alarms, alarms.getByRole('listitem').filter({ hasText: email }))).toBe(false)
  await turnTo(alarms, alarms.getByRole('listitem').filter({ hasText: 'ops@example.com' }))
  await expect(alarms.getByRole('listitem').filter({ hasText: 'ops@example.com' })).toContainText('rules file')
  await noSideScroll(page)
})

test('a running deployment shows with its deadline, an admin extends it, and charts shade it', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deploy'))
  const target = `site-${testInfo.project.name}-${Date.now()}`
  const d = await startDeployment(page, { target, scope: { sources: ['web-2'] }, estimate_seconds: 900, version: 'v9.9.9' })
  await nav(page, 'Deployments').click()
  const row = page.locator(`[data-deployment="${target}"]`)
  await expect(row).toContainText('v9.9.9')
  const deadline = row.getByTestId('deadline')
  await expect(deadline).toContainText('15 min left')
  await row.getByRole('button', { name: 'Extend 10 min' }).click()
  await expect(page.getByTestId('notice')).toHaveText(`Extended ${target} by 10 minutes.`)
  await expect(deadline).toContainText('25 min left')
  const after = await (await page.request.get(`/api/v1/deployments?target=${target}`)).json()
  expect(after.deployments[0].deadline_ms).toBe(d.deadline_ms + 600000)
  await noSideScroll(page)

  await page.goto('/hosts/web-2')
  await expect(page.locator('[data-chart="CPU"] canvas')).toBeVisible()
  await expect(page.locator('[data-chart="CPU"]')).toHaveAttribute('data-bands', /^[1-9]/)
  await expect(page.getByTestId('windows')).toContainText(target)

  // Live, it says so while it settles.
  const origin = new URL(page.url()).origin
  const live = await page.request.post(`/api/v1/deployments/${d.id}/live`, { headers: { Origin: origin } })
  expect(live.status()).toBe(200)
  await page.goto('/deployments')
  await expect(page.locator(`[data-deployment="${target}"]`).getByTestId('live')).toHaveText('live, settling')

  // Done, it moves to the history for its target with the defaults it was run with.
  const done = await page.request.post(`/api/v1/deployments/${d.id}/done`, { data: { outcome: 'rolled-back' }, headers: { Origin: origin } })
  expect(await done.json()).toEqual({ state: 'failed' })
  await page.goto('/deployments')
  const history = page.locator(`[data-target="${target}"]`)
  await expect(history).toContainText('failed, rolled-back')
  await expect(history.getByTestId('learned')).toContainText('Expects 15 min, settles over 2 min: defaults until 5 have finished (1 so far)')
  await expect(page.locator(`[data-deployment="${target}"]`)).toHaveCount(0)
  await noSideScroll(page)
})

test('a finished deployment lists an alarm that fired and cleared while it ran', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deploy-alarms'))
  const headers = { Origin: new URL(page.url()).origin }
  const app = `noisy-${testInfo.project.name}-${Date.now()}`
  const { token } = await (await page.request.post('/api/v1/admin/app-tokens', { data: { name: app }, headers })).json()
  const { id } = await startDeployment(page, { target: app, scope: { sources: [app] }, estimate_seconds: 900 })
  // load-high fires while the last minute's average load is over 10.
  const push = async (values, from) => {
    const samples = values.map((value, i) => ({ metric: 'host.load.1', type: 'gauge', value, ts: from + i }))
    const res = await page.request.post('/api/v1/push', { data: { source: app, samples }, headers: { Authorization: `Bearer ${token}` } })
    expect(res.status()).toBe(200)
  }
  const states = async () => (await (await page.request.get('/api/v1/alarms')).json()).history.filter((h) => h.source === app).map((h) => h.state)
  const now = Math.floor(Date.now() / 1000)
  await push([50], now - 20)
  await expect.poll(states, { timeout: 15000 }).toEqual(['firing'])
  await push(Array(10).fill(0), now - 19)
  await expect.poll(states, { timeout: 15000 }).toEqual(['resolved', 'firing'])
  const done = await page.request.post(`/api/v1/deployments/${id}/done`, { data: { outcome: 'succeeded' }, headers })
  expect(done.status()).toBe(200)

  await page.goto('/deployments')
  const alarms = page.locator(`[data-target="${app}"]`).getByTestId('alarms')
  await alarms.getByText('1 fired', { exact: true }).click()
  await expect(alarms.getByRole('listitem')).toContainText(`load-high on ${app} fired`)
  await expect(alarms.getByRole('listitem')).toContainText('cleared')
  await noSideScroll(page)
})

test('a viewer sees deployments but cannot extend them', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deploy-admin'))
  const target = `view-${testInfo.project.name}-${Date.now()}`
  await startDeployment(page, { target, scope: { groups: ['servers'] } })
  await page.getByRole('button', { name: 'Sign out' }).click()
  await signIn(page, uniqueEmail(testInfo, 'deploy-viewer'), 'viewer')
  await nav(page, 'Deployments').click()
  await expect(page.locator(`[data-deployment="${target}"]`)).toBeVisible()
  await expect(page.getByRole('button', { name: 'Extend 10 min' })).toHaveCount(0)
})

test('a source that said goodbye is listed as retired, not as down', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'retired'), 'viewer')
  const retired = page.getByTestId('retired-row').filter({ hasText: 'check-2' })
  await expect(retired).toContainText('spot-interruption')
  await expect(retired).toContainText('checks')
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'check-2' })).toHaveCount(0)
  await noSideScroll(page)
})

test('an admin makes a deploy token in Settings', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deploy-token'))
  await nav(page, 'Settings').click()
  await settingsTab(page, 'Tokens')
  await page.getByRole('button', { name: 'New token' }).click()
  const name = `ci-${testInfo.project.name}-${Date.now()}`
  await page.getByRole('tab', { name: 'Deploy' }).click()
  await page.getByLabel('Deploy tool name').fill(name)
  await page.getByRole('button', { name: 'Make a deploy token' }).click()
  await expect(page.getByRole('dialog', { name: `Deploy token ${name}` }).getByTestId('secret')).toBeVisible()
  const token = (await page.getByTestId('secret').locator('code').textContent()).trim()
  await page.getByRole('button', { name: 'Done' }).click()
  expect(token).toMatch(/^wtd_/)
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('deploy')
  // The token works on the deployments API.
  const res = await page.request.get('/api/v1/deployments', { headers: { Authorization: `Bearer ${token}` } })
  expect(res.status()).toBe(200)
  await noSideScroll(page)
})

test('a new token is made in a dialog that opens empty, and its secret shows in a dialog of its own', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'token-dialog'))
  await nav(page, 'Settings').click()
  await settingsTab(page, 'Tokens')
  await page.getByRole('button', { name: 'New token' }).click()
  const form = page.getByRole('dialog', { name: 'New token' })
  await expect(form.getByRole('tab', { name: 'App push' })).toHaveAttribute('aria-selected', 'true')
  await expect(form.getByLabel('App name')).toHaveValue('')
  await expect(form.getByLabel('App name')).toBeFocused()
  // A refusal stays in the form, with what was typed.
  await form.getByRole('tab', { name: 'Deploy' }).click()
  await form.getByLabel('Deploy tool name').fill('Not A Name')
  await form.getByRole('button', { name: 'Make a deploy token' }).click()
  await expect(form.getByTestId('form-error')).toBeVisible()
  await expect(form.getByLabel('Deploy tool name')).toHaveValue('Not A Name')
  const name = `dialog-${testInfo.project.name}-${Date.now()}`
  await form.getByLabel('Deploy tool name').fill(name)
  await form.getByRole('button', { name: 'Make a deploy token' }).click()
  await expect(form).toBeHidden()
  const shown = page.getByRole('dialog', { name: `Deploy token ${name}` })
  await expect(shown.getByTestId('secret').locator('code')).toHaveText(/^wtd_/)
  // A click outside does not lose it; Done does close it.
  await page.mouse.click(5, 5)
  await expect(shown).toBeVisible()
  await shown.getByRole('button', { name: 'Done' }).click()
  await expect(shown).toBeHidden()
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('deploy')
  // Opened again, the form is empty and back on the first kind.
  await page.getByRole('button', { name: 'New token' }).click()
  await expect(form.getByRole('tab', { name: 'App push' })).toHaveAttribute('aria-selected', 'true')
  await expect(form.getByLabel('App name')).toHaveValue('')
  await form.getByRole('tab', { name: 'Deploy' }).click()
  await expect(form.getByLabel('Deploy tool name')).toHaveValue('')
  await expect(form.getByTestId('form-error')).toHaveCount(0)
  await noSideScroll(page)
})

test('an admin adds a deploy hook, sees its secret once, and a running deployment shows how it answered', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deploy-hook'))
  await nav(page, 'Settings').click()
  await settingsTab(page, 'Deploy hooks')
  const target = `hooked-${testInfo.project.name}-${Date.now()}`
  await page.getByRole('button', { name: 'New hook' }).click()
  const form = page.getByRole('dialog', { name: 'New hook' })
  await expect(form.getByLabel('Target')).toHaveValue('')
  await expect(form.getByLabel('Target')).toBeFocused()
  // A refusal stays in the form, with what was typed.
  await form.getByLabel('Target').fill(target)
  await form.getByLabel('URL').fill('ftp://hook.invalid/watchtower')
  await form.getByRole('button', { name: 'Add hook' }).click()
  await expect(form.getByTestId('form-error')).toBeVisible()
  await expect(form.getByLabel('Target')).toHaveValue(target)
  // Nothing answers at this address, so calls of it time out.
  await form.getByLabel('URL').fill('https://hook.invalid/watchtower')
  await form.getByLabel('Timeout in seconds').fill('1')
  await form.getByRole('button', { name: 'Add hook' }).click()
  await expect(form).toBeHidden()
  const shown = page.getByRole('dialog', { name: `Signing secret for ${target}'s hook` })
  expect((await shown.getByTestId('secret').locator('code').textContent()).trim()).toMatch(/^whs_/)
  await shown.getByRole('button', { name: 'Done' }).click()
  await page.getByRole('button', { name: 'New hook' }).click()
  await expect(form.getByLabel('Target')).toHaveValue('')
  await expect(form.getByLabel('URL')).toHaveValue('')
  await form.getByRole('button', { name: 'Cancel' }).click()
  const row = page.getByTestId('hooks').locator('tr').filter({ hasText: target })
  await expect(row).toContainText('https://hook.invalid/watchtower')
  await expect(row).toContainText('go ahead')
  await row.getByRole('button', { name: 'Test' }).click()
  await expect(page.getByTestId('notice')).toContainText('did not answer')
  await noSideScroll(page)

  await startDeployment(page, { target, scope: { sources: ['web-2'] }, estimate_seconds: 900 })
  await nav(page, 'Deployments').click()
  await expect(page.locator(`[data-deployment="${target}"]`).getByTestId('hooks')).toContainText('hook.invalid: unreachable, went ahead', { timeout: 15000 })

  await nav(page, 'Settings').click()
  await settingsTab(page, 'Deploy hooks')
  await page.getByTestId('hooks').locator('tr').filter({ hasText: target }).getByRole('button', { name: 'Delete' }).click()
  await page.getByTestId('confirm').click()
  await expect(page.getByTestId('notice')).toContainText(`Deleted ${target}'s hook`)
})

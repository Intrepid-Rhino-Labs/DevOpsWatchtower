import { test, expect } from '@playwright/test'
import { signIn, uniqueEmail, noSideScroll, nav } from './helpers.js'

test('apps and uptime checks show what they push, not machine numbers', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'apps'), 'viewer')
  // The dev server's demo-api pushes two queue depths and a request counter every 10 s.
  const app = page.locator('[data-app="demo-api"]')
  await expect(app).toContainText('demo.queue.depth', { timeout: 15000 })
  await expect(app).toContainText('queue=runner')
  await expect(app).toContainText('demo.requests')
  // A gauge named for when something ran, in Unix seconds, reads as how long ago, never as a number like 1.8G.
  const ran = app.locator('tr', { hasText: 'demo.job_ran' })
  await expect(ran).toContainText(/2m ago$/)
  await expect(ran).not.toContainText(/\d\.\dG\b/)
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'demo-api' })).toHaveCount(0)
  // Its probe of its own health page passes.
  const check = page.getByTestId('checks-card').locator('[data-check="healthz"]')
  await expect(check).toContainText('passing', { timeout: 20000 })
  await expect(check).toContainText('200')
  await noSideScroll(page)
})

test('an admin marks a group on-demand, and its stopped hosts fold into its card', async ({ page, browser }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'on-demand'))
  const runners = page.locator('[data-group="runners"]')
  await expect(runners).toContainText('runner-1')
  // Every project marks it; none unmarks it, so parallel runs agree. The Go tests cover turning it off.
  const box = runners.getByLabel('On-demand')
  if (!(await box.isChecked())) await box.check()
  await expect(runners.getByTestId('on-demand')).toBeVisible()
  await expect(runners).toContainText('1 running, 1 stopped')
  // runner-2 stopped with a goodbye: it is in the group's stopped list, not the Offline list.
  await expect(page.getByTestId('retired').getByTestId('retired-row').filter({ hasText: 'runner-2' })).toHaveCount(0)
  await runners.getByTestId('stopped').locator('summary').click()
  await expect(runners.getByTestId('retired-row').filter({ hasText: 'runner-2' })).toContainText('offline')
  // A host stopped outside an on-demand group stays in the Offline list, folded until it is opened.
  await page.getByTestId('retired').getByRole('button', { name: 'Offline' }).click()
  await expect(page.getByTestId('retired').getByTestId('retired-row').filter({ hasText: 'check-2' })).toBeVisible()
  await noSideScroll(page)

  const viewer = await browser.newPage()
  await signIn(viewer, uniqueEmail(testInfo, 'on-demand-viewer'), 'viewer')
  const seen = viewer.locator('[data-group="runners"]')
  await expect(seen.getByTestId('on-demand')).toBeVisible()
  await expect(seen.getByLabel('On-demand')).toHaveCount(0)
  await viewer.close()
})

test('an admin marks a host as must stay up, on its page, and the fleet says so', async ({ page, browser }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'must-stay'))
  await page.goto('/hosts/web-2')
  // Every project marks it; none unmarks it, so parallel runs agree. The Go tests cover turning it off.
  const box = page.getByLabel('Must stay up')
  if (!(await box.isChecked())) {
    await box.check()
    await expect(page.getByTestId('host-said')).toContainText('must stay up')
  }
  await expect(page.getByTestId('must-stay')).toBeVisible()
  // It is reporting, so there is nothing to remove.
  await expect(page.getByTestId('remove-host')).toHaveCount(0)
  await noSideScroll(page)
  await page.goto('/')
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-2' }).getByTestId('must-stay')).toBeVisible()
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'web-1' }).getByTestId('must-stay')).toHaveCount(0)
  await noSideScroll(page)

  const viewer = await browser.newPage()
  await signIn(viewer, uniqueEmail(testInfo, 'must-stay-viewer'), 'viewer')
  await viewer.goto('/hosts/web-2')
  await expect(viewer.getByTestId('must-stay')).toBeVisible()
  await expect(viewer.getByLabel('Must stay up')).toHaveCount(0)
  await viewer.close()
})

test('ECS services read from AWS show their tasks, size and use, and have their own page', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'ecs'), 'viewer')
  const worker = page.locator('[data-service="ecs-service:demo-worker"]')
  await expect(worker).toContainText('1 of 2')
  await expect(worker).toContainText('0.25 vCPU · 512 MB · fargate')
  await expect(worker.locator('[data-status="up"]')).toBeVisible()
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'demo-worker' })).toHaveCount(0)
  await noSideScroll(page)

  await worker.getByRole('link', { name: 'demo-worker', exact: true }).click()
  await expect(page).toHaveURL(/\/hosts\/ecs-service:demo-worker/)
  await expect(page.locator('[data-chart="ecs.service.cpu_utilization"] canvas')).toBeVisible()
  await expect(page.locator('[data-chart="ecs.service.info"]')).toHaveCount(0)
  await expect(page.getByRole('link', { name: /^Live/ })).toHaveCount(0)
  await noSideScroll(page)
})

test('standalone ECS tasks show by cluster with their tags, and stopped ones with how they ended', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'tasks'), 'viewer')
  const cluster = page.locator('[data-cluster="demo-computers"]')
  await expect(cluster).toContainText('3 running')
  await expect(cluster.getByTestId('task-row')).toHaveCount(4) // three running, one provisioning
  await expect(cluster.locator('[data-task="3f2a9c01d4e5"]')).toContainText('computer=c-101')
  await expect(cluster.locator('[data-task="3f2a9c01d4e5"]')).toContainText('1 vCPU · 2.0 GB')
  await cluster.getByLabel('Filter demo-computers tasks').fill('c-102')
  await expect(cluster.getByTestId('task-row')).toHaveCount(1)
  await cluster.getByLabel('Filter demo-computers tasks').fill('')
  await cluster.getByTestId('stopped-tasks').locator('summary').click()
  const failed = cluster.locator('[data-testid="stopped-task-row"][data-task="a7b8c9d0e1f2"]')
  await expect(failed).toContainText('EssentialContainerExited')
  await expect(failed.locator('td').nth(4)).toHaveText('1')
  await expect(failed.locator('[data-status="failed"]')).toBeVisible()
  await expect(cluster.locator('[data-testid="stopped-task-row"][data-task="0f1e2d3c4b5a"] [data-status="done"]')).toBeVisible()
  // The cluster's counts are not mistaken for an app.
  await expect(page.locator('[data-app="demo-computers"]')).toHaveCount(0)
  await noSideScroll(page)
})

test('task-mode agent numbers join their task: use now, peaks after it stops, and its own page', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'task-mode'), 'viewer')
  const cluster = page.locator('[data-cluster="demo-computers"]')
  const running = cluster.locator('[data-task="3f2a9c01d4e5"]')
  await expect(running.getByTestId('task-cpu')).toContainText('42%')
  await cluster.getByTestId('stopped-tasks').locator('summary').click()
  await expect(cluster.locator('[data-testid="stopped-task-row"][data-task="a7b8c9d0e1f2"]').getByTestId('task-peak-cpu')).toContainText('97%')
  // The computer's own source is not an app card, and not in the hosts.
  await expect(page.locator('[data-app="computer-c-101"]')).toHaveCount(0)
  await expect(page.getByTestId('fleet-row').filter({ hasText: 'computer-c-101' })).toHaveCount(0)
  await running.getByRole('link', { name: '3f2a9c01d4e5' }).click()
  await expect(page).toHaveURL(/\/hosts\/computer-c-101/)
  await expect(page.locator('[data-chart="task.cpu.utilization"] canvas')).toBeVisible({ timeout: 20000 })
  await noSideScroll(page)
})

test('an admin makes a read token that lists the fleet and nothing else', async ({ page, request }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'reader'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  await page.getByRole('tab', { name: 'Read' }).click()
  const name = `coverage-${testInfo.project.name}-${Date.now()}`
  await page.getByLabel('Reader name').fill(name)
  await page.getByRole('button', { name: 'Make a read token' }).click()
  const token = (await page.getByTestId('secret').locator('code').textContent()).trim()
  await page.getByRole('button', { name: 'Done' }).click()
  expect(token).toMatch(/^wtr_/)
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('read')
  // The request fixture carries no session cookie, so only the token speaks.
  const headers = { Authorization: `Bearer ${token}` }
  expect((await request.get('/api/v1/fleet', { headers })).status()).toBe(200)
  expect((await request.get('/api/v1/alarms', { headers })).status()).toBe(403)
})

test('an admin makes a read token kept to one deployment target', async ({ page, request }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'deployreader'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  await page.getByRole('tab', { name: 'Read' }).click()
  const name = `computers-${testInfo.project.name}-${Date.now()}`
  await page.getByLabel('Reader name').fill(name)
  await page.getByLabel('Sources').uncheck()
  await page.getByLabel('Deployments').check()
  await page.getByLabel('Deployment targets').fill('agents-api')
  await page.getByRole('button', { name: 'Make a read token' }).click()
  const token = (await page.getByTestId('secret').locator('code').textContent()).trim()
  await page.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('deployments of agents-api')
  const headers = { Authorization: `Bearer ${token}` }
  expect((await request.get('/api/v1/deployments?target=agents-api&state=running', { headers })).status()).toBe(200)
  expect((await request.get('/api/v1/deployments?target=other', { headers })).status()).toBe(403)
  expect((await request.get('/api/v1/fleet', { headers })).status()).toBe(403)
  await noSideScroll(page)
})

test('an admin makes a read token kept to one source group, that reads its sources and their alarms', async ({ page, request }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'groupreader'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  await page.getByRole('tab', { name: 'Read' }).click()
  const name = `servers-${testInfo.project.name}-${Date.now()}`
  await page.getByLabel('Reader name').fill(name)
  await page.getByLabel('Alarms').check()
  await page.getByLabel('Source groups').fill('servers')
  await page.getByRole('button', { name: 'Make a read token' }).click()
  const token = (await page.getByTestId('secret').locator('code').textContent()).trim()
  await page.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('sources, alarms in servers')
  const headers = { Authorization: `Bearer ${token}` }
  // The dev server's web-1 and web-2 are servers; check-1 is in checks.
  const sources = await request.get('/api/v1/sources', { headers })
  expect(sources.status()).toBe(200)
  const names = (await sources.json()).sources.map((s) => s.name)
  expect(names).toEqual(expect.arrayContaining(['web-1', 'web-2']))
  expect(names).not.toContain('check-1')
  const alarms = await request.get('/api/v1/alarms', { headers })
  expect(alarms.status()).toBe(200)
  for (const a of (await alarms.json()).alarms) expect(['web-1', 'web-2']).toContain(a.source)
  await noSideScroll(page)
})

test('the fleet shows each host\'s time since boot, and marks one that just restarted', async ({ page }, testInfo) => {
  test.skip(testInfo.project.name.endsWith('phone'), 'the uptime column is for wide screens')
  await signIn(page, uniqueEmail(testInfo, 'uptime'), 'viewer')
  const uptime = (host) => page.getByTestId('fleet-row').filter({ hasText: host }).getByTestId('uptime')
  // The dev server's hosts have been up 10 minutes (web-1), 9 days 6 hours (web-2) and 412 days (check-1).
  await expect(uptime('web-1')).toHaveText(/^\d+m$/, { timeout: 15000 })
  await expect(uptime('web-1')).toHaveClass(/color-warning-text/)
  await expect(uptime('web-1')).toHaveAttribute('title', /^Booted /)
  await expect(uptime('web-2')).toHaveText('9d')
  await expect(uptime('web-2')).not.toHaveClass(/color-warning-text/)
  await expect(uptime('check-1')).toHaveText('412d')
  // Sorting by it puts the longest first.
  await page.getByRole('columnheader', { name: 'Uptime' }).first().getByRole('button').click()
  await expect(page.getByTestId('fleet-row').filter({ hasText: /web-|check-/ }).first()).toContainText('check-1')
  await noSideScroll(page)
})

test('an admin makes a history read token that reads a host\'s past and nothing else', async ({ page, request }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'historyreader'))
  await nav(page, 'Settings').click()
  await page.getByRole('link', { name: 'Tokens' }).click()
  await page.getByRole('button', { name: 'New token' }).click()
  await page.getByRole('tab', { name: 'Read' }).click()
  const name = `capacity-${testInfo.project.name}-${Date.now()}`
  await page.getByLabel('Reader name').fill(name)
  await page.getByLabel('Sources').uncheck()
  await page.getByLabel('History').check()
  await page.getByRole('button', { name: 'Make a read token' }).click()
  const token = (await page.getByTestId('secret').locator('code').textContent()).trim()
  await page.getByRole('button', { name: 'Done' }).click()
  await expect(page.getByTestId('tokens').locator(`[data-token="${name}"]`)).toContainText('history')
  const headers = { Authorization: `Bearer ${token}` }
  // A week back reads the minute rollups the dev server's made-up history fills.
  const week = await request.get('/api/v1/hosts/web-1?range=7d', { headers })
  expect(week.status()).toBe(200)
  expect((await week.json()).tier).toBe('minute')
  const q = await request.get('/api/v1/query?metric=host.load.1&source=web-1&start=96h&agg=max', { headers })
  expect(q.status()).toBe(200)
  const body = await q.json()
  expect(body.tier).toBe('minute')
  expect(body.series.length).toBe(1)
  expect(body.series[0].labels.agg).toBe('max')
  expect((await request.get('/api/v1/fleet', { headers })).status()).toBe(403)
  expect((await request.get('/api/v1/alarms', { headers })).status()).toBe(403)
  await noSideScroll(page)
})

test('a host with an older agent is listed, and an admin asks it to update', async ({ page }, testInfo) => {
  await signIn(page, uniqueEmail(testInfo, 'agents'), 'admin')
  const notice = page.getByTestId('agents-behind')
  await expect(notice).toContainText('older than v0.99.0')
  // Another browser's run of this test may have asked already; either way it ends updating.
  const button = notice.getByRole('button')
  if (await button.count()) {
    await button.click()
    await expect(page.getByTestId('notice')).toContainText('to update to v0.99.0')
  }
  await expect(notice).toContainText('1 updating')
  await page.getByTestId('fleet-row').filter({ hasText: 'web-2' }).getByRole('link', { name: 'web-2' }).first().click()
  await expect(page.getByText('agent v0.98.0')).toBeVisible()
  await noSideScroll(page)
})

test('the Offline list is folded, pages newest first, and a filter opens it', async ({ page }, testInfo) => {
  // 23 stopped hosts beside the dev server's own, old-0 the newest.
  await page.route('**/api/v1/fleet*', async (route) => {
    const r = await route.fetch()
    const body = await r.json()
    body.retired = Array.from({ length: 23 }, (_, i) => ({ source: `old-${i}`, group: 'hosts', reason: 'shutdown', at_ms: body.now_ms - (i + 1) * 60000 })).reverse()
    await route.fulfill({ response: r, json: body })
  })
  await signIn(page, uniqueEmail(testInfo, 'offline'), 'viewer')
  const offline = page.getByTestId('retired')
  const rows = offline.getByTestId('retired-row')
  const toggle = offline.getByRole('button', { name: 'Offline' })
  await expect(offline.getByTestId('retired-count')).toHaveText('23', { timeout: 20000 })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await toggle.click()
  await expect(rows).toHaveCount(10)
  await expect(rows.first()).toContainText('old-0')
  const pages = offline.getByRole('navigation', { name: 'Pages of offline hosts' })
  await expect(pages).toContainText('1–10 of 23')
  await expect(pages.getByRole('button', { name: 'Previous page' })).toHaveAttribute('aria-disabled', 'true')
  await pages.getByRole('button', { name: 'Next page' }).click()
  await pages.getByRole('button', { name: 'Next page' }).click()
  await expect(rows).toHaveCount(3)
  await expect(pages.getByRole('button', { name: 'Next page' })).toHaveAttribute('aria-disabled', 'true')
  await noSideScroll(page)
  // Folded again, and kept so on the next visit; a filter that finds one opens it.
  await toggle.click()
  await page.reload()
  await expect(offline.getByTestId('retired-count')).toHaveText('23', { timeout: 20000 })
  await expect(toggle).toHaveAttribute('aria-expanded', 'false')
  await page.getByPlaceholder(/filter/i).first().fill('old-17')
  await expect(rows).toHaveCount(1)
  await expect(rows.first()).toBeVisible()
})

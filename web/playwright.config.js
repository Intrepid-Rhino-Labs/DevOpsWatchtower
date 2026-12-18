import { defineConfig, devices } from '@playwright/test'

// Every test runs in chromium, firefox and webkit, each at desktop and phone width, against the dev server
// (made-up hosts, a local SMTP stand-in). DEVSERVER names a prebuilt binary; otherwise it is built with go.
const desktop = { viewport: { width: 1280, height: 800 } }
const phone = { viewport: { width: 390, height: 844 } }

export default defineConfig({
  testDir: './e2e',
  timeout: 30000,
  retries: 0,
  reporter: [['list']],
  use: { baseURL: 'http://localhost:7799', trace: 'retain-on-failure' },
  projects: [
    { name: 'chromium-desktop', use: { ...devices['Desktop Chrome'], ...desktop } },
    { name: 'firefox-desktop', use: { ...devices['Desktop Firefox'], ...desktop } },
    { name: 'webkit-desktop', use: { ...devices['Desktop Safari'], ...desktop } },
    { name: 'chromium-phone', use: { ...devices['Pixel 7'], ...phone } },
    { name: 'firefox-phone', use: { ...devices['Desktop Firefox'], ...phone } },
    { name: 'webkit-phone', use: { ...devices['iPhone 14'], ...phone } },
  ],
  webServer: [
    {
      command: process.env.DEVSERVER ?? 'go run ../internal/devserver',
      url: 'http://localhost:7799/healthz',
      reuseExistingServer: false,
      timeout: 120000,
      // SIGTERM, not Playwright's default SIGKILL, so the dev server removes its data folder on the way out.
      gracefulShutdown: { signal: 'SIGTERM', timeout: 15000 },
    },
    {
      // The same with organizations at their own addresses (acme.localhost:7798), for e2e/hosts.spec.js.
      command: `${process.env.DEVSERVER ?? 'go run ../internal/devserver'} -listen 127.0.0.1:7798 -origin http://localhost:7798 -org-domain localhost -history 2h -recent 30m`,
      url: 'http://localhost:7798/healthz',
      reuseExistingServer: false,
      timeout: 120000,
      gracefulShutdown: { signal: 'SIGTERM', timeout: 15000 },
    },
  ],
})

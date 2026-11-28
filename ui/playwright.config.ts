import { existsSync } from 'node:fs'
import { defineConfig, devices } from '@playwright/test'

// Prefer a system Chromium when one is present, so CI images and NixOS
// machines don't each need a separate Playwright browser download.
const systemChromiumPaths = [
  '/run/current-system/sw/bin/chromium',
  '/run/current-system/sw/bin/chromium-browser',
  '/usr/bin/chromium',
  '/usr/bin/chromium-browser',
]

const executablePath = process.env.PLAYWRIGHT_CHROMIUM_PATH
  || systemChromiumPaths.find((path) => existsSync(path))

// The frontend is server-rendered, so there is only one origin to talk to.
const baseURL = process.env.FILEMONK_URL || 'http://localhost:8080'

export default defineConfig({
  testDir: './e2e',
  // Tests share one account and mutate real projects, so they run in order.
  fullyParallel: false,
  workers: 1,
  forbidOnly: !!process.env.CI,
  retries: process.env.CI ? 2 : 0,
  reporter: process.env.CI ? 'list' : 'html',
  use: {
    baseURL,
    // APIRequestContext shares browser cookies, but it does not send browser
    // origin metadata on its own.
    extraHTTPHeaders: { Origin: new URL(baseURL).origin },
    trace: 'on-first-retry',
  },
  projects: [
    {
      name: 'chromium',
      use: {
        ...devices['Desktop Chrome'],
        ...(executablePath ? { launchOptions: { executablePath } } : {}),
      },
    },
  ],
  // The server is expected to be running already (`just dev`). Starting it
  // here would need a database and config the test runner shouldn't own.
})

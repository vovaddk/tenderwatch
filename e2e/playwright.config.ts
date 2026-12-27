import { defineConfig, devices } from '@playwright/test';

// The browser works with the demo: the real service on a real database, only
// Prozorro and Telegram are pretend servers inside the same program.
export default defineConfig({
  testDir: 'tests',
  timeout: 60_000,
  expect: { timeout: 10_000 },
  workers: 2,
  forbidOnly: !!process.env.CI,
  reporter: [['list']],
  use: { baseURL: 'http://localhost:18480', trace: 'retain-on-failure', timezoneId: 'Europe/Kyiv' },
  projects: [
    { name: 'setup', testMatch: 'setup.ts', timeout: 150_000 },
    { name: 'chromium', use: devices['Desktop Chrome'], dependencies: ['setup'] },
    { name: 'phone', use: devices['iPhone 15'], dependencies: ['setup'], testMatch: 'pages.spec.ts' },
    { name: 'firefox', use: devices['Desktop Firefox'], dependencies: ['setup'], testMatch: 'pages.spec.ts' },
  ],
  webServer: {
    command: 'go run ./cmd/tenderwatch demo -listen 127.0.0.1:18480 -chat 127.0.0.1:18481',
    cwd: '..',
    url: 'http://localhost:18480/healthz',
    timeout: 180_000,
    reuseExistingServer: !process.env.CI,
  },
});

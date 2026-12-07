import { defineConfig, devices } from '@playwright/test';

/**
 * End-to-end tests against "ng serve". The panel API is mocked per test with
 * page.route(), so no backend is needed. Chromium comes from
 * PLAYWRIGHT_BROWSERS_PATH; "playwright install" is not part of the setup.
 */
const port = Number(process.env['E2E_PORT'] ?? 4300);
const ci = !!process.env['CI'];

export default defineConfig({
  testDir: './e2e',
  fullyParallel: true,
  forbidOnly: ci,
  retries: ci ? 1 : 0,
  reporter: 'list',
  use: {
    baseURL: `http://localhost:${port}`,
    locale: 'de-DE',
    trace: 'retain-on-failure',
  },
  projects: [{ name: 'chromium', use: { ...devices['Desktop Chrome'] } }],
  webServer: {
    command: `npx ng serve --port ${port}`,
    url: `http://localhost:${port}`,
    reuseExistingServer: !ci,
    timeout: 180_000,
  },
});

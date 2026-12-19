// The engine runs outside this config (ui/demo/setup.sh): the tests need its
// database state and the tokens it wrote, which a webServer here could not give.
import { defineConfig } from '@playwright/test';

export default defineConfig({
  testDir: '.',
  testMatch: '*.spec.mjs',
  fullyParallel: false,
  workers: 1,
  timeout: 120_000,
  expect: { timeout: 15_000 },
  reporter: 'list',
  use: {
    baseURL: process.env.WORKFLOW_UI_URL ?? 'http://localhost:8080',
    viewport: { width: 1440, height: 900 },
  },
});

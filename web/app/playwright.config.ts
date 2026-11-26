import { defineConfig } from "@playwright/test";

// Browser e2e (PLAN-M4 M4.2): the real page against a real relay and node
// (e2e/webharness), in headless Chromium.
export default defineConfig({
  testDir: "e2e",
  timeout: 90_000,
  use: { baseURL: "http://localhost:5173", trace: "retain-on-failure" },
  webServer: { command: "npx vite --port 5173 --strictPort", url: "http://localhost:5173", reuseExistingServer: true },
  projects: [{ name: "chromium", use: { browserName: "chromium" } }],
});

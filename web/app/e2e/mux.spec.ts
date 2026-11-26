// One page, one muxed session: the terminal, the files panel (SFTP) and exec
// all ride a single /v1/stream WebSocket → one Noise session → one nested
// yamux session (net/mux). This drives the real page against the real relay +
// node (e2e/webharness), counts the sockets, and forces a session drop to
// check the supervisor rebuilds it and every live stream recovers.
import { type ChildProcess, spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { expect, test, type Page, type WebSocket as PWWebSocket } from "@playwright/test";

let harness: ChildProcess;
let info: { link: string; relay: string; room: string; node: string };

test.beforeAll(async () => {
  harness = spawn("go", ["run", "./e2e/webharness", "--app-url", "http://localhost:5173"], {
    cwd: new URL("../../..", import.meta.url).pathname,
    stdio: ["ignore", "pipe", "inherit"],
  });
  const lines = createInterface({ input: harness.stdout! });
  info = await new Promise((resolve, reject) => {
    lines.once("line", (l) => resolve(JSON.parse(l)));
    harness.once("exit", (c) => reject(new Error(`webharness exited ${c}`)));
  });
});

test.afterAll(() => {
  harness?.kill("SIGTERM");
});

/** Tracks the open stream sockets a page holds. */
function trackSockets(page: Page) {
  const streams = new Set<PWWebSocket>();
  let control = 0;
  page.on("websocket", (ws) => {
    if (ws.url().includes("/v1/stream")) {
      streams.add(ws);
      ws.on("close", () => streams.delete(ws));
    } else if (ws.url().includes("/v1/control")) {
      control++;
    }
  });
  return { streams, control: () => control };
}

async function openTerminal(page: Page) {
  await page.goto(info.link);
  await page.getByRole("link", { name: new RegExp(info.node) }).waitFor({ timeout: 20_000 });
  await page.keyboard.press("Enter");
  await expect(page.locator(".termpage")).toHaveAttribute("data-status", "open", { timeout: 20_000 });
  await page.waitForTimeout(1500); // let the login shell print its prompt
}

async function openFiles(page: Page) {
  await page.getByRole("button", { name: "Files", exact: true }).click();
  const files = page.getByRole("dialog", { name: /Files on/ });
  await expect(files.locator(".row").first()).toBeVisible({ timeout: 20_000 });
  return files;
}

test("terminal, files and exec share one muxed session; a drop recovers", async ({ page }) => {
  const { streams, control } = trackSockets(page);
  await openTerminal(page);

  // Files (SFTP) opens over the same session.
  const files = await openFiles(page);
  // Exec: the files panel's git status runs a command over the shared exec mux.
  const ran = await page.evaluate(async () => {
    const t = (window as unknown as { __tunn: { prefetch: (p: string) => Promise<unknown> } }).__tunn;
    try {
      await t.prefetch("/tmp");
      return true;
    } catch {
      return false;
    }
  });
  expect(ran).toBe(true);

  // One stream socket carries the terminal, files and exec together, beside
  // the one control socket.
  expect(streams.size).toBe(1);
  expect(control()).toBe(1);

  await page.keyboard.press("Escape");
  await expect(files).toHaveCount(0);

  // Force the session down: the supervisor rebuilds it and the terminal's
  // reattach path starts a fresh session on the new mux.
  await page.evaluate(() => (window as unknown as { __tunn: { killMux: () => void } }).__tunn.killMux());
  await expect(page.locator(".overlay")).toContainText("Connection lost", { timeout: 20_000 });
  await page.keyboard.press("Enter");
  await expect(page.locator(".termpage")).toHaveAttribute("data-status", "open", { timeout: 30_000 });
  await page.waitForTimeout(1500);

  // The shell answers again...
  const term = page.locator(".term");
  await term.click();
  await page.keyboard.type("echo back-$((6*7))\n");
  await expect(term).toContainText("back-42", { timeout: 15_000 });

  // ...and files + exec work again over the rebuilt session.
  const files2 = await openFiles(page);
  await expect(files2.locator(".row").first()).toBeVisible();
  const ran2 = await page.evaluate(async () => {
    const t = (window as unknown as { __tunn: { prefetch: (p: string) => Promise<unknown> } }).__tunn;
    try {
      await t.prefetch("/tmp");
      return true;
    } catch {
      return false;
    }
  });
  expect(ran2).toBe(true);

  // Exactly one stream socket is live at a time, even after the rebuild.
  expect(streams.size).toBe(1);
});

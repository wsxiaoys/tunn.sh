import { type ChildProcess, spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { expect, test } from "@playwright/test";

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

async function prompt(page: import("@playwright/test").Page) {
  await expect(page.locator(".termpage")).toHaveAttribute("data-status", "open", { timeout: 20_000 });
  await page.waitForTimeout(1500); // let the login shell print its prompt (input before it is eaten)
}

test("pair, pick a node, use its shell", async ({ page }) => {
  // The pairing link: the harness approves the claim like an admin pressing y.
  await page.goto(info.link);
  const node = page.getByRole("link", { name: new RegExp(info.node) });
  await expect(node).toBeVisible({ timeout: 20_000 });
  expect(new URL(page.url()).hash).toBe(""); // the secret is wiped from the URL
  expect(new URL(page.url()).pathname).toBe("/");

  // Enter on the selected (first online) node opens its terminal page.
  await page.keyboard.press("Enter");
  await expect(page).toHaveURL(new RegExp(`/n/${info.node}$`));
  await prompt(page);
  const term = page.locator(".term");
  await term.click();
  await page.keyboard.type("echo tu''nn-$((40+2))\n");
  await expect(term).toContainText("tunn-42", { timeout: 15_000 });
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/terminal.png` });

  // Exit → overlay → Enter starts a new session.
  await page.keyboard.type("exit 3\n");
  await expect(page.locator(".overlay")).toContainText("Session ended");
  await expect(page.locator(".overlay")).toContainText("exited with code 3");
  await expect(page.locator(".overlay")).toContainText("connect --shell tmux"); // plain shell: nudge to a muxer
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/exited.png` });
  await page.keyboard.press("Enter");
  await prompt(page);
  await term.click();
  await page.keyboard.type("echo second-$((6*7))\n");
  await expect(term).toContainText("second-42", { timeout: 15_000 });

  // A reload keeps the node (the URL is the bookmark) and signs in without a link.
  await page.reload();
  await expect(page).toHaveURL(new RegExp(`/n/${info.node}$`));
  await prompt(page);

  // The desktop header carries the node name (folder/branch/stats need a live shell).
  await expect(page.locator(".termhead")).toContainText(info.node);

  // Files: the header's Files button opens a drawer; Esc closes it and the keys go back to the shell.
  await page.getByRole("button", { name: "Files", exact: true }).click();
  const files = page.getByRole("dialog", { name: /Files on/ });
  await expect(files.locator(".row").first()).toBeVisible();
  if (process.env.SHOTS) {
    await page.waitForTimeout(300);
    await page.screenshot({ path: `${process.env.SHOTS}/files-desktop.png` });
  }
  await page.keyboard.press("Escape");
  await expect(files).toHaveCount(0);
  await page.keyboard.type("echo back-$((6*7))\n");
  await expect(term).toContainText("back-42", { timeout: 15_000 });

  // No page chrome to go back: the browser's back button returns to the list.
  await page.goBack();
  await expect(page).toHaveURL(/\/$/);
  await expect(node).toBeVisible();
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/home.png` });

  // Unknown node: an overlay, Esc goes home.
  await page.goto("/n/nope");
  await expect(page.locator(".overlay")).toContainText("No node named nope");
  await page.keyboard.press("Escape");
  await expect(page).toHaveURL(/\/$/);
});

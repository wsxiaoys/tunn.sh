import { type ChildProcess, spawn } from "node:child_process";
import { createInterface } from "node:readline";
import { expect, test } from "@playwright/test";

let harness: ChildProcess;
let info: { link: string; relay: string; room: string; node: string };

test.beforeAll(async () => {
  harness = spawn("go", ["run", "./e2e/webharness", "--app-url", "http://localhost:5173"], {
    cwd: new URL("../..", import.meta.url).pathname,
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

test("pair, see the room, run a command in a web terminal", async ({ page }) => {
  // The pairing link: the harness approves the claim like an admin pressing y.
  await page.goto(info.link);
  await expect(page.getByText("this browser:")).toBeVisible({ timeout: 20_000 });
  expect(new URL(page.url()).hash).toBe(""); // the secret is wiped from the URL
  await expect(page.getByRole("button", { name: info.node })).toBeVisible();

  await page.getByRole("button", { name: "Open shell" }).click();
  await expect(page.locator(".termbar .status")).toHaveText(/end-to-end/, { timeout: 20_000 });
  const term = page.locator(".term");
  await page.waitForTimeout(1500); // let the login shell print its prompt
  await term.click();
  await page.keyboard.type("echo tu''nn-$((40+2))\n");
  await expect(term).toContainText("tunn-42", { timeout: 15_000 });
  if (process.env.SHOTS) {
    await page.keyboard.type("ls -la --color=always / | head -20; printf '\\e[1;32mgreen\\e[0m 漢字 🙂\\n'\n");
    await page.waitForTimeout(800);
    await page.screenshot({ path: `${process.env.SHOTS}/terminal.png` });
    await page.getByRole("button", { name: "Overview" }).click();
    await page.screenshot({ path: `${process.env.SHOTS}/room.png` });
    await page.getByRole("button", { name: /devbox/ }).first().click();
  }

  // The key persists: a reload signs in without a link.
  await page.reload();
  await expect(page.getByText("this browser:")).toBeVisible({ timeout: 20_000 });
});

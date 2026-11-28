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

test("the mesh view draws the room's edge and nodes", async ({ page }) => {
  await page.goto(info.link);
  await expect(page.getByRole("link", { name: new RegExp(info.node) })).toBeVisible({ timeout: 20_000 });

  // Home links to the mesh view; it is its own route.
  await page.getByRole("link", { name: "Mesh", exact: true }).click();
  await expect(page).toHaveURL(/\/mesh$/);
  const svg = page.getByRole("img", { name: /Mesh topology: 1 edge, 1 node online/ });
  await expect(svg).toBeVisible();
  await expect(svg.locator(".hub .title")).toHaveText("relay"); // a single-edge relay: no region or id
  await expect(svg.locator(".link")).toHaveCount(1);
  if (process.env.SHOTS) await page.screenshot({ path: `${process.env.SHOTS}/mesh.png` });

  // A node card opens that node; esc on the mesh view goes home.
  await svg.getByRole("link", { name: new RegExp(info.node) }).click();
  await expect(page).toHaveURL(new RegExp(`/n/${info.node}$`));
  await page.goto("/mesh");
  await expect(svg).toBeVisible({ timeout: 20_000 });
  await page.keyboard.press("Escape");
  await expect(page).toHaveURL(/\/$/);
});

import { devices, expect, test } from "@playwright/test";

test.use({ ...devices["iPhone 13"], browserName: "chromium" });

test("phone UA sees desktop-only notice and never reaches pairing or terminal", async ({ page }) => {
  await page.goto("/");

  await expect(page.getByRole("heading", { name: /Desktops only/ })).toBeVisible();
  await expect(
    page.getByText("This browser client is for desktops; on a phone use the tunn.sh iOS app"),
  ).toBeVisible();
  await expect(page.locator(".termpage")).toHaveCount(0);
  await expect(page.getByRole("heading", { name: /Pair this app/ })).toHaveCount(0);

  if (process.env.SHOTS) {
    await page.screenshot({ path: `${process.env.SHOTS}/phone-notice.png` });
  }
});

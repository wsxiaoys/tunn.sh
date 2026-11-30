import { type ChildProcess, execFileSync, spawn } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { devices, expect, type Page, test } from "@playwright/test";

// iOS: install before pairing. Touch screens: the header, key bar, sticky modifiers, input line and
// swipe-to-wheel, on an emulated phone against a real relay and node.
let harness: ChildProcess;
let info: { link: string; node: string };
const home = mkdtempSync(join(tmpdir(), "tunn-e2e-home-")); // the node's home: uploads land in it
writeFileSync(join(home, ".zshrc"), "bindkey -e\n"); // emacs keys (^A) even when $EDITOR says vi
const PNG = Buffer.from(
  "89504e470d0a1a0a0000000d4948445200000001000000010806000000" +
    "1f15c4890000000d49444154789c6360000002000105fe02fea70000000049454e44ae426082",
  "hex",
);
// Something to browse: a project with documents, an image and code.
mkdirSync(join(home, "proj/docs"), { recursive: true });
mkdirSync(join(home, "proj/node_modules/dep"), { recursive: true });
writeFileSync(
  join(home, "proj/README.md"),
  "# Hello tunn\n\nSee [the guide](docs/guide.md).\n\n![a pixel](pic.png)\n\n" +
    "<script>window.pwned = 1</script>\n\n```go\nfmt.Println(42)\n```\n",
);
writeFileSync(join(home, "proj/docs/guide.md"), "# The guide\n\nStep one.\n");
writeFileSync(join(home, "proj/node_modules/dep/README.md"), "# a dependency\n");
writeFileSync(join(home, "proj/main.go"), "package main\n\nfunc main() {}\n");
writeFileSync(join(home, "proj/pic.png"), PNG);
// A git repository, so the Changes tab has a branch and something to show.
writeFileSync(join(home, "proj/.gitignore"), "node_modules/\n");
writeFileSync(join(home, "proj/todo.txt"), "one\n");
const g = (...a: string[]) =>
  execFileSync(
    "git",
    ["-C", join(home, "proj"), "-c", "init.defaultBranch=main", "-c", "user.email=e2e@tunn.sh", "-c", "user.name=e2e", ...a],
    { stdio: "ignore" },
  );
g("init");
g("add", ".gitignore", "README.md", "docs/guide.md", "main.go", "pic.png", "todo.txt");
g("commit", "-m", "first");
writeFileSync(join(home, "proj/todo.txt"), "two\n"); // a work-tree change
writeFileSync(join(home, "proj/notes.txt"), "scratch\n"); // untracked
test.use({ ...devices["iPhone 13"], browserName: "chromium" });

test.beforeAll(async () => {
  harness = spawn("go", ["run", "./e2e/webharness", "--app-url", "http://localhost:5173"], {
    cwd: new URL("../../..", import.meta.url).pathname,
    stdio: ["ignore", "pipe", "inherit"],
    env: { ...process.env, HOME: home, XDG_CACHE_HOME: join(home, ".cache") },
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

const key = (page: Page, name: string) => page.getByRole("button", { name, exact: true });

test("phone: install, key bar, input line, swipe", async ({ page }) => {
  const shot = async (n: string) => {
    if (!process.env.SHOTS) return;
    await page.waitForTimeout(350); // animations settle
    await page.screenshot({ path: `${process.env.SHOTS}/${n}.png` });
  };
  // An iOS tab with a pairing link asks for the Home Screen first and keeps
  // the link in the URL (and drops the manifest) so the icon carries it.
  await page.goto(info.link);
  await expect(page.getByRole("heading", { name: "Add tunn.sh to your Home Screen" })).toBeVisible();
  await shot("phone-install");
  expect(new URL(page.url()).hash).toContain("t=");
  await expect(page.locator('link[rel="manifest"]')).toHaveCount(0);
  const added = page.url();

  // Launched from the Home Screen: pairs there.
  await page.addInitScript(() => Object.defineProperty(navigator, "standalone", { get: () => true }));
  await page.goto("about:blank");
  await page.goto(added);
  const node = page.getByRole("link", { name: new RegExp(info.node) });
  await expect(node).toBeVisible({ timeout: 20_000 });
  expect(new URL(page.url()).hash).toBe("");
  // Later launches carry the used link: ignored, straight to the nodes.
  await page.goto("about:blank");
  await page.goto(added);
  await expect(node).toBeVisible({ timeout: 20_000 });
  await expect(page).toHaveURL(/\/$/);
  await shot("phone-home");
  await node.tap();
  await expect(page.locator(".termpage")).toHaveAttribute("data-status", "open", { timeout: 20_000 });
  await page.waitForTimeout(1500); // let the login shell print its prompt
  const term = page.locator(".term");
  if (process.env.SHOTS) {
    // An iPhone's notch and home indicator: the key bar must clear the latter.
    const cdp = await page.context().newCDPSession(page);
    await cdp.send("Emulation.setSafeAreaInsetsOverride" as never, { insets: { top: 47, bottom: 34 } } as never);
    await page.waitForTimeout(200);
    await shot("phone-insets");
    expect(await page.locator(".keybar").evaluate((e) => getComputedStyle(e).paddingBottom)).toBe("34px");
    await cdp.send("Emulation.setSafeAreaInsetsOverride" as never, { insets: {} } as never);
  }

  // A one-shot Ctrl from the bar meets the next typed key: ^A goes to line start.
  await term.tap();
  await page.keyboard.type("echo hi-$((40+2))");
  await key(page, "Ctrl").tap();
  await expect(key(page, "Ctrl (next key)")).toBeVisible();
  await page.keyboard.type("a# ");
  await expect(key(page, "Ctrl")).toBeVisible(); // released after one key
  await key(page, "Enter").tap();
  await expect(term).toContainText("# echo hi-$((40+2))");
  await expect(term).not.toContainText("hi-42");

  // The input line sends its text and Enter; the arrows reach the shell's history.
  await key(page, "Input line").tap();
  await page.locator(".lineinput textarea").fill("echo from-$((6*7))");
  await key(page, "Send").tap();
  await expect(term).toContainText("from-42", { timeout: 10_000 });
  await key(page, "Up").tap();
  await key(page, "Ctrl").tap();
  await key(page, "Ctrl (next key)").tap();
  await expect(key(page, "Ctrl (locked)")).toBeVisible();
  await key(page, "More keys").tap();
  await shot("phone-term");
  // Key rows scroll sideways only, never up and down (iOS drags overflow-x rows vertically too).
  for (const row of await page.locator(".keyrow.scroll, .keyrow .scroll").all()) {
    expect(await row.evaluate((e) => [getComputedStyle(e).overflowY, e.scrollHeight <= e.clientHeight])).toEqual([
      "hidden",
      true,
    ]);
  }
  await key(page, "Ctrl (locked)").tap();
  await key(page, "Ctrl+C").tap();

  // A swipe becomes wheel reports while the program tracks the mouse.
  await page.locator(".lineinput textarea").fill("printf '\\e[?1000h\\e[?1006h'; cat -v");
  await key(page, "Send").tap();
  await page.waitForTimeout(800);
  const cdp = await page.context().newCDPSession(page);
  const box = (await term.boundingBox())!;
  const x = box.x + 100;
  let y = box.y + 400;
  await cdp.send("Input.dispatchTouchEvent", { type: "touchStart", touchPoints: [{ x, y }] });
  for (let i = 0; i < 6; i++) {
    y -= 12;
    await cdp.send("Input.dispatchTouchEvent", { type: "touchMove", touchPoints: [{ x, y }] });
  }
  await cdp.send("Input.dispatchTouchEvent", { type: "touchEnd", touchPoints: [] });
  // …and a tap is a click for it: it doesn't raise the keyboard.
  await page.evaluate(() => (document.activeElement as HTMLElement | null)?.blur());
  await term.tap({ position: { x: 200, y: 80 } });
  await page.waitForTimeout(200);
  expect(await page.evaluate(() => document.activeElement?.closest(".term") === null)).toBe(true);
  await key(page, "Enter").tap();
  await expect(term).toContainText("[<65;", { timeout: 5000 }); // wheel down
  await key(page, "Ctrl+C").tap();

  // An image goes to the node; its path lands in the input line.
  const png = PNG;
  const chooser = page.waitForEvent("filechooser");
  await key(page, "More").tap();
  await shot("phone-menu");
  const px = Number(await page.locator(".stepper .px").textContent());
  await key(page, "Larger text").tap();
  await expect(page.locator(".stepper .px")).toHaveText(String(px + 1));
  await key(page, "Smaller text").tap();
  await expect(page.locator(".stepper .px")).toHaveText(String(px));
  await page.getByRole("menuitem", { name: "Attach image" }).tap();
  await (await chooser).setFiles({ name: "shot 1.png", mimeType: "image/png", buffer: png });
  await expect(page.locator(".lineinput textarea")).toHaveValue(/uploads\/\d{8}-\d{6}-[0-9a-f]{6}-shot_1\.png $/, {
    timeout: 10_000,
  });
  const saved = (await page.locator(".lineinput textarea").inputValue()).trim();
  expect(saved.endsWith(".local/share/tunn.sh/uploads/" + saved.split("/").pop())).toBe(true);
  expect(readFileSync(saved).equals(png)).toBe(true);
  await shot("phone-attached");

  // Files: browse the node, read a document, follow its link, find documents.
  await page.locator(".lineinput textarea").fill("");
  await key(page, "Files").tap();
  const files = page.getByRole("dialog", { name: /Files on/ });
  await expect(files.getByRole("button", { name: /^proj/ })).toBeVisible();
  await expect(files.getByRole("button", { name: /^\.zshrc/ })).toHaveCount(0); // hidden files stay hidden
  await shot("files-home");
  await files.getByRole("button", { name: /^proj/ }).tap();
  await expect(files.getByRole("button", { name: /^README\.md/ })).toBeVisible();
  // Icons stay generic: folders keep the folder glyph, every file gets one plain file glyph.
  await expect(files.locator(".fi.folder")).not.toHaveCount(0);
  await expect(files.locator(".fi:not(.folder)")).not.toHaveCount(0);
  await expect(files.locator(".fi.md, .fi.image, .fi.code")).toHaveCount(0);
  await files.getByRole("button", { name: /^README\.md/ }).tap();
  const viewer = page.getByRole("dialog", { name: "README.md" });
  await expect(viewer.locator(".prose h1")).toHaveText("Hello tunn");
  await expect(viewer.locator(".prose img")).toHaveAttribute("src", /^blob:/); // read from the node
  await expect(viewer.locator(".prose")).toContainText("<script>"); // raw HTML is text
  expect(await page.evaluate(() => (window as { pwned?: number }).pwned)).toBeUndefined();
  await expect(viewer.locator(".md-code-bar")).toContainText("go");
  await shot("files-readme");
  if (process.env.SHOTS) {
    await page.emulateMedia({ colorScheme: "dark" });
    await shot("files-readme-dark");
    await page.emulateMedia({ colorScheme: "light" });
  }
  await viewer.getByRole("link", { name: "the guide" }).tap();
  await expect(page.getByRole("dialog", { name: "guide.md" }).locator(".prose h1")).toHaveText("The guide");
  await page.getByRole("button", { name: "Back to files" }).tap();
  await files.getByRole("button", { name: /^main\.go/ }).tap();
  await expect(page.locator(".code .src")).toContainText("func main() {}");
  await expect(page.locator(".code .gutter")).toHaveText("1\n2\n3");
  await shot("files-code");
  await page.getByRole("button", { name: "Back to files" }).tap();
  await files.getByRole("tab", { name: "Documents" }).tap();
  await expect(files.locator(".row.doc")).toHaveCount(2); // not node_modules
  await expect(files.locator(".row.doc").first()).toContainText(/README\.md|guide\.md/);
  await shot("files-docs");
  // Look again rescans: a new .md appears, a deleted one goes.
  const extra = join(home, "proj/docs/extra.md");
  writeFileSync(extra, "# extra\n");
  await files.getByRole("button", { name: "Look again" }).tap();
  await expect(files.locator(".row.doc").filter({ hasText: "extra.md" })).toBeVisible({ timeout: 20_000 });
  rmSync(extra);
  await files.getByRole("button", { name: "Look again" }).tap();
  await expect(files.locator(".row.doc").filter({ hasText: "extra.md" })).toHaveCount(0, { timeout: 20_000 });
  await expect(files.locator(".row.doc")).toHaveCount(2);
  // Changes: the branch, sections, and a file's diff, read through the node's exec.
  await files.getByRole("tab", { name: "Changes" }).tap();
  await expect(files.locator(".repo-branch .branch")).toHaveText("main", { timeout: 20_000 });
  await expect(files.locator(".sect span:first-child")).toHaveText(["Changes", "Untracked"]);
  await expect(files.locator(".row.change")).toHaveCount(2);
  await shot("files-changes");
  await files.locator(".row.change").filter({ hasText: "todo.txt" }).tap();
  const diff = page.locator(".diff-view");
  await expect(diff).toContainText("+two");
  await shot("files-diff");
  await diff.getByRole("button", { name: "Back to changes" }).tap();
  await expect(diff).toHaveCount(0);
  // Look again re-reads git: a file made on the node shows up.
  writeFileSync(join(home, "proj/refresh.txt"), "new\n");
  await files.getByRole("button", { name: "Look again" }).tap();
  await expect(files.locator(".row.change").filter({ hasText: "refresh.txt" })).toBeVisible({ timeout: 10_000 });
  await files.getByRole("tab", { name: "Browse" }).tap();
  // A folder's path goes to the input line, and the panel closes.
  await files.getByRole("button", { name: "Insert folder path in terminal" }).tap();
  await expect(page.locator(".lineinput textarea")).toHaveValue(/\/proj $/);
  await expect(files).toHaveCount(0);

  // The shell moves into the repo: the panel opens there when it can say, and
  // either way the branch is served (prefetched while the panel was shut).
  await page.locator(".lineinput textarea").fill("cd proj");
  await key(page, "Send").tap();
  await page.waitForTimeout(1500);
  await key(page, "Files").tap();
  const proj = files.getByRole("button", { name: /^proj/ });
  const atHome = await proj.waitFor({ state: "visible", timeout: 3000 }).then(
    () => true,
    () => false,
  );
  if (atHome) await proj.tap();
  await shot("files-reopen");
  await files.getByRole("tab", { name: "Changes" }).tap();
  await expect(files.locator(".repo-branch .branch")).toHaveText("main", { timeout: 10_000 });
  await files.getByRole("button", { name: "Close files" }).tap();
  await expect(files).toHaveCount(0);

  // The header leads back to the node list.
  await page.getByRole("link", { name: "All nodes" }).tap();
  await expect(page).toHaveURL(/\/$/);
});

import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { describe, it } from "node:test";
import worker from "../src/index.ts";

const REX_HTML_PATH = new URL("../public/rex.html", import.meta.url);

const EXPECTED_CSP =
  "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

function makeAssets(body = "<!doctype html><title>Rex over tunn.sh SSH</title>") {
  const seen = [];
  const ASSETS = {
    async fetch(req) {
      const url = new URL(req.url);
      seen.push({ pathname: url.pathname, method: req.method });
      if (url.pathname === "/rex.html") {
        return new Response(req.method === "HEAD" ? null : body, {
          status: 200,
          headers: { "Content-Type": "text/html; charset=utf-8" },
        });
      }
      return new Response("not found\n", { status: 404 });
    },
  };
  return { ASSETS, seen };
}

describe("/rex routing", () => {
  for (const pathname of ["/rex", "/rex/"]) {
    it(`serves /rex.html with security headers for GET ${pathname}`, async () => {
      const { ASSETS, seen } = makeAssets();
      const resp = await worker.fetch(
        new Request(`https://app.tunn.sh${pathname}`, { method: "GET" }),
        { ASSETS },
      );

      assert.equal(resp.status, 200);
      assert.equal(resp.headers.get("Content-Type"), "text/html; charset=utf-8");
      assert.equal(resp.headers.get("Content-Security-Policy"), EXPECTED_CSP);
      assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
      assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
      assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
      assert.deepEqual(seen, [{ pathname: "/rex.html", method: "GET" }]);
      assert.match(await resp.text(), /Rex over tunn\.sh SSH/);
    });
  }

  it("handles HEAD /rex with HTML headers", async () => {
    const { ASSETS, seen } = makeAssets();
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/rex", { method: "HEAD" }),
      { ASSETS },
    );

    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Content-Type"), "text/html; charset=utf-8");
    assert.equal(resp.headers.get("Content-Security-Policy"), EXPECTED_CSP);
    assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
    assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(await resp.text(), "");
    assert.deepEqual(seen, [{ pathname: "/rex.html", method: "HEAD" }]);
  });

  it("returns 405 for POST /rex", async () => {
    const { ASSETS, seen } = makeAssets();
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/rex", { method: "POST" }),
      { ASSETS },
    );

    assert.equal(resp.status, 405);
    assert.deepEqual(seen, []);
  });
});

describe("public/rex.html content", () => {
  it("exists, covers Rex over tunn.sh SSH, and complies with CSP", async () => {
    const html = await readFile(REX_HTML_PATH, "utf8");

    assert.match(html, /<link rel="stylesheet" href="\/styles\.css">/);
    assert.match(html, /Rex over tunn\.sh SSH/);
    assert.match(html, /ssh:\/\/alice@dev-box\.tunn/);
    assert.match(html, /Host \*\.tunn/);
    assert.match(html, /rex server install/);
    assert.match(html, /system VPN/i);
    assert.match(html, /VPN slot/);
    assert.match(html, /\/assets\/rex-mobile-vpn\.svg/);
    assert.match(html, /\/assets\/rex-mobile-key\.svg/);
    assert.match(html, /\/assets\/rex-mobile-hosts\.svg/);

    // Strictly comply with APP_CSP: only external /app.js with an empty body,
    // and no inline style= attributes.
    const scripts = [...html.matchAll(/<script\b([^>]*)>([\s\S]*?)<\/script>/gi)];
    assert.equal(scripts.length, 1);
    assert.match(scripts[0][1], /^\s+src="\/app\.js"\s*$/);
    assert.equal(scripts[0][2].trim(), "");
    assert.doesNotMatch(html, /\sstyle\s*=/i);

    for (const asset of [
      "rex-mobile-vpn.svg",
      "rex-mobile-key.svg",
      "rex-mobile-hosts.svg",
    ]) {
      const svg = await readFile(
        new URL(`../public/assets/${asset}`, import.meta.url),
        "utf8",
      );
      assert.match(svg, /^<svg\b/);
      assert.doesNotMatch(svg, /<script\b/i);
    }
  });
});

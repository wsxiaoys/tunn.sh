import assert from "node:assert/strict";
import { readFile } from "node:fs/promises";
import { describe, it } from "node:test";
import worker from "../src/index.ts";

const PRIVACY_HTML_PATH = new URL(
  "../public/privacy-policy.html",
  import.meta.url,
);

const EXPECTED_CSP =
  "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

function makeAssets(body = "<!doctype html><title>Privacy Policy</title>") {
  const seen = [];
  const ASSETS = {
    async fetch(req) {
      const url = new URL(req.url);
      seen.push({ pathname: url.pathname, method: req.method });
      if (url.pathname === "/privacy-policy.html") {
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

describe("/privacy-policy routing", () => {
  for (const pathname of ["/privacy-policy", "/privacy-policy/"]) {
    it(`serves /privacy-policy.html with security headers for GET ${pathname}`, async () => {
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
      assert.deepEqual(seen, [
        { pathname: "/privacy-policy.html", method: "GET" },
      ]);
      assert.match(await resp.text(), /Privacy Policy/);
    });
  }

  it("handles HEAD /privacy-policy with HTML headers", async () => {
    const { ASSETS, seen } = makeAssets();
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/privacy-policy", { method: "HEAD" }),
      { ASSETS },
    );

    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Content-Type"), "text/html; charset=utf-8");
    assert.equal(resp.headers.get("Content-Security-Policy"), EXPECTED_CSP);
    assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
    assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(await resp.text(), "");
    assert.deepEqual(seen, [
      { pathname: "/privacy-policy.html", method: "HEAD" },
    ]);
  });

  it("returns 405 for POST /privacy-policy", async () => {
    const { ASSETS, seen } = makeAssets();
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/privacy-policy", { method: "POST" }),
      { ASSETS },
    );

    assert.equal(resp.status, 405);
    assert.deepEqual(seen, []);
  });
});

describe("public/privacy-policy.html content", () => {
  it("exists, includes key policy sections, and complies with CSP", async () => {
    const html = await readFile(PRIVACY_HTML_PATH, "utf8");

    assert.match(html, /<link rel="stylesheet" href="\/styles\.css">/);
    assert.match(html, /Effective date:/i);
    assert.match(html, /sh\.tunn\.ios-app/);
    assert.match(html, /sh\.tunn\.app/);
    assert.match(html, /Keychain/);
    assert.match(html, /Keystore/);
    assert.match(html, /end-to-end encrypted/i);
    assert.match(html, /#fragment/);
    assert.match(html, /APNs/);
    assert.match(html, /FCM/);
    assert.match(html, /X25519/);
    assert.match(html, /ChaCha20-Poly1305/);
    assert.match(html, /Camera/i);
    assert.match(html, /POST \/feedback/);
    assert.match(html, /Data retention/i);
    assert.match(html, /Children's privacy/i);
    assert.match(html, /https:\/\/github\.com\/wsxiaoys\/tunn\.sh\/issues/);
    assert.match(
      html,
      /https:\/\/github\.com\/wsxiaoys\/tunn\.sh\/security\/advisories\/new/,
    );

    // Strictly comply with APP_CSP: no inline <script> or style= attributes.
    assert.doesNotMatch(html, /<script\b/i);
    assert.doesNotMatch(html, /\sstyle\s*=/i);
  });
});

import assert from "node:assert/strict";
import { describe, it } from "node:test";
import worker from "../src/index.ts";

const dummyAssets = {
  async fetch() {
    throw new Error("env.ASSETS should not be called for /.well-known/*");
  },
};

function makeEnv(overrides = {}) {
  return {
    ASSETS: dummyAssets,
    ...overrides,
  };
}

describe("/.well-known association files", () => {
  it("serves exact AASA bytes and headers when TUNN_ASC_TEAM_ID is set", async () => {
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/apple-app-site-association", {
        method: "GET",
      }),
      makeEnv({ TUNN_ASC_TEAM_ID: "TEAMID1234" }),
    );
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Content-Type"), "application/json; charset=utf-8");
    assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
    assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(
      await resp.text(),
      '{"applinks":{"details":[{"appIDs":["TEAMID1234.sh.tunn.ios-app"],"components":[{"\\/":"\\/*"}]}]}}',
    );
  });

  it("serves exact assetlinks.json bytes for a single fingerprint", async () => {
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/assetlinks.json", {
        method: "GET",
      }),
      makeEnv({ TUNN_ANDROID_CERT_SHA256: "AA:BB" }),
    );
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Content-Type"), "application/json; charset=utf-8");
    assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
    assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(
      await resp.text(),
      '[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"sh.tunn.app","sha256_cert_fingerprints":["AA:BB"]}}]',
    );
  });

  it("serves exact assetlinks.json bytes for comma-separated fingerprints trimmed", async () => {
    const resp = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/assetlinks.json", {
        method: "GET",
      }),
      makeEnv({ TUNN_ANDROID_CERT_SHA256: "aa, bb" }),
    );
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Content-Type"), "application/json; charset=utf-8");
    assert.equal(resp.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(
      await resp.text(),
      '[{"relation":["delegate_permission/common.handle_all_urls"],"target":{"namespace":"android_app","package_name":"sh.tunn.app","sha256_cert_fingerprints":["aa","bb"]}}]',
    );
  });

  it("returns 404 when bindings are unset", async () => {
    const aasa = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/apple-app-site-association", {
        method: "GET",
      }),
      makeEnv(),
    );
    assert.equal(aasa.status, 404);

    const assetlinks = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/assetlinks.json", {
        method: "GET",
      }),
      makeEnv(),
    );
    assert.equal(assetlinks.status, 404);
  });

  it("returns 404 for other /.well-known paths even when bindings are set", async () => {
    const env = makeEnv({
      TUNN_ASC_TEAM_ID: "TEAMID1234",
      TUNN_ANDROID_CERT_SHA256: "AA:BB",
    });

    for (const pathname of ["/.well-known", "/.well-known/other.json"]) {
      const resp = await worker.fetch(
        new Request(`https://app.tunn.sh${pathname}`, { method: "GET" }),
        env,
      );
      assert.equal(resp.status, 404);
    }
  });

  it("handles HEAD requests like GET", async () => {
    const env = makeEnv({
      TUNN_ASC_TEAM_ID: "TEAMID1234",
      TUNN_ANDROID_CERT_SHA256: "AA:BB",
    });

    const aasa = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/apple-app-site-association", {
        method: "HEAD",
      }),
      env,
    );
    assert.equal(aasa.status, 200);
    assert.equal(aasa.headers.get("Content-Type"), "application/json; charset=utf-8");
    assert.equal(aasa.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(await aasa.text(), "");

    const assetlinks = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/assetlinks.json", {
        method: "HEAD",
      }),
      env,
    );
    assert.equal(assetlinks.status, 200);
    assert.equal(assetlinks.headers.get("Content-Type"), "application/json; charset=utf-8");
    assert.equal(assetlinks.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(await assetlinks.text(), "");

    const unset = await worker.fetch(
      new Request("https://app.tunn.sh/.well-known/apple-app-site-association", {
        method: "HEAD",
      }),
      makeEnv(),
    );
    assert.equal(unset.status, 404);
  });
});

import assert from "node:assert/strict";
import { afterEach, describe, it } from "node:test";
import worker from "../src/index.ts";

const originalFetch = globalThis.fetch;

const dummyAssets = {
  async fetch(req) {
    const url = new URL(req.url);
    if (url.pathname === "/app/index.html") {
      return new Response("<html>ok</html>", {
        status: 200,
        headers: { "Content-Type": "text/html" },
      });
    }
    return new Response("not found", { status: 404 });
  },
};

function makeEnv(webhookUrl = "https://discord.example/api/webhooks/123/secret-token") {
  return {
    ASSETS: dummyAssets,
    DISCORD_WEBHOOK_URL: webhookUrl,
  };
}

function makeFeedbackRequest(fields) {
  const form = new FormData();
  for (const [key, value] of Object.entries(fields)) {
    if (value instanceof Blob) {
      form.append(key, value, value.name || "upload");
    } else if (value !== undefined) {
      form.append(key, value);
    }
  }
  return new Request("https://tunn.sh/app/feedback", {
    method: "POST",
    body: form,
  });
}

afterEach(() => {
  globalThis.fetch = originalFetch;
});

describe("POST /app/feedback", () => {
  it("returns 503 when DISCORD_WEBHOOK_URL is not configured", async () => {
    const req = makeFeedbackRequest({ message: "hello" });
    const resp = await worker.fetch(req, { ASSETS: dummyAssets });
    assert.equal(resp.status, 503);
    assert.equal(resp.headers.get("Cache-Control"), "no-store");
    assert.equal(resp.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(resp.headers.get("Referrer-Policy"), "no-referrer");
    const body = await resp.json();
    assert.equal(body.error, "feedback endpoint not configured");
  });

  it("returns 405 for non-POST on /app/feedback and preserves GET on /app", async () => {
    const getFeedback = await worker.fetch(
      new Request("https://tunn.sh/app/feedback", { method: "GET" }),
      makeEnv(),
    );
    assert.equal(getFeedback.status, 405);

    const postOther = await worker.fetch(
      new Request("https://tunn.sh/app", { method: "POST" }),
      makeEnv(),
    );
    assert.equal(postOther.status, 405);

    const getApp = await worker.fetch(
      new Request("https://tunn.sh/app", { method: "GET" }),
      makeEnv(),
    );
    assert.equal(getApp.status, 200);
  });

  it("rejects missing, empty, or overly long message with 400", async () => {
    for (const msg of [undefined, "   ", "a".repeat(4001)]) {
      const req = makeFeedbackRequest({ message: msg });
      const resp = await worker.fetch(req, makeEnv());
      assert.equal(resp.status, 400);
    }
  });

  it("rejects overly long contact or meta with 400", async () => {
    const longContact = await worker.fetch(
      makeFeedbackRequest({ message: "hi", contact: "c".repeat(201) }),
      makeEnv(),
    );
    assert.equal(longContact.status, 400);

    const longMeta = await worker.fetch(
      makeFeedbackRequest({ message: "hi", meta: "m".repeat(4001) }),
      makeEnv(),
    );
    assert.equal(longMeta.status, 400);
  });

  it("rejects screenshot > 2 MiB with 413 and invalid MIME with 400", async () => {
    const tooBig = new File([new Uint8Array(2 * 1024 * 1024 + 1)], "big.png", {
      type: "image/png",
    });
    const respBig = await worker.fetch(
      makeFeedbackRequest({ message: "hi", screenshot: tooBig }),
      makeEnv(),
    );
    assert.equal(respBig.status, 413);

    const badMime = new File([new Uint8Array([1, 2, 3])], "note.txt", {
      type: "text/plain",
    });
    const respMime = await worker.fetch(
      makeFeedbackRequest({ message: "hi", screenshot: badMime }),
      makeEnv(),
    );
    assert.equal(respMime.status, 400);
  });

  it("forwards valid submission with screenshot and metadata to Discord", async () => {
    let capturedUrl = null;
    let capturedForm = null;
    globalThis.fetch = async (url, init) => {
      capturedUrl = String(url);
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const pngBytes = new Uint8Array([0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a]);
    const screenshot = new File([pngBytes], "cap.png", { type: "image/png" });
    const req = makeFeedbackRequest({
      message: "  Terminal froze on @everyone reconnect  ",
      contact: " @alice ",
      meta: JSON.stringify({
        platform: "ios",
        osVersion: "18.2",
        appVersion: "1.5.0",
        buildNumber: "39",
        deviceModel: "iPhone16,1",
        diagnostics: "d".repeat(1500),
      }),
      screenshot,
    });

    const resp = await worker.fetch(req, makeEnv());
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Cache-Control"), "no-store");
    assert.deepEqual(await resp.json(), { ok: true });

    assert.equal(capturedUrl, "https://discord.example/api/webhooks/123/secret-token");
    assert.ok(capturedForm instanceof FormData);

    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    assert.deepEqual(payloadJson.allowed_mentions, { parse: [] });
    assert.equal(payloadJson.embeds.length, 1);

    const embed = payloadJson.embeds[0];
    assert.equal(embed.title, "tunn.sh mobile feedback");
    assert.equal(embed.description, "Terminal froze on @everyone reconnect");
    assert.equal(embed.color, 0x161616);
    assert.deepEqual(embed.image, { url: "attachment://screenshot.png" });
    assert.ok(typeof embed.timestamp === "string");

    const fieldsByName = Object.fromEntries(embed.fields.map((f) => [f.name, f.value]));
    assert.equal(fieldsByName.Platform, "ios 18.2");
    assert.equal(fieldsByName.App, "1.5.0 (39)");
    assert.equal(fieldsByName.Device, "iPhone16,1");
    assert.equal(fieldsByName.Contact, "@alice");
    assert.equal(fieldsByName.Diagnostics.length, 1024);
    assert.ok(fieldsByName.Diagnostics.endsWith("…"));

    const uploadedFile = capturedForm.get("files[0]");
    assert.ok(uploadedFile instanceof Blob);
    assert.equal(uploadedFile.name, "screenshot.png");
    assert.equal(uploadedFile.size, pngBytes.length);
  });

  it("returns 502 without leaking webhook URL when Discord fails", async () => {
    const secretUrl = "https://discord.example/api/webhooks/999/super-secret-token";
    globalThis.fetch = async () => new Response("rate limited", { status: 429 });

    const req = makeFeedbackRequest({ message: "feedback text" });
    const resp = await worker.fetch(req, makeEnv(secretUrl));
    assert.equal(resp.status, 502);
    const text = await resp.text();
    assert.ok(!text.includes("super-secret-token"));
    assert.ok(!text.includes("discord.example"));
  });

  it("enforces Discord 6000-char total embed budget across max-length fields", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const req = makeFeedbackRequest({
      message: "m".repeat(4000),
      contact: "c".repeat(200),
      meta: JSON.stringify({
        platform: "ios",
        osVersion: "18.2 " + "o".repeat(500),
        appVersion: "1.5.0",
        buildNumber: "b".repeat(500),
        deviceModel: "d".repeat(500),
        diagnostics: "x".repeat(2000),
      }),
    });

    const resp = await worker.fetch(req, makeEnv());
    assert.equal(resp.status, 200);
    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    const embed = payloadJson.embeds[0];
    const totalChars =
      embed.title.length +
      embed.description.length +
      (embed.fields || []).reduce((sum, f) => sum + f.name.length + f.value.length, 0);
    assert.ok(totalChars <= 6000, `expected <= 6000, got ${totalChars}`);
  });
});

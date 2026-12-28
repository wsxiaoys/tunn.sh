import assert from "node:assert/strict";
import fs from "node:fs";
import { afterEach, describe, it } from "node:test";
import worker from "../src/index.ts";

const originalFetch = globalThis.fetch;

const EXPECTED_CSP =
  "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

const dummyAssets = {
  async fetch(req) {
    const url = new URL(req.url);
    if (url.pathname === "/index.html") {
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
    if (Array.isArray(value)) {
      for (const item of value) {
        if (item instanceof Blob) {
          form.append(key, item, item.name || "upload");
        } else if (item !== undefined) {
          form.append(key, item);
        }
      }
    } else if (value instanceof Blob) {
      form.append(key, value, value.name || "upload");
    } else if (value !== undefined) {
      form.append(key, value);
    }
  }
  return new Request("https://app.tunn.sh/feedback", {
    method: "POST",
    body: form,
  });
}

afterEach(() => {
  globalThis.fetch = originalFetch;
});

describe("POST /feedback", () => {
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

  it("returns 405 for non-POST on /feedback and serves /index.html with security headers on GET /", async () => {
    const getFeedback = await worker.fetch(
      new Request("https://app.tunn.sh/feedback", { method: "GET" }),
      makeEnv(),
    );
    assert.equal(getFeedback.status, 405);

    const postRoot = await worker.fetch(
      new Request("https://app.tunn.sh/", { method: "POST" }),
      makeEnv(),
    );
    assert.equal(postRoot.status, 405);

    const getRoot = await worker.fetch(
      new Request("https://app.tunn.sh/", { method: "GET" }),
      makeEnv(),
    );
    assert.equal(getRoot.status, 200);
    assert.equal(getRoot.headers.get("Content-Type"), "text/html; charset=utf-8");
    assert.equal(getRoot.headers.get("Content-Security-Policy"), EXPECTED_CSP);
    assert.equal(getRoot.headers.get("Referrer-Policy"), "no-referrer");
    assert.equal(getRoot.headers.get("X-Content-Type-Options"), "nosniff");
    assert.equal(getRoot.headers.get("Cache-Control"), "public, max-age=300");
    assert.equal(await getRoot.text(), "<html>ok</html>");
  });

  it("returns 404 for legacy /app and /app/feedback paths", async () => {
    for (const pathname of ["/app", "/app/feedback"]) {
      const resp = await worker.fetch(
        new Request(`https://app.tunn.sh${pathname}`, { method: "GET" }),
        makeEnv(),
      );
      assert.equal(resp.status, 404);
    }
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
      makeFeedbackRequest({ message: "hi", meta: "m".repeat(128 * 1024 + 1) }),
      makeEnv(),
    );
    assert.equal(longMeta.status, 400);
    assert.deepEqual(await longMeta.json(), {
      error: `meta must be at most ${128 * 1024} characters`,
    });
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

    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "files[1]", "payload_json"]);

    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    assert.equal(typeof payloadJson.thread_name, "string");
    assert.ok(payloadJson.thread_name.trim().length > 0);
    assert.equal(payloadJson.thread_name, "Terminal froze on @everyone reconnect");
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
    assert.ok(
      fieldsByName.Diagnostics.endsWith("… (truncated — full text in diagnostics.txt)"),
    );
    assert.ok(!fieldsByName.Diagnostics.includes("……"));

    const uploadedFile = capturedForm.get("files[0]");
    assert.ok(uploadedFile instanceof Blob);
    assert.equal(uploadedFile.name, "screenshot.png");
    assert.equal(uploadedFile.size, pngBytes.length);

    const diagnosticsFile = capturedForm.get("files[1]");
    assert.ok(diagnosticsFile instanceof Blob);
    assert.equal(diagnosticsFile.name, "diagnostics.txt");
    assert.equal(await diagnosticsFile.text(), "d".repeat(1500));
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
    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);
    const diagFile = capturedForm.get("files[0]");
    assert.ok(diagFile instanceof Blob);
    assert.equal(diagFile.name, "diagnostics.txt");
    assert.equal(await diagFile.text(), "x".repeat(2000));
    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    assert.equal(typeof payloadJson.thread_name, "string");
    assert.ok(
      payloadJson.thread_name.length > 0 && payloadJson.thread_name.length <= 100,
      `expected 1..100 chars, got ${payloadJson.thread_name.length}`,
    );
    assert.ok(payloadJson.thread_name.endsWith("…"));
    const embed = payloadJson.embeds[0];
    const totalChars =
      embed.title.length +
      embed.description.length +
      (embed.fields || []).reduce((sum, f) => sum + f.name.length + f.value.length, 0);
    assert.ok(totalChars <= 6000, `expected <= 6000, got ${totalChars}`);
  });

  it("forwards multiple screenshots as files[0], files[1] with numbered filenames", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const png1 = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47, 1])], "a.png", {
      type: "image/png",
    });
    const jpg2 = new File([new Uint8Array([0xff, 0xd8, 0xff, 2, 3])], "b.jpg", {
      type: "image/jpeg",
    });
    const req = makeFeedbackRequest({
      message: "Two screenshots attached",
      screenshot: [png1, jpg2],
    });

    const resp = await worker.fetch(req, makeEnv());
    assert.equal(resp.status, 200);
    assert.deepEqual(await resp.json(), { ok: true });

    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "files[1]", "payload_json"]);
    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    assert.deepEqual(payloadJson.embeds[0].image, {
      url: "attachment://screenshot-1.png",
    });

    const f0 = capturedForm.get("files[0]");
    const f1 = capturedForm.get("files[1]");
    assert.ok(f0 instanceof Blob);
    assert.ok(f1 instanceof Blob);
    assert.equal(f0.name, "screenshot-1.png");
    assert.equal(f0.size, 5);
    assert.equal(f1.name, "screenshot-2.jpg");
    assert.equal(f1.size, 5);
  });

  it("rejects more than 4 screenshots with 400 and > 6 MiB combined with 413", async () => {
    const fivePngs = Array.from({ length: 5 }, (_, i) =>
      new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47, i])], `s${i}.png`, {
        type: "image/png",
      }),
    );
    const respCount = await worker.fetch(
      makeFeedbackRequest({ message: "too many", screenshot: fivePngs }),
      makeEnv(),
    );
    assert.equal(respCount.status, 400);

    // 4 x 1.75 MiB = 7 MiB > 6 MiB combined limit (each under 2 MiB)
    const bigSize = Math.floor(1.75 * 1024 * 1024);
    const fourLarge = Array.from({ length: 4 }, (_, i) =>
      new File([new Uint8Array(bigSize)], `big${i}.png`, { type: "image/png" }),
    );
    const respTotal = await worker.fetch(
      makeFeedbackRequest({ message: "too large total", screenshot: fourLarge }),
      makeEnv(),
    );
    assert.equal(respTotal.status, 413);
  });

  it("allows screenshot-only submission without message text", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const png = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "shot.png", {
      type: "image/png",
    });
    const resp = await worker.fetch(
      makeFeedbackRequest({ message: "   ", screenshot: png }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);
    const payloadJson = JSON.parse(capturedForm.get("payload_json"));
    assert.equal(typeof payloadJson.thread_name, "string");
    assert.ok(payloadJson.thread_name.trim().length > 0);
    assert.ok(payloadJson.thread_name.length <= 100);
    assert.equal(payloadJson.thread_name, "tunn.sh mobile feedback");
    assert.equal(payloadJson.embeds[0].description, undefined);
    assert.deepEqual(payloadJson.embeds[0].image, { url: "attachment://screenshot.png" });
  });

  it("derives single-line thread_name without control chars and builds metadata fallback", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const multilineResp = await worker.fetch(
      makeFeedbackRequest({
        message: "\n\r\n   First\t\tline\x00\x07   with   spaces  \nSecond line\nThird line",
      }),
      makeEnv(),
    );
    assert.equal(multilineResp.status, 200);
    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["payload_json"]);
    const multilinePayload = JSON.parse(capturedForm.get("payload_json"));
    assert.equal(multilinePayload.thread_name, "First line with spaces");
    assert.ok(!/[\r\n\x00-\x1f\x7f-\x9f]/.test(multilinePayload.thread_name));

    const png = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "shot.png", {
      type: "image/png",
    });
    const fallbackResp = await worker.fetch(
      makeFeedbackRequest({
        meta: JSON.stringify({ platform: "ios", appVersion: "1.5.0" }),
        screenshot: png,
      }),
      makeEnv(),
    );
    assert.equal(fallbackResp.status, 200);
    assert.equal(capturedForm.get("thread_name"), null);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);
    const fallbackPayload = JSON.parse(capturedForm.get("payload_json"));
    assert.equal(typeof fallbackPayload.thread_name, "string");
    assert.ok(fallbackPayload.thread_name.trim().length > 0);
    assert.ok(fallbackPayload.thread_name.length <= 100);
    assert.equal(fallbackPayload.thread_name, "tunn.sh mobile feedback (ios 1.5.0)");
  });

  it("attaches optional debug log to Discord multipart payload with and without screenshots", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const logContent = "12:00:00.000 [gpu.tunn] race started\n";
    const logFile = new File([logContent], "debug.log", { type: "text/plain" });

    // Without screenshots -> files[0] is debug.log
    const respNoShot = await worker.fetch(
      makeFeedbackRequest({ message: "log only", log: logFile }),
      makeEnv(),
    );
    assert.equal(respNoShot.status, 200);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);
    const attached0 = capturedForm.get("files[0]");
    assert.ok(attached0 instanceof Blob);
    assert.equal(attached0.name, "debug.log");
    assert.equal(await attached0.text(), logContent);

    // With screenshot -> files[0] is screenshot.png, files[1] is debug.log
    const png = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "shot.png", {
      type: "image/png",
    });
    const logBlob = new File([logContent], "weird/path/foo.exe", {
      type: "application/octet-stream",
    });
    const respWithShot = await worker.fetch(
      makeFeedbackRequest({ message: "shot + log", screenshot: png, log: logBlob }),
      makeEnv(),
    );
    assert.equal(respWithShot.status, 200);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "files[1]", "payload_json"]);
    const payload = JSON.parse(capturedForm.get("payload_json"));
    assert.deepEqual(payload.embeds[0].image, { url: "attachment://screenshot.png" });
    assert.equal(capturedForm.get("files[0]").name, "screenshot.png");
    assert.equal(capturedForm.get("files[1]").name, "debug.log");
  });

  it("rejects oversized, non-file, multiple, or invalid-MIME log fields", async () => {
    // > 1 MiB -> 413
    const tooBig = new File([new Uint8Array(1 * 1024 * 1024 + 1)], "debug.log", {
      type: "text/plain",
    });
    const respBig = await worker.fetch(
      makeFeedbackRequest({ message: "big log", log: tooBig }),
      makeEnv(),
    );
    assert.equal(respBig.status, 413);

    // Non-file string -> 400
    const respString = await worker.fetch(
      makeFeedbackRequest({ message: "string log", log: "not a file" }),
      makeEnv(),
    );
    assert.equal(respString.status, 400);

    // Multiple log parts -> 400
    const log1 = new File(["a"], "a.log", { type: "text/plain" });
    const log2 = new File(["b"], "b.log", { type: "text/plain" });
    const respMulti = await worker.fetch(
      makeFeedbackRequest({ message: "two logs", log: [log1, log2] }),
      makeEnv(),
    );
    assert.equal(respMulti.status, 400);

    // Invalid MIME -> 400
    const badMime = new File(["<html>"], "debug.log", { type: "text/html" });
    const respMime = await worker.fetch(
      makeFeedbackRequest({ message: "bad mime", log: badMime }),
      makeEnv(),
    );
    assert.equal(respMime.status, 400);
  });

  it("attaches full diagnostics.txt verbatim and marks truncated embed preview when > 1024 chars", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const lines = Array.from({ length: 40 }, (_, i) =>
      `00:00:${String(i).padStart(2, "0")}.000 probe event #${i} detail=${"a".repeat(30)}`,
    );
    const lastLine = "00:01:59.999 FINAL_TIMELINE_LINE connected=true";
    lines.push(lastLine);
    const fullDiagnostics = lines.join("\n");
    assert.ok(fullDiagnostics.length > 1024);

    const resp = await worker.fetch(
      makeFeedbackRequest({
        message: "Long dial-probe timeline",
        meta: JSON.stringify({ diagnostics: fullDiagnostics }),
      }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);

    const payload = JSON.parse(capturedForm.get("payload_json"));
    const diagField = payload.embeds[0].fields.find((f) => f.name === "Diagnostics");
    assert.ok(diagField);
    assert.ok(diagField.value.length <= 1024);
    assert.ok(diagField.value.endsWith("… (truncated — full text in diagnostics.txt)"));
    assert.ok(!diagField.value.includes("……"));

    const diagFile = capturedForm.get("files[0]");
    assert.ok(diagFile instanceof Blob);
    assert.equal(diagFile.name, "diagnostics.txt");
    const attachedText = await diagFile.text();
    assert.equal(attachedText, fullDiagnostics);
    assert.ok(attachedText.endsWith(lastLine));
  });

  it("attaches diagnostics.txt without truncation marker when <= 1024 chars", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const shortDiagnostics = "00:00:01.000 probe started\n00:00:02.000 probe done";
    const resp = await worker.fetch(
      makeFeedbackRequest({
        message: "Short diagnostics",
        meta: JSON.stringify({ diagnostics: shortDiagnostics }),
      }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    assert.deepEqual([...capturedForm.keys()].sort(), ["files[0]", "payload_json"]);

    const payload = JSON.parse(capturedForm.get("payload_json"));
    const diagField = payload.embeds[0].fields.find((f) => f.name === "Diagnostics");
    assert.ok(diagField);
    assert.equal(diagField.value, shortDiagnostics);
    assert.ok(!diagField.value.includes("truncated"));

    const diagFile = capturedForm.get("files[0]");
    assert.ok(diagFile instanceof Blob);
    assert.equal(diagFile.name, "diagnostics.txt");
    assert.equal(await diagFile.text(), shortDiagnostics);
  });

  it("accepts meta payload between 4001 chars and the 128 KiB cap", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const tail = "END_OF_LARGE_TIMELINE";
    const bigDiagnostics = `${"t".repeat(50 * 1024)}\n${tail}`;
    const rawMeta = JSON.stringify({ platform: "ios", diagnostics: bigDiagnostics });
    assert.ok(rawMeta.length > 4000 && rawMeta.length <= 128 * 1024);

    const resp = await worker.fetch(
      makeFeedbackRequest({ message: "Large timeline", meta: rawMeta }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    const diagFile = capturedForm.get("files[0]");
    assert.ok(diagFile instanceof Blob);
    assert.equal(diagFile.name, "diagnostics.txt");
    const text = await diagFile.text();
    assert.equal(text, bigDiagnostics);
    assert.ok(text.endsWith(tail));
  });

  it("orders screenshots, debug.log, and diagnostics.txt with stable indexes and embed image", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    const png = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47, 1])], "shot.png", {
      type: "image/png",
    });
    const logFile = new File(["engine log line\n"], "debug.log", { type: "text/plain" });
    const diagText = "timeline line 1\ntimeline line 2";

    const resp = await worker.fetch(
      makeFeedbackRequest({
        message: "All attachments",
        screenshot: png,
        log: logFile,
        meta: JSON.stringify({ diagnostics: diagText }),
      }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    assert.deepEqual(
      [...capturedForm.keys()].sort(),
      ["files[0]", "files[1]", "files[2]", "payload_json"],
    );

    const payload = JSON.parse(capturedForm.get("payload_json"));
    assert.deepEqual(payload.embeds[0].image, { url: "attachment://screenshot.png" });

    assert.equal(capturedForm.get("files[0]").name, "screenshot.png");
    assert.equal(capturedForm.get("files[1]").name, "debug.log");
    assert.equal(capturedForm.get("files[2]").name, "diagnostics.txt");
    assert.equal(await capturedForm.get("files[2]").text(), diagText);
  });

  it("does not attach diagnostics.txt when diagnostics is absent or empty", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    for (const meta of [
      undefined,
      JSON.stringify({ platform: "ios" }),
      JSON.stringify({ platform: "ios", diagnostics: "" }),
      JSON.stringify({ platform: "ios", diagnostics: "   \n\t  " }),
    ]) {
      const resp = await worker.fetch(
        makeFeedbackRequest({ message: "no diag", meta }),
        makeEnv(),
      );
      assert.equal(resp.status, 200);
      assert.deepEqual([...capturedForm.keys()].sort(), ["payload_json"]);
      const payload = JSON.parse(capturedForm.get("payload_json"));
      const fields = payload.embeds[0].fields || [];
      assert.equal(
        fields.find((f) => f.name === "Diagnostics"),
        undefined,
      );
    }
  });

  it("returns 429 with Retry-After when FEEDBACK_RATE_LIMITER rejects, and passes through when allowed", async () => {
    let fetchCalls = 0;
    globalThis.fetch = async () => {
      fetchCalls++;
      return new Response(null, { status: 204 });
    };

    const seenKeys = [];
    const blockedEnv = {
      ...makeEnv(),
      FEEDBACK_RATE_LIMITER: {
        async limit({ key }) {
          seenKeys.push(key);
          return { success: false };
        },
      },
    };

    const reqBlocked = new Request("https://app.tunn.sh/feedback", {
      method: "POST",
      headers: { "CF-Connecting-IP": "203.0.113.42" },
      body: (() => {
        const f = new FormData();
        f.append("message", "rate limited");
        return f;
      })(),
    });
    const respBlocked = await worker.fetch(reqBlocked, blockedEnv);
    assert.equal(respBlocked.status, 429);
    assert.equal(respBlocked.headers.get("Retry-After"), "60");
    assert.equal(respBlocked.headers.get("Cache-Control"), "no-store");
    assert.deepEqual(await respBlocked.json(), {
      error: "too many feedback submissions; please try again in a minute",
    });
    assert.deepEqual(seenKeys, ["203.0.113.42"]);
    assert.equal(fetchCalls, 0);

    const allowedEnv = {
      ...makeEnv(),
      FEEDBACK_RATE_LIMITER: {
        async limit({ key }) {
          seenKeys.push(key);
          return { success: true };
        },
      },
    };
    const respAllowed = await worker.fetch(
      makeFeedbackRequest({ message: "allowed submission" }),
      allowedEnv,
    );
    assert.equal(respAllowed.status, 200);
    assert.deepEqual(await respAllowed.json(), { ok: true });
    assert.deepEqual(seenKeys, ["203.0.113.42", "unknown"]);
    assert.equal(fetchCalls, 1);
  });

  it("rejects requests whose Content-Length exceeds 8 MiB with 413 without parsing formData", async () => {
    let formDataCalled = false;
    let fetchCalled = false;
    globalThis.fetch = async () => {
      fetchCalled = true;
      return new Response(null, { status: 204 });
    };

    const req = new Request("https://app.tunn.sh/feedback", {
      method: "POST",
      headers: {
        "Content-Type": "multipart/form-data; boundary=----testboundary",
        "Content-Length": String(8 * 1024 * 1024 + 1),
      },
    });
    req.formData = async () => {
      formDataCalled = true;
      throw new Error("formData should not be called for oversized Content-Length");
    };

    const resp = await worker.fetch(req, makeEnv());
    assert.equal(resp.status, 413);
    assert.equal(resp.headers.get("Cache-Control"), "no-store");
    assert.deepEqual(await resp.json(), { error: "request body too large" });
    assert.equal(formDataCalled, false);
    assert.equal(fetchCalled, false);
  });

  it("serializes deeply nested diagnostics objects compactly without pretty-print expansion", async () => {
    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    // Build a deeply nested object whose pretty-printed JSON would explode in size
    // due to indentation (200 levels * 2 spaces per level per key), while compact JSON stays small.
    let nested = { leaf: "ok" };
    for (let i = 0; i < 200; i++) {
      nested = { a: 1, b: 2, child: nested };
    }
    const rawMeta = JSON.stringify({ platform: "ios", diagnostics: nested });
    assert.ok(rawMeta.length <= 128 * 1024);

    const resp = await worker.fetch(
      makeFeedbackRequest({ message: "deep diagnostics", meta: rawMeta }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);

    const diagFile = capturedForm.get("files[0]");
    assert.ok(diagFile instanceof Blob);
    assert.equal(diagFile.name, "diagnostics.txt");
    const attachedText = await diagFile.text();
    assert.equal(attachedText, JSON.stringify(nested));
    assert.ok(!attachedText.includes("\n"));
    assert.ok(attachedText.length <= 128 * 1024);
  });

  it("drops 0-node/0-round empty dial-probe submissions with 200 without calling Discord", async () => {
    let fetchCalls = 0;
    globalThis.fetch = async () => {
      fetchCalls++;
      return new Response(null, { status: 204 });
    };

    const roboMeta = JSON.stringify({
      platform: "android",
      osVersion: "16",
      appVersion: "1.5.0",
      buildNumber: "1854",
      deviceModel: "Google sdk_gphone64_arm64",
      diagnostics: "10:04:16.470 No online nodes in room to probe.",
    });

    const resp = await worker.fetch(
      makeFeedbackRequest({
        message: "[dial-probe] 0 node(s), 0 round(s)",
        meta: roboMeta,
      }),
      makeEnv(),
    );
    assert.equal(resp.status, 200);
    assert.equal(resp.headers.get("Cache-Control"), "no-store");
    assert.deepEqual(await resp.json(), { ok: true });
    assert.equal(fetchCalls, 0);

    // Zero-size log part is ignored by parsing (debugLog === undefined), so it is also dropped.
    const emptyLog = new File([], "debug.log", { type: "text/plain" });
    const respEmptyLog = await worker.fetch(
      makeFeedbackRequest({
        message: "[dial-probe] 0 node(s), 0 round(s)",
        meta: roboMeta,
        log: emptyLog,
      }),
      makeEnv(),
    );
    assert.equal(respEmptyLog.status, 200);
    assert.deepEqual(await respEmptyLog.json(), { ok: true });
    assert.equal(fetchCalls, 0);
  });

  it("forwards 0-node/0-round dial-probe submissions when a non-empty log or screenshot is attached", async () => {
    let fetchCalls = 0;
    globalThis.fetch = async () => {
      fetchCalls++;
      return new Response(null, { status: 204 });
    };

    const logFile = new File(["10:04:16.470 probe trace\n"], "debug.log", {
      type: "text/plain",
    });
    const respWithLog = await worker.fetch(
      makeFeedbackRequest({
        message: "[dial-probe] 0 node(s), 0 round(s)",
        log: logFile,
      }),
      makeEnv(),
    );
    assert.equal(respWithLog.status, 200);
    assert.deepEqual(await respWithLog.json(), { ok: true });
    assert.equal(fetchCalls, 1);

    const png = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "shot.png", {
      type: "image/png",
    });
    const respWithShot = await worker.fetch(
      makeFeedbackRequest({
        message: "[dial-probe] 0 node(s), 0 round(s)",
        screenshot: png,
      }),
      makeEnv(),
    );
    assert.equal(respWithShot.status, 200);
    assert.deepEqual(await respWithShot.json(), { ok: true });
    assert.equal(fetchCalls, 2);
  });

  it("forwards non-empty dial-probe and ordinary feedback messages unchanged", async () => {
    let fetchCalls = 0;
    globalThis.fetch = async () => {
      fetchCalls++;
      return new Response(null, { status: 204 });
    };

    const respOneRound = await worker.fetch(
      makeFeedbackRequest({
        message: "[dial-probe] 0 node(s), 1 round(s)",
      }),
      makeEnv(),
    );
    assert.equal(respOneRound.status, 200);
    assert.deepEqual(await respOneRound.json(), { ok: true });
    assert.equal(fetchCalls, 1);

    const respOrdinary = await worker.fetch(
      makeFeedbackRequest({
        message: "Normal user feedback message",
      }),
      makeEnv(),
    );
    assert.equal(respOrdinary.status, 200);
    assert.deepEqual(await respOrdinary.json(), { ok: true });
    assert.equal(fetchCalls, 2);
  });
});

describe("feedback_worker.json shared contract", () => {
  const contractUrl = new URL("../../../testdata/contracts/feedback_worker.json", import.meta.url);
  const contract = JSON.parse(fs.readFileSync(contractUrl, "utf8"));

  it("matches multipart fields, meta keys, MIME allowlists, and limit boundaries", async () => {
    assert.equal(contract.version, 1);
    assert.equal(contract.contract, "feedback_worker");
    assert.equal(contract.endpoint_path, "/feedback");
    assert.equal(contract.method, "POST");
    assert.deepEqual(contract.multipart_fields, [
      "message",
      "contact",
      "meta",
      "screenshot",
      "log",
    ]);
    assert.deepEqual(contract.meta_keys, [
      "platform",
      "appVersion",
      "buildNumber",
      "osVersion",
      "deviceModel",
      "diagnostics",
      "dialProbeRounds",
    ]);

    let capturedForm = null;
    globalThis.fetch = async (_url, init) => {
      capturedForm = init.body;
      return new Response(null, { status: 204 });
    };

    // Exercise every allowed screenshot MIME and every meta key.
    const mimeEntries = Object.entries(contract.allowed_screenshot_mimes);
    const shots = mimeEntries.map(
      ([mime, ext], idx) => new File([new Uint8Array([1, 2, 3, idx])], `s${idx}.${ext}`, { type: mime }),
    );
    assert.ok(shots.length <= contract.limits.max_screenshot_count);
    const logFile = new File(["log line\n"], "debug.log", { type: "text/plain" });
    const resp = await worker.fetch(
      makeFeedbackRequest({
        message: "Contract test submission",
        contact: "@tester",
        meta: JSON.stringify({
          platform: "ios",
          appVersion: "1.5.0",
          buildNumber: "42",
          osVersion: "18.2",
          deviceModel: "iPhone16,1",
          diagnostics: "diag line",
          dialProbeRounds: 1,
        }),
        screenshot: shots,
        log: logFile,
      }),
      makeEnv(),
    );
    assert.equal(resp.status, contract.responses.ok.status);
    assert.deepEqual(await resp.json(), contract.responses.ok.wire);
    assert.ok(capturedForm instanceof FormData);

    // Verify limit boundaries match contract constants.
    const overMaxShots = Array.from(
      { length: contract.limits.max_screenshot_count + 1 },
      (_, i) => new File([new Uint8Array([1, 2, 3])], `s${i}.png`, { type: "image/png" }),
    );
    const respTooManyShots = await worker.fetch(
      makeFeedbackRequest({ message: "hi", screenshot: overMaxShots }),
      makeEnv(),
    );
    assert.equal(respTooManyShots.status, 400);

    const overMaxShotBytes = new File(
      [new Uint8Array(contract.limits.max_screenshot_bytes + 1)],
      "huge.png",
      { type: "image/png" },
    );
    const respShotBytes = await worker.fetch(
      makeFeedbackRequest({ message: "hi", screenshot: overMaxShotBytes }),
      makeEnv(),
    );
    assert.equal(respShotBytes.status, 413);
    assert.deepEqual(await respShotBytes.json(), { error: "screenshot exceeds 2 MiB limit" });

    const overMaxLogBytes = new File(
      [new Uint8Array(contract.limits.max_log_bytes + 1)],
      "debug.log",
      { type: "text/plain" },
    );
    const respLogBytes = await worker.fetch(
      makeFeedbackRequest({ message: "hi", log: overMaxLogBytes }),
      makeEnv(),
    );
    assert.equal(respLogBytes.status, 413);

    const overMaxMeta = await worker.fetch(
      makeFeedbackRequest({
        message: "hi",
        meta: "x".repeat(contract.limits.max_meta_length + 1),
      }),
      makeEnv(),
    );
    assert.equal(overMaxMeta.status, 400);
  });

  it("enforces structured dialProbeRounds and legacy empty-dial-probe cases", async () => {
    for (const tc of contract.empty_dial_probe_cases) {
      let fetchCalls = 0;
      globalThis.fetch = async () => {
        fetchCalls++;
        return new Response(null, { status: 204 });
      };

      const fields = {
        message: tc.message,
        meta: JSON.stringify(tc.meta),
      };
      if (tc.has_screenshot) {
        fields.screenshot = new File([new Uint8Array([0x89, 0x50, 0x4e, 0x47])], "shot.png", {
          type: "image/png",
        });
      }
      if (tc.has_log) {
        fields.log = new File(["trace line\n"], "debug.log", { type: "text/plain" });
      }

      const resp = await worker.fetch(makeFeedbackRequest(fields), makeEnv());
      assert.equal(resp.status, 200, `case ${tc.name}: status`);
      assert.deepEqual(await resp.json(), { ok: true }, `case ${tc.name}: body`);
      assert.equal(
        fetchCalls,
        tc.expect_forwarded ? 1 : 0,
        `case ${tc.name}: expected forwarded=${tc.expect_forwarded}`,
      );
    }
  });
});

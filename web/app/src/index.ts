interface Env {
  ASSETS: Fetcher;
  DISCORD_WEBHOOK_URL?: string;
  FEEDBACK_RATE_LIMITER?: RateLimit;
  TUNN_ASC_TEAM_ID?: string;
  TUNN_ANDROID_CERT_SHA256?: string;
}

const APP_CSP =
  "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

const MAX_MESSAGE_LENGTH = 4000;
const MAX_CONTACT_LENGTH = 200;
// Sized for a full 1000-event dial-probe Timeline (maxDialRecorderEvents = 1000 in
// flutter/lib/features/room/domain/dial_recorder.dart, up to ~120 chars/line ≈ 120 KB).
const MAX_META_LENGTH = 128 * 1024;
const MAX_SCREENSHOT_COUNT = 4;
const MAX_SCREENSHOT_BYTES = 2 * 1024 * 1024; // 2 MiB per screenshot
const MAX_TOTAL_SCREENSHOT_BYTES = 6 * 1024 * 1024; // 6 MiB combined
const MAX_LOG_BYTES = 1 * 1024 * 1024; // 1 MiB
const MAX_REQUEST_BYTES = 8 * 1024 * 1024; // 8 MiB (6 MiB screenshots + 1 MiB log + 128 KiB meta + overhead)
const MAX_DISCORD_FIELD_LENGTH = 1024;
const MAX_SHORT_FIELD_LENGTH = 128;
const MAX_DISCORD_EMBED_TOTAL = 6000;
const MAX_DISCORD_THREAD_NAME_LENGTH = 100;
const EMBED_TITLE = "tunn.sh mobile feedback";
const DIAGNOSTICS_TRUNCATION_MARKER = "… (truncated — full text in diagnostics.txt)";
// Legacy exact-string fallback for already-shipped mobile app binaries that
// predate structured meta.dialProbeRounds.
const LEGACY_EMPTY_DIAL_PROBE_MESSAGE = "[dial-probe] 0 node(s), 0 round(s)";

const ALLOWED_IMAGE_EXT: Record<string, string> = {
  "image/png": "png",
  "image/jpeg": "jpg",
  "image/webp": "webp",
};

const ALLOWED_LOG_MIMES = new Set(["", "text/plain", "application/octet-stream"]);

function sanitizeLogFilename(rawName?: string): string {
  if (!rawName) return "debug.log";
  const base = rawName.split(/[/\\]/).pop() || "";
  const cleaned = base.replace(/[^a-zA-Z0-9._-]/g, "");
  if (
    cleaned.length > 0 &&
    cleaned.length <= 64 &&
    !cleaned.startsWith(".") &&
    (cleaned.endsWith(".log") || cleaned.endsWith(".txt"))
  ) {
    return cleaned;
  }
  return "debug.log";
}

interface FeedbackMeta {
  platform?: string;
  appVersion?: string;
  buildNumber?: string;
  osVersion?: string;
  deviceModel?: string;
  diagnostics?: string;
  dialProbeRounds?: number;
}

interface DiscordEmbedField {
  name: string;
  value: string;
  inline?: boolean;
}

function feedbackJsonResponse(
  body: Record<string, unknown>,
  status: number,
  extraHeaders?: Record<string, string>,
): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": "application/json; charset=utf-8",
      "Cache-Control": "no-store",
      "Referrer-Policy": "no-referrer",
      "X-Content-Type-Options": "nosniff",
      ...extraHeaders,
    },
  });
}

function truncateField(value: string, maxLen: number): string {
  if (maxLen <= 0) return "";
  if (value.length <= maxLen) return value;
  const codePoints = Array.from(value);
  let out = "";
  for (const cp of codePoints) {
    if (out.length + cp.length + 1 > maxLen) break;
    out += cp;
  }
  return `${out}…`;
}

function truncateDiagnosticsPreview(value: string, maxLen: number): string {
  if (maxLen <= 0) return "";
  if (value.length <= maxLen) return value;
  if (maxLen < DIAGNOSTICS_TRUNCATION_MARKER.length) {
    return truncateField(value, maxLen);
  }
  const codePoints = Array.from(value);
  let out = "";
  for (const cp of codePoints) {
    if (out.length + cp.length + DIAGNOSTICS_TRUNCATION_MARKER.length > maxLen) break;
    out += cp;
  }
  return `${out}${DIAGNOSTICS_TRUNCATION_MARKER}`;
}

function nonEmptyString(value: unknown): string | undefined {
  if (typeof value !== "string") return undefined;
  const trimmed = value.trim();
  return trimmed.length > 0 ? trimmed : undefined;
}

function sanitizeThreadNamePart(raw: string): string {
  return raw
    .replace(/\s+/g, " ")
    .replace(/[\x00-\x1f\x7f-\x9f]/g, "")
    .replace(/\s+/g, " ")
    .trim();
}

function deriveThreadName(message: string, meta: FeedbackMeta): string {
  for (const line of message.split(/\r\n|\r|\n/)) {
    const cleaned = sanitizeThreadNamePart(line);
    if (cleaned.length > 0) {
      return truncateField(cleaned, MAX_DISCORD_THREAD_NAME_LENGTH);
    }
  }

  const metaParts = [meta.platform, meta.appVersion]
    .map((part) => (part ? sanitizeThreadNamePart(part) : ""))
    .filter(Boolean);
  const fallback =
    metaParts.length > 0 ? `${EMBED_TITLE} (${metaParts.join(" ")})` : EMBED_TITLE;
  return truncateField(fallback, MAX_DISCORD_THREAD_NAME_LENGTH);
}

function isEmptyDialProbe(
  message: string,
  meta: FeedbackMeta,
  screenshots: readonly { blob: Blob; ext: string }[],
  debugLog: { blob: Blob; filename: string } | undefined,
): boolean {
  if (screenshots.length > 0 || debugLog !== undefined) {
    return false;
  }
  if (meta.dialProbeRounds !== undefined) {
    return meta.dialProbeRounds === 0;
  }
  // Legacy fallback for already-shipped app binaries that do not emit
  // structured meta.dialProbeRounds.
  return message === LEGACY_EMPTY_DIAL_PROBE_MESSAGE;
}

function parseMeta(raw: string): FeedbackMeta {
  if (!raw.trim()) return {};
  try {
    const parsed: unknown = JSON.parse(raw);
    if (!parsed || typeof parsed !== "object" || Array.isArray(parsed)) {
      return {};
    }
    const obj = parsed as Record<string, unknown>;
    let diagnostics: string | undefined;
    if (typeof obj.diagnostics === "string") {
      diagnostics = nonEmptyString(obj.diagnostics);
    } else if (obj.diagnostics && typeof obj.diagnostics === "object") {
      diagnostics = nonEmptyString(JSON.stringify(obj.diagnostics));
    }
    if (diagnostics && diagnostics.length > MAX_META_LENGTH) {
      diagnostics = truncateField(diagnostics, MAX_META_LENGTH);
    }
    let dialProbeRounds: number | undefined;
    if (
      typeof obj.dialProbeRounds === "number" &&
      Number.isInteger(obj.dialProbeRounds) &&
      obj.dialProbeRounds >= 0
    ) {
      dialProbeRounds = obj.dialProbeRounds;
    }
    return {
      platform: nonEmptyString(obj.platform),
      appVersion: nonEmptyString(obj.appVersion),
      buildNumber: nonEmptyString(obj.buildNumber),
      osVersion: nonEmptyString(obj.osVersion),
      deviceModel: nonEmptyString(obj.deviceModel),
      diagnostics,
      dialProbeRounds,
    };
  } catch {
    return {};
  }
}

async function handleFeedback(request: Request, env: Env): Promise<Response> {
  const webhookUrl = env.DISCORD_WEBHOOK_URL?.trim();
  if (!webhookUrl) {
    return feedbackJsonResponse({ error: "feedback endpoint not configured" }, 503);
  }

  if (env.FEEDBACK_RATE_LIMITER) {
    const key = request.headers.get("CF-Connecting-IP")?.trim() || "unknown";
    const { success } = await env.FEEDBACK_RATE_LIMITER.limit({ key });
    if (!success) {
      return feedbackJsonResponse(
        { error: "too many feedback submissions; please try again in a minute" },
        429,
        { "Retry-After": "60" },
      );
    }
  }

  const contentType = request.headers.get("Content-Type") || "";
  if (!contentType.toLowerCase().includes("multipart/form-data")) {
    return feedbackJsonResponse({ error: "expected multipart/form-data" }, 400);
  }

  const rawContentLength = request.headers.get("Content-Length");
  if (rawContentLength !== null) {
    const contentLength = Number.parseInt(rawContentLength.trim(), 10);
    if (Number.isFinite(contentLength) && contentLength > MAX_REQUEST_BYTES) {
      return feedbackJsonResponse({ error: "request body too large" }, 413);
    }
  }

  let form: FormData;
  try {
    form = await request.formData();
  } catch {
    return feedbackJsonResponse({ error: "invalid multipart form data" }, 400);
  }

  let message = "";
  const rawMessage = form.get("message");
  if (rawMessage !== null) {
    if (typeof rawMessage !== "string") {
      return feedbackJsonResponse({ error: "message must be a string" }, 400);
    }
    message = rawMessage.trim();
    if (message.length > MAX_MESSAGE_LENGTH) {
      return feedbackJsonResponse(
        { error: `message must be at most ${MAX_MESSAGE_LENGTH} characters` },
        400,
      );
    }
  }

  let contact: string | undefined;
  const rawContact = form.get("contact");
  if (rawContact !== null) {
    if (typeof rawContact !== "string") {
      return feedbackJsonResponse({ error: "contact must be a string" }, 400);
    }
    const trimmed = rawContact.trim();
    if (trimmed.length > MAX_CONTACT_LENGTH) {
      return feedbackJsonResponse(
        { error: `contact must be at most ${MAX_CONTACT_LENGTH} characters` },
        400,
      );
    }
    if (trimmed.length > 0) {
      contact = trimmed;
    }
  }

  let meta: FeedbackMeta = {};
  const rawMeta = form.get("meta");
  if (rawMeta !== null) {
    if (typeof rawMeta !== "string") {
      return feedbackJsonResponse({ error: "meta must be a JSON string" }, 400);
    }
    if (rawMeta.length > MAX_META_LENGTH) {
      return feedbackJsonResponse(
        { error: `meta must be at most ${MAX_META_LENGTH} characters` },
        400,
      );
    }
    meta = parseMeta(rawMeta);
  }

  const screenshots: Array<{ blob: Blob; ext: string }> = [];
  const rawScreenshots = form.getAll("screenshot");
  if (rawScreenshots.length > MAX_SCREENSHOT_COUNT) {
    return feedbackJsonResponse(
      { error: `at most ${MAX_SCREENSHOT_COUNT} screenshots are allowed` },
      400,
    );
  }
  let totalScreenshotBytes = 0;
  for (const rawScreenshot of rawScreenshots) {
    if (typeof rawScreenshot === "string") {
      return feedbackJsonResponse({ error: "screenshot must be a file" }, 400);
    }
    if (rawScreenshot.size > MAX_SCREENSHOT_BYTES) {
      return feedbackJsonResponse({ error: "screenshot exceeds 2 MiB limit" }, 413);
    }
    if (rawScreenshot.size > 0) {
      totalScreenshotBytes += rawScreenshot.size;
      if (totalScreenshotBytes > MAX_TOTAL_SCREENSHOT_BYTES) {
        return feedbackJsonResponse(
          { error: "total screenshots exceed 6 MiB limit" },
          413,
        );
      }
      const mimeType = (rawScreenshot.type || "").split(";")[0].trim().toLowerCase();
      const ext = ALLOWED_IMAGE_EXT[mimeType];
      if (!ext) {
        return feedbackJsonResponse(
          { error: "screenshot must be image/png, image/jpeg, or image/webp" },
          400,
        );
      }
      screenshots.push({ blob: rawScreenshot, ext });
    }
  }

  let debugLog: { blob: Blob; filename: string } | undefined;
  const rawLogs = form.getAll("log");
  if (rawLogs.length > 1) {
    return feedbackJsonResponse(
      { error: "at most 1 debug log file is allowed" },
      400,
    );
  }
  if (rawLogs.length === 1) {
    const rawLog = rawLogs[0];
    if (typeof rawLog === "string") {
      return feedbackJsonResponse({ error: "log must be a file" }, 400);
    }
    if (rawLog.size > MAX_LOG_BYTES) {
      return feedbackJsonResponse({ error: "log exceeds 1 MiB limit" }, 413);
    }
    if (rawLog.size > 0) {
      const mimeType = (rawLog.type || "").split(";")[0].trim().toLowerCase();
      if (!ALLOWED_LOG_MIMES.has(mimeType)) {
        return feedbackJsonResponse(
          { error: "log must be text/plain or application/octet-stream" },
          400,
        );
      }
      const rawName = "name" in rawLog && typeof rawLog.name === "string" ? rawLog.name : undefined;
      debugLog = { blob: rawLog, filename: sanitizeLogFilename(rawName) };
    }
  }

  if (message.length === 0 && screenshots.length === 0) {
    return feedbackJsonResponse(
      { error: "message or screenshot is required" },
      400,
    );
  }

  // Drop empty 0-node/0-round dial-probe reports triggered by the Google Play
  // Pre-launch report Robo crawler on the cloud emulator Google sdk_gphone64_arm64.
  // Acknowledge with 200 without relaying to Discord so automated crawls do not
  // spam #user-feedback while real reports with logs or screenshots still pass through.
  if (isEmptyDialProbe(message, meta, screenshots, debugLog)) {
    return feedbackJsonResponse({ ok: true }, 200);
  }

  const fields: DiscordEmbedField[] = [];
  let remainingBudget = MAX_DISCORD_EMBED_TOTAL - EMBED_TITLE.length - message.length;
  const pushField = (
    name: string,
    rawValue: string,
    maxLen: number,
    inline: boolean,
    truncate: (value: string, limit: number) => string = truncateField,
  ) => {
    const budgetForValue = Math.min(maxLen, remainingBudget - name.length);
    if (budgetForValue < 2) return;
    const value = truncate(rawValue, budgetForValue);
    if (!value) return;
    fields.push({ name, value, inline });
    remainingBudget -= name.length + value.length;
  };

  const platformParts = [meta.platform, meta.osVersion].filter(Boolean);
  if (platformParts.length > 0) {
    pushField("Platform", platformParts.join(" "), MAX_SHORT_FIELD_LENGTH, true);
  }
  if (meta.appVersion || meta.buildNumber) {
    const appValue = meta.appVersion && meta.buildNumber
      ? `${meta.appVersion} (${meta.buildNumber})`
      : (meta.appVersion || meta.buildNumber || "");
    pushField("App", appValue, MAX_SHORT_FIELD_LENGTH, true);
  }
  if (meta.deviceModel) {
    pushField("Device", meta.deviceModel, MAX_SHORT_FIELD_LENGTH, true);
  }
  if (contact) {
    pushField("Contact", contact, MAX_CONTACT_LENGTH, false);
  }
  if (meta.diagnostics) {
    pushField(
      "Diagnostics",
      meta.diagnostics,
      MAX_DISCORD_FIELD_LENGTH,
      false,
      truncateDiagnosticsPreview,
    );
  }

  const screenshotFilename = (index: number, ext: string): string =>
    screenshots.length === 1 ? `screenshot.${ext}` : `screenshot-${index + 1}.${ext}`;

  const embed: Record<string, unknown> = {
    title: EMBED_TITLE,
    color: 0x161616,
    timestamp: new Date().toISOString(),
  };
  if (message.length > 0) {
    embed.description = message;
  }
  if (fields.length > 0) {
    embed.fields = fields;
  }
  if (screenshots.length > 0) {
    embed.image = { url: `attachment://${screenshotFilename(0, screenshots[0].ext)}` };
  }

  const payload = {
    // Required for forum channel webhooks; non-forum destinations ignore this field.
    thread_name: deriveThreadName(message, meta),
    allowed_mentions: { parse: [] },
    embeds: [embed],
  };

  const outbound = new FormData();
  outbound.append("payload_json", JSON.stringify(payload));
  let fileIndex = 0;
  for (let i = 0; i < screenshots.length; i++) {
    const item = screenshots[i];
    outbound.append(`files[${fileIndex++}]`, item.blob, screenshotFilename(i, item.ext));
  }
  if (debugLog) {
    outbound.append(`files[${fileIndex++}]`, debugLog.blob, debugLog.filename);
  }
  if (meta.diagnostics) {
    outbound.append(
      `files[${fileIndex++}]`,
      new Blob([meta.diagnostics], { type: "text/plain; charset=utf-8" }),
      "diagnostics.txt",
    );
  }

  try {
    const upstream = await fetch(webhookUrl, {
      method: "POST",
      body: outbound,
    });
    if (!upstream.ok) {
      return feedbackJsonResponse({ error: "failed to deliver feedback" }, 502);
    }
  } catch {
    return feedbackJsonResponse({ error: "failed to deliver feedback" }, 502);
  }

  return feedbackJsonResponse({ ok: true }, 200);
}

function withHeaders(resp: Response, contentType?: string): Response {
  const headers = new Headers(resp.headers);
  if (contentType) {
    headers.set("Content-Type", contentType);
  }
  headers.set("Referrer-Policy", "no-referrer");
  headers.set("X-Content-Type-Options", "nosniff");
  if ((headers.get("Content-Type") || "").startsWith("text/html")) {
    headers.set("Content-Security-Policy", APP_CSP);
    headers.set("Cache-Control", "public, max-age=300");
  }
  return new Response(resp.body, {
    status: resp.status,
    statusText: resp.statusText,
    headers,
  });
}

export default {
  async fetch(request: Request, env: Env): Promise<Response> {
    const url = new URL(request.url);
    const path = url.pathname;

    if (path === "/feedback") {
      if (request.method !== "POST") {
        return new Response("method not allowed\n", { status: 405 });
      }
      return handleFeedback(request, env);
    }

    if (request.method !== "GET" && request.method !== "HEAD") {
      return new Response("method not allowed\n", { status: 405 });
    }

    // Serve the app HTML at /; client JS reads location.hash (#t=...)
    // to show the pairing banner without ever sending the pairing secret to the
    // server.
    if (path === "/") {
      const assetReq = new Request(new URL("/index.html", url.origin), request);
      const resp = await env.ASSETS.fetch(assetReq);
      return withHeaders(resp, "text/html; charset=utf-8");
    }

    if (path === "/privacy-policy" || path === "/privacy-policy/") {
      const assetReq = new Request(
        new URL("/privacy-policy.html", url.origin),
        request,
      );
      const resp = await env.ASSETS.fetch(assetReq);
      return withHeaders(resp, "text/html; charset=utf-8");
    }

    if (path === "/rex" || path === "/rex/") {
      const assetReq = new Request(
        new URL("/rex.html", url.origin),
        request,
      );
      const resp = await env.ASSETS.fetch(assetReq);
      return withHeaders(resp, "text/html; charset=utf-8");
    }

    if (path === "/.well-known/apple-app-site-association") {
      const teamId = env.TUNN_ASC_TEAM_ID?.trim();
      if (!teamId) {
        return new Response("not found\n", { status: 404 });
      }
      const body = `{"applinks":{"details":[{"appIDs":[${JSON.stringify(`${teamId}.sh.tunn.ios-app`)}],"components":[{"\\/":"\\/*"}]}]}}`;
      return withHeaders(
        new Response(request.method === "HEAD" ? null : body, {
          status: 200,
          headers: { "Cache-Control": "public, max-age=300" },
        }),
        "application/json; charset=utf-8",
      );
    }

    if (path === "/.well-known/assetlinks.json") {
      const fingerprints = (env.TUNN_ANDROID_CERT_SHA256 ?? "")
        .split(",")
        .map((s) => s.trim())
        .filter((s) => s.length > 0);
      if (fingerprints.length === 0) {
        return new Response("not found\n", { status: 404 });
      }
      const body = JSON.stringify([
        {
          relation: ["delegate_permission/common.handle_all_urls"],
          target: {
            namespace: "android_app",
            package_name: "sh.tunn.app",
            sha256_cert_fingerprints: fingerprints,
          },
        },
      ]);
      return withHeaders(
        new Response(request.method === "HEAD" ? null : body, {
          status: 200,
          headers: { "Cache-Control": "public, max-age=300" },
        }),
        "application/json; charset=utf-8",
      );
    }

    if (path === "/.well-known" || path.startsWith("/.well-known/")) {
      return new Response("not found\n", { status: 404 });
    }

    const resp = await env.ASSETS.fetch(request);
    if (resp.status === 404) {
      return new Response("not found\n", { status: 404 });
    }
    return withHeaders(resp);
  },
};

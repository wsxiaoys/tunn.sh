interface Env {
  ASSETS: Fetcher;
}

const APP_CSP =
  "default-src 'none'; style-src 'self'; script-src 'self'; img-src 'self' data:; font-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'";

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
    if (request.method !== "GET" && request.method !== "HEAD") {
      return new Response("method not allowed\n", { status: 405 });
    }

    const url = new URL(request.url);
    const path = url.pathname;

    // Serve the same HTML for /app and /pair; client JS reads location.pathname
    // and location.hash (#t=...) to show the pairing banner on /pair without
    // ever sending the pairing secret to the server.
    if (path === "/" || path === "/app" || path === "/app/" || path === "/pair" || path === "/pair/") {
      const assetReq = new Request(new URL("/app/index.html", url.origin), request);
      const resp = await env.ASSETS.fetch(assetReq);
      return withHeaders(resp, "text/html; charset=utf-8");
    }

    if (path.startsWith("/app/")) {
      const resp = await env.ASSETS.fetch(request);
      if (resp.status === 404) {
        return new Response("not found\n", { status: 404 });
      }
      return withHeaders(resp);
    }

    if (
      path === "/.well-known/apple-app-site-association" ||
      path === "/.well-known/assetlinks.json"
    ) {
      const resp = await env.ASSETS.fetch(request);
      if (resp.status === 404) {
        return new Response("not found\n", { status: 404 });
      }
      return withHeaders(resp, "application/json; charset=utf-8");
    }

    return new Response("not found\n", { status: 404 });
  },
};

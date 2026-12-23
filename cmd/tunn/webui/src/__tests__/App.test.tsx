import {
  act,
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { App } from "../App";
import type { ExitStatus, RewritePrompt, StatusReport } from "../api";
import { formatDirectLine, formatSince } from "../utils";

class MockEventSource {
  static instances: MockEventSource[] = [];
  readonly url: string;
  onopen: ((ev: Event) => void) | null = null;
  onmessage: ((ev: MessageEvent<string>) => void) | null = null;
  onerror: ((ev: Event) => void) | null = null;
  closed = false;

  constructor(url: string) {
    this.url = url;
    MockEventSource.instances.push(this);
  }

  emitOpen() {
    this.onopen?.(new Event("open"));
  }

  emitMessage(data: string) {
    this.onmessage?.(new MessageEvent("message", { data }));
  }

  emitError() {
    this.onerror?.(new Event("error"));
  }

  close() {
    this.closed = true;
  }
}

function makeExit(overrides: Partial<ExitStatus> = {}): ExitStatus {
  return {
    enabled: false,
    status: "idle",
    listen: "127.0.0.1:22880",
    socks5_url: "socks5h://127.0.0.1:22880",
    http_url: "http://127.0.0.1:22880",
    nodes: [
      { name: "alpha", status: "online", relay: true },
      { name: "beta", status: "offline", relay: true, nat: "symmetric" },
      { name: "client-only", status: "online", relay: false },
    ],
    ...overrides,
  };
}

function makeStatus(overrides?: {
  status?: Partial<StatusReport>;
  device?: Partial<StatusReport["device"]>;
  exit?: Partial<ExitStatus>;
}): StatusReport {
  const exit = makeExit(overrides?.exit);
  return {
    running: true,
    pid: 1234,
    mode: "systemd",
    unit_path: "/home/alice/.config/systemd/user/tunn.service",
    state_dir: "/home/alice/.local/state/tunn",
    log_path: "/home/alice/.local/state/tunn/node.log",
    binary: "/usr/local/bin/tunn",
    state: "online",
    node: "devbox",
    room: "myroom",
    relay: "tunn.sh",
    transport: "quic",
    ...overrides?.status,
    device: {
      installed: true,
      running: true,
      mode: "systemd",
      unit_path: "/home/alice/.config/systemd/user/tunn-up.service",
      listen: "127.0.0.1:22879",
      panel_url: "http://127.0.0.1:22879/",
      relay: "tunn.sh",
      log_path: "/home/alice/.local/state/tunn/up.log",
      web_enabled: false,
      pac: "http://127.0.0.1:22879/proxy.pac",
      pac_state: "off",
      applied: [],
      conflicts: [],
      rewrite: {},
      recent_origins: [],
      exit,
      ...overrides?.device,
    },
  };
}

function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

describe("tunn up React panel", () => {
  const originalEventSource = globalThis.EventSource;
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    MockEventSource.instances = [];
    vi.stubGlobal("EventSource", MockEventSource);
    window.history.replaceState({}, "", "/");
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.stubGlobal("EventSource", originalEventSource);
    vi.stubGlobal("fetch", originalFetch);
  });

  it("renders status fields, PAC interfaces, and rewrite rows from /v1/status", async () => {
    const status = makeStatus({
      device: {
        web_enabled: true,
        pac_state: "active",
        applied: ["Wi-Fi", "Ethernet", "USB", "Thunderbolt", "VPN", "Extra"],
        rewrite: {
          "*": false,
          "vite.tunn:5173": true,
          "manual.tunn:3000": false,
        },
        recent_origins: [
          {
            origin: "vite.tunn:5173",
            last_status: 403,
            rewrite_enabled: true,
          },
          {
            origin: "app.tunn:8080",
            last_status: 200,
            rewrite_enabled: false,
          },
        ],
      },
    });

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(status.device.exit);
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);

    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();

    const webToggle = screen.getByRole("switch", { name: "*.tunn Web" });
    expect(webToggle).toHaveAttribute("aria-checked", "true");
    expect(webToggle).toHaveTextContent("ON");

    // Unified Proxy card endpoints & mode pill
    const proxyCard = screen.getByRole("region", { name: "Proxy" });
    expect(proxyCard.querySelector("#proxy-mode-pill")).toHaveTextContent(
      "*.tunn",
    );
    const proxyKV = proxyCard.querySelector("#proxy-kv") as HTMLElement;
    const webKV = proxyCard.querySelector("#web-kv") as HTMLElement;
    expect(
      within(proxyKV).getByText("socks5h://127.0.0.1:22880"),
    ).toBeInTheDocument();
    expect(
      within(proxyKV).getByText("http://127.0.0.1:22880"),
    ).toBeInTheDocument();
    expect(
      within(proxyKV).queryByText("http://127.0.0.1:22879/proxy.pac"),
    ).not.toBeInTheDocument();
    expect(
      within(webKV).getByText("http://127.0.0.1:22879/proxy.pac"),
    ).toBeInTheDocument();

    // PAC state: Active, 6 interfaces, +1 more expand toggle
    expect(screen.getByText("Active")).toBeInTheDocument();
    expect(screen.getByText("6 interfaces")).toBeInTheDocument();
    expect(screen.queryByText("Extra")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "+1 more" }));
    expect(screen.getByText("Extra")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Show less" }),
    ).toBeInTheDocument();

    // Device card is visible on default Device tab; Node card is hidden until switched
    expect(screen.getByRole("tab", { name: "Device" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute(
      "aria-selected",
      "false",
    );
    expect(screen.getByText("Running")).toBeInTheDocument();
    expect(screen.getByText("Enabled")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Node" })).not.toBeInTheDocument();
    expect(screen.queryByText("devbox")).not.toBeInTheDocument();

    // Rewrite rows: recent origin with HTTP 403 pill & override badge, extra sorted origin
    expect(within(proxyCard).getByText("vite.tunn:5173")).toBeInTheDocument();
    expect(within(proxyCard).getByText("app.tunn:8080")).toBeInTheDocument();
    expect(within(proxyCard).getByText("manual.tunn:3000")).toBeInTheDocument();
    expect(within(proxyCard).getByText("HTTP 403")).toBeInTheDocument();
    expect(within(proxyCard).getAllByText("override")).toHaveLength(2);
    expect(
      within(proxyCard).getByRole("switch", {
        name: "Rewrite Host for vite.tunn:5173",
      }),
    ).toHaveAttribute("aria-checked", "true");

    // Switch to Node tab
    fireEvent.click(screen.getByRole("tab", { name: "Node" }));
    expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
    expect(screen.getByRole("heading", { name: "Node" })).toBeInTheDocument();
    expect(screen.getByText("Online")).toBeInTheDocument();
    expect(screen.getByText("pid 1234")).toBeInTheDocument();
    expect(screen.getByText("devbox")).toBeInTheDocument();
    expect(screen.getByText("myroom")).toBeInTheDocument();
    expect(screen.getByText("quic")).toBeInTheDocument();
    expect(
      screen.queryByRole("region", { name: "Proxy" }),
    ).not.toBeInTheDocument();
  });

  it("toggles web proxy via POST /v1/web, refetches status, and displays errors on failure", async () => {
    let webEnabled = false;
    let failNextPost = false;

    const fetchMock = vi.fn(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(makeStatus({ device: { web_enabled: webEnabled } }));
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse(makeExit());
        }
        if (url === "/v1/web" && init?.method === "POST") {
          if (failNextPost) {
            return jsonResponse({ error: "pac locked" }, 500);
          }
          const body = JSON.parse(String(init.body)) as { enabled: boolean };
          webEnabled = body.enabled;
          return jsonResponse({ enabled: webEnabled });
        }
        return jsonResponse({}, 404);
      },
    );
    vi.stubGlobal("fetch", fetchMock);

    render(<App />);

    const webToggle = screen.getByRole("switch", { name: "*.tunn Web" });
    await waitFor(() => expect(webToggle).not.toBeDisabled());
    expect(webToggle).toHaveAttribute("aria-checked", "false");

    // Turn ON
    fireEvent.click(webToggle);
    await waitFor(() => expect(webToggle).toHaveAttribute("aria-checked", "true"));

    const postCall = fetchMock.mock.calls.find(
      ([u, init]) => u === "/v1/web" && init?.method === "POST",
    );
    expect(postCall).toBeDefined();
    expect(postCall?.[1]?.headers).toEqual({
      "Content-Type": "application/json",
    });
    expect(JSON.parse(String(postCall?.[1]?.body))).toEqual({ enabled: true });

    // Turn OFF -> fails
    failNextPost = true;
    fireEvent.click(webToggle);
    expect(
      await screen.findByText("Failed to toggle proxy: pac locked"),
    ).toBeInTheDocument();
  });

  it("filters relay-capable exit nodes, posts selection, and keeps exit error across 3s status polls", async () => {
    vi.useFakeTimers();

    let exitState = makeExit();
    let failNextExitPost = false;

    const fetchMock = vi.fn(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(makeStatus({ exit: exitState }));
        }
        if (url.startsWith("/v1/exit") && (!init || init.method === "GET")) {
          return jsonResponse(exitState);
        }
        if (url === "/v1/exit" && init?.method === "POST") {
          if (failNextExitPost) {
            return jsonResponse({ error: "handshake refused" }, 502);
          }
          const req = JSON.parse(String(init.body)) as {
            enabled?: boolean;
            node?: string;
          };
          exitState = makeExit({
            enabled: Boolean(req.enabled),
            selected_node: req.enabled ? req.node : "",
            status: req.enabled ? "direct" : "idle",
          });
          return jsonResponse(exitState);
        }
        return jsonResponse({}, 404);
      },
    );
    vi.stubGlobal("fetch", fetchMock);

    render(<App />);

    // Flush initial fetches
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    const select = screen.getByLabelText("Exit node") as HTMLSelectElement;
    const options = within(select).getAllByRole("option");
    expect(options.map((o) => o.textContent)).toEqual([
      "alpha (online)",
      "beta (offline, symmetric NAT)",
    ]);
    // Non-relay node must be filtered out
    expect(
      options.some((o) => o.textContent?.includes("client-only")),
    ).toBe(false);

    // Enable exit -> posts {"enabled":true,"node":"alpha"}
    const exitToggle = screen.getByRole("switch", { name: "Exit Node" });
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(exitToggle).toHaveAttribute("aria-checked", "true");
    expect(screen.getByText("*.tunn + exit")).toBeInTheDocument();

    let exitPosts = fetchMock.mock.calls.filter(
      ([u, init]) => u === "/v1/exit" && init?.method === "POST",
    );
    expect(JSON.parse(String(exitPosts[0]?.[1]?.body))).toEqual({
      enabled: true,
      node: "alpha",
    });

    // Switch node while enabled -> posts {"enabled":true,"node":"beta"}
    await act(async () => {
      fireEvent.change(select, { target: { value: "beta" } });
      await Promise.resolve();
      await Promise.resolve();
    });
    exitPosts = fetchMock.mock.calls.filter(
      ([u, init]) => u === "/v1/exit" && init?.method === "POST",
    );
    expect(JSON.parse(String(exitPosts[1]?.[1]?.body))).toEqual({
      enabled: true,
      node: "beta",
    });

    // Trigger a failing POST -> error banner appears
    failNextExitPost = true;
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(
      screen.getByText("Failed to update exit proxy: handshake refused"),
    ).toBeVisible();

    // Advance 3s status poll twice; error banner MUST survive
    const statusCountBefore = fetchMock.mock.calls.filter(
      ([u]) => u === "/v1/status",
    ).length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6000);
    });
    const statusCountAfter = fetchMock.mock.calls.filter(
      ([u]) => u === "/v1/status",
    ).length;
    expect(statusCountAfter).toBeGreaterThanOrEqual(statusCountBefore + 2);
    expect(
      screen.getByText("Failed to update exit proxy: handshake refused"),
    ).toBeVisible();

    // Successful exit action clears the sticky error
    failNextExitPost = false;
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(
      screen.queryByText("Failed to update exit proxy: handshake refused"),
    ).not.toBeInTheDocument();
  });

  it("handles rewrite default toggle, add form, per-origin toggle, and reset", async () => {
    let rewriteRules: Record<string, boolean> = {};
    const status = () =>
      makeStatus({
        device: {
          rewrite: { ...rewriteRules },
          recent_origins: [],
        },
      });

    const rewritePosts: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/web/rewrite" && init?.method === "POST") {
          const body = JSON.parse(String(init.body)) as {
            default?: boolean;
            origin?: string;
            enabled?: boolean;
            remove?: boolean;
          };
          rewritePosts.push(body);
          if (body.default !== undefined) {
            if (body.default) rewriteRules["*"] = true;
            else delete rewriteRules["*"];
          }
          if (body.origin) {
            if (body.remove) delete rewriteRules[body.origin];
            else rewriteRules[body.origin] = Boolean(body.enabled);
          }
          return jsonResponse({ rewrite: { ...rewriteRules } });
        }
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);

    const defaultToggle = screen.getByRole("switch", {
      name: "Rewrite Host to localhost",
    });
    await waitFor(() => expect(defaultToggle).not.toBeDisabled());

    // Default toggle -> {"default": true}
    fireEvent.click(defaultToggle);
    await waitFor(() =>
      expect(defaultToggle).toHaveAttribute("aria-checked", "true"),
    );
    expect(rewritePosts[0]).toEqual({ default: true });

    // Add form -> {"origin": "host.tunn:5173", "enabled": true} and clears input
    const input = screen.getByLabelText(
      "Add origin override (node.tunn:port)",
    ) as HTMLInputElement;
    fireEvent.change(input, { target: { value: "  host.tunn:5173  " } });
    fireEvent.click(screen.getByRole("button", { name: "Add" }));

    await waitFor(() =>
      expect(screen.getByText("host.tunn:5173")).toBeInTheDocument(),
    );
    expect(input.value).toBe("");
    expect(rewritePosts[1]).toEqual({
      origin: "host.tunn:5173",
      enabled: true,
    });

    // Per-origin toggle -> {"origin": "host.tunn:5173", "enabled": false}
    const originToggle = screen.getByRole("switch", {
      name: "Rewrite Host for host.tunn:5173",
    });
    fireEvent.click(originToggle);
    await waitFor(() =>
      expect(originToggle).toHaveAttribute("aria-checked", "false"),
    );
    expect(rewritePosts[2]).toEqual({
      origin: "host.tunn:5173",
      enabled: false,
    });

    // Reset -> {"origin": "host.tunn:5173", "remove": true}
    fireEvent.click(screen.getByRole("button", { name: "Reset" }));
    await waitFor(() =>
      expect(screen.queryByText("host.tunn:5173")).not.toBeInTheDocument(),
    );
    expect(rewritePosts[3]).toEqual({
      origin: "host.tunn:5173",
      remove: true,
    });
  });

  it("loads rewrite prompt banner from ?rewrite_prompt, supports Enable and Dismiss, and rejects unsafe URLs", async () => {
    const promptPayload: RewritePrompt = {
      id: "abc123",
      origin: "vite.tunn:5173",
      url: "http://vite.tunn:5173/dashboard",
      status: 403,
      snippet: "Blocked request. This host is not allowed.",
    };

    const rewritePosts: unknown[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/web/rewrite-prompt?id=abc123") {
          return jsonResponse(promptPayload);
        }
        if (url === "/v1/web/rewrite-prompt?id=evil") {
          return jsonResponse({
            ...promptPayload,
            id: "evil",
            url: "https://evil.example.com/phish",
          });
        }
        if (url === "/v1/web/rewrite" && init?.method === "POST") {
          rewritePosts.push(JSON.parse(String(init.body)));
          return jsonResponse({ rewrite: { "vite.tunn:5173": true } });
        }
        return jsonResponse({}, 404);
      }),
    );

    // 1. Valid prompt -> shows banner, Dismiss hides and clears query param
    window.history.replaceState({}, "", "/?rewrite_prompt=abc123");
    const { unmount } = render(<App />);

    expect(
      await screen.findByText("Blocked request. This host is not allowed."),
    ).toBeVisible();
    expect(screen.getByText("vite.tunn:5173")).toBeVisible();
    expect(screen.getByText("HTTP 403")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(window.location.search).toBe("");
    unmount();

    // 2. Valid prompt -> Enable posts {origin, enabled: true} and clears query param
    window.history.replaceState({}, "", "/?rewrite_prompt=abc123");
    const { unmount: unmount2 } = render(<App />);
    expect(await screen.findByText("vite.tunn:5173")).toBeVisible();

    fireEvent.click(
      screen.getByRole("button", { name: "Enable Rewrite Host & Return" }),
    );
    await waitFor(() => expect(rewritePosts).toHaveLength(1));
    expect(rewritePosts[0]).toEqual({
      origin: "vite.tunn:5173",
      enabled: true,
    });
    expect(window.location.search).toBe("");
    unmount2();

    // 3. Unsafe URL -> rejected, query param cleared, banner stays hidden
    window.history.replaceState({}, "", "/?rewrite_prompt=evil");
    render(<App />);
    await waitFor(() => expect(window.location.search).toBe(""));
    expect(
      screen.queryByRole("region", { name: /rejected the Host header/i }),
    ).not.toBeInTheDocument();
  });

  it("streams logs via EventSource, clears output, and toggles auto-scroll", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await screen.findByText("127.0.0.1:22879");

    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0];
    expect(es.url).toBe("/v1/logs?n=200&follow=1");
    expect(screen.getByText("connecting…")).toBeInTheDocument();

    act(() => {
      es.emitOpen();
    });
    expect(screen.getByText("live")).toBeInTheDocument();

    act(() => {
      es.emitMessage("line one");
      es.emitMessage("line two");
    });
    expect(screen.getByText(/line one/).textContent).toBe(
      "line one\nline two\n",
    );

    // Toggle Auto-scroll
    const autoBtn = screen.getByRole("button", { name: "Auto-scroll" });
    expect(autoBtn).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(autoBtn);
    expect(autoBtn).toHaveAttribute("aria-pressed", "false");

    // Clear logs
    fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    expect(screen.queryByText(/line one/)).not.toBeInTheDocument();

    // Error state
    act(() => {
      es.emitError();
    });
    expect(screen.getByText("reconnecting…")).toBeInTheDocument();
  });

  it("copies values via navigator.clipboard.writeText and flashes Copied", async () => {
    vi.useFakeTimers();

    const writeText = vi.fn(async () => {});
    Object.defineProperty(navigator, "clipboard", {
      value: { writeText },
      configurable: true,
    });

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await act(async () => {
      await Promise.resolve();
      await Promise.resolve();
    });

    const copyButtons = screen.getAllByRole("button", { name: "Copy" });
    expect(copyButtons.length).toBeGreaterThan(0);

    await act(async () => {
      fireEvent.click(copyButtons[0]);
      await Promise.resolve();
    });

    expect(writeText).toHaveBeenCalledWith("socks5h://127.0.0.1:22880");
    expect(copyButtons[0]).toHaveTextContent("Copied");
    expect(copyButtons[0]).toHaveClass("is-copied");

    await act(async () => {
      await vi.advanceTimersByTimeAsync(1400);
    });
    expect(copyButtons[0]).toHaveTextContent("Copy");
    expect(copyButtons[0]).not.toHaveClass("is-copied");
  });

  it("syncs active tab with URL hash and handles hashchange", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        return jsonResponse({}, 404);
      }),
    );

    // Start directly on #node
    window.history.replaceState({}, "", "/#node");
    const { unmount } = render(<App />);

    expect(await screen.findByText("devbox")).toBeInTheDocument();
    const tablist = screen.getByRole("tablist", { name: "Panel sections" });
    const deviceTab = within(tablist).getByRole("tab", { name: "Device" });
    const nodeTab = within(tablist).getByRole("tab", { name: "Node" });

    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(nodeTab).toHaveAttribute("aria-controls", "panel-node");
    expect(deviceTab).toHaveAttribute("aria-selected", "false");
    expect(deviceTab).toHaveAttribute("aria-controls", "panel-device");
    expect(screen.getByRole("tabpanel")).toHaveAttribute(
      "aria-labelledby",
      "tab-node",
    );

    // Clicking Device updates hash to #device
    fireEvent.click(deviceTab);
    expect(window.location.hash).toBe("#device");
    expect(deviceTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("region", { name: "Proxy" })).toBeInTheDocument();

    // External hashchange back to #node
    act(() => {
      window.location.hash = "#node";
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByText("devbox")).toBeInTheDocument();
    unmount();

    // Unknown hash defaults to Device tab
    window.history.replaceState({}, "", "/#unknown");
    render(<App />);
    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Device" })).toHaveAttribute(
      "aria-selected",
      "true",
    );
  });

  it("renders all Node tab fields for connected, reconnecting, and stopped states", async () => {
    const sinceISO = "2026-04-01T10:30:00Z";
    const connectedStatus = makeStatus({
      status: {
        running: true,
        pid: 4242,
        state: "connected",
        node: "workstation-a",
        room: "example-room",
        relay: "tunn.sh",
        transport: ":443",
        nat: "cone",
        direct_port: 54321,
        candidates: 3,
        shell: "/bin/zsh",
        since: sinceISO,
        mode: "launchd",
        unit_path: "/Users/alice/Library/LaunchAgents/sh.tunn.node.plist",
        binary: "/Users/alice/.local/bin/tunn",
        state_dir: "/Users/alice/.local/state/tunn",
        log_path: "/Users/alice/.local/state/tunn/node.log",
      },
    });

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(connectedStatus);
        if (url.startsWith("/v1/exit"))
          return jsonResponse(connectedStatus.device.exit);
        return jsonResponse({}, 404);
      }),
    );

    window.history.replaceState({}, "", "/#node");
    const { unmount } = render(<App />);

    expect(await screen.findByText("workstation-a")).toBeInTheDocument();
    expect(screen.getByText("Connected")).toHaveClass("pill-ok");
    expect(screen.getByText("pid 4242")).toBeInTheDocument();
    expect(screen.getByText("example-room")).toBeInTheDocument();
    expect(screen.getByText(":443")).toBeInTheDocument();
    expect(
      screen.getByText("cone · udp :54321 (3 candidates)"),
    ).toBeInTheDocument();
    expect(screen.getByText("/bin/zsh")).toBeInTheDocument();
    expect(screen.getByTitle(sinceISO)).toBeInTheDocument();
    expect(screen.getByText("~/.local/bin/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn/node.log")).toBeInTheDocument();
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
    unmount();

    // Reconnecting state with last_error & retry_in
    const reconnectingStatus = makeStatus({
      status: {
        running: true,
        pid: 4242,
        state: "reconnecting",
        last_error: "dial tcp: connection refused",
        retry_in: "8s",
      },
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(reconnectingStatus);
        if (url.startsWith("/v1/exit"))
          return jsonResponse(reconnectingStatus.device.exit);
        return jsonResponse({}, 404);
      }),
    );

    const { unmount: unmount2 } = render(<App />);
    expect(await screen.findByText("Reconnecting")).toHaveClass("pill-warn");
    expect(screen.getByText("retry in 8s")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent(
      "dial tcp: connection refused",
    );
    expect(document.getElementById("tab-node-dot")).toHaveClass("warn");
    unmount2();

    // Stopped state
    const stoppedStatus = makeStatus({
      status: {
        running: false,
        pid: 0,
        state: "",
        node: "",
        room: "",
        relay: "",
        transport: "",
        nat: "",
        direct_port: 0,
        candidates: 0,
        shell: "",
        since: "",
        last_error: "",
        retry_in: "",
      },
    });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(stoppedStatus);
        if (url.startsWith("/v1/exit"))
          return jsonResponse(stoppedStatus.device.exit);
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    expect(await screen.findByText("Stopped")).toHaveClass("pill-muted");
    expect(screen.queryByText("Direct")).not.toBeInTheDocument();
    expect(screen.queryByText("Shell")).not.toBeInTheDocument();
    expect(screen.queryByText("Since")).not.toBeInTheDocument();
    expect(document.getElementById("tab-node-dot")).not.toHaveClass("ok");
    expect(document.getElementById("tab-node-dot")).not.toHaveClass("warn");
  });

  it("supports keyboard navigation (Arrow/Home/End) across tabs", async () => {
    const status = makeStatus();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(status.device.exit);
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();

    const deviceTab = screen.getByRole("tab", { name: "Device" });
    const nodeTab = screen.getByRole("tab", { name: "Node" });

    deviceTab.focus();
    fireEvent.keyDown(deviceTab, { key: "ArrowRight" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(nodeTab);

    fireEvent.keyDown(nodeTab, { key: "Home" });
    expect(deviceTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(deviceTab);

    fireEvent.keyDown(deviceTab, { key: "End" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(nodeTab);

    fireEvent.keyDown(nodeTab, { key: "ArrowLeft" });
    expect(deviceTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(deviceTab);
  });

  it("formats direct path and since timestamps for edge cases", () => {
    expect(formatDirectLine("", 0, 0)).toBe("");
    expect(formatDirectLine("", 0, 3)).toBe("3 candidates");
    expect(formatDirectLine("", 54321, 0)).toBe("udp :54321");
    expect(formatDirectLine("cone", 0, 1)).toBe("cone (1 candidates)");
    expect(formatDirectLine("symmetric", 40000, 2)).toBe(
      "symmetric · udp :40000 (2 candidates)",
    );
    expect(formatSince("")).toBe("");
    expect(formatSince("not-a-date")).toBe("not-a-date");
    expect(formatSince("2026-04-01T10:30:00Z")).not.toBe("");
  });

  it("displays amp when exit status is peer-relay", async () => {
    const exitState = makeExit({
      enabled: true,
      selected_node: "alpha",
      status: "peer-relay",
    });
    const status = makeStatus({ exit: exitState });
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(exitState);
        return jsonResponse({}, 404);
      }),
    );

    const { container } = render(<App />);
    await waitFor(() => {
      const pill = container.querySelector("#exit-status-pill");
      expect(pill?.textContent).toBe("amp");
    });
  });
});

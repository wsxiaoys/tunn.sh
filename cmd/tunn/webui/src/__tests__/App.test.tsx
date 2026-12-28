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
import { renderToStaticMarkup } from "react-dom/server";
import { App } from "../App";
import { TopologyView } from "../components/TopologyView";
import type {
  ExitStatus,
  PingResult,
  RewritePrompt,
  StatusReport,
} from "../api";
import { THEME_STORAGE_KEY } from "../theme";
import { formatDirectLine, formatSince, nodePanelUrl } from "../utils";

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
      {
        name: "alpha",
        status: "online",
        platform: "linux/amd64",
        nat: "cone",
        note: "Primary exit box in test-room",
        relay: true,
      },
      {
        name: "beta",
        status: "offline",
        platform: "darwin/arm64",
        relay: true,
        nat: "symmetric",
      },
      {
        name: "client-only",
        status: "online",
        platform: "linux/arm64",
        relay: false,
      },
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
    log_path: "/home/alice/.local/state/tunn/daemon.log",
    notes_path: "/home/alice/.config/tunn.sh/NOTES.md",
    binary: "/usr/local/bin/tunn",
    state: "connected",
    node: "workstation-a",
    room: "test-room",
    relay: "tunn.sh",
    transport: ":22",
    ...overrides?.status,
    device: {
      installed: true,
      running: true,
      mode: "systemd",
      unit_path: "/home/alice/.config/systemd/user/tunn.service",
      listen: "127.0.0.1:22879",
      panel_url: "http://127.0.0.1:22879/",
      relay: "tunn.sh",
      log_path: "/home/alice/.local/state/tunn/daemon.log",
      web_enabled: false,
      pac: "http://127.0.0.1:22879/proxy.pac",
      pac_state: "off",
      applied: [],
      conflicts: [],
      rewrite: {},
      recent_origins: [],
      sessions: [],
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

describe("tunn up React control room", () => {
  const originalEventSource = globalThis.EventSource;
  const originalFetch = globalThis.fetch;

  beforeEach(() => {
    MockEventSource.instances = [];
    vi.stubGlobal("EventSource", MockEventSource);
    window.localStorage.clear();
    delete document.documentElement.dataset.theme;
    window.history.replaceState({}, "", "/");
  });

  afterEach(() => {
    cleanup();
    vi.useRealTimers();
    vi.stubGlobal("EventSource", originalEventSource);
    vi.stubGlobal("fetch", originalFetch);
  });

  it("defaults to Topology tab with 4 KPI plates, active exit & dial links, and on-demand Ping", async () => {
    const pingResp: PingResult = {
      target: "alpha",
      caller_nat: "cone",
      node_nat: "cone",
      verdict: "direct-wan",
      routes: [
        { route: "direct-lan", status: "skipped", detail: "no lan" },
        {
          route: "direct-wan",
          status: "ok",
          avg_ms: 12.4,
          min_ms: 11.2,
          p95_ms: 14.1,
          count: 3,
        },
        { route: "peer-relay", status: "ok", amp: true, avg_ms: 21.8, count: 3 },
        { route: "relay", status: "ok", avg_ms: 41.0, count: 3 },
      ],
    };

    const status = makeStatus({
      exit: {
        enabled: true,
        selected_node: "alpha",
        status: "peer-relay",
      },
      device: {
        sessions: [
          {
            pid: 9001,
            target: "client-only",
            port: "22",
            route: "direct-wan",
            rtt_ms: 15,
            started_at: "2026-04-01T10:00:00Z",
            updated_at: "2026-04-01T10:00:01Z",
          },
        ],
      },
    });

    const fetchMock = vi.fn(
      async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(status.device.exit);
        if (url === "/v1/ping" && (!init || init.method === "GET")) {
          return jsonResponse({ results: {} });
        }
        if (url === "/v1/ping" && init?.method === "POST") {
          return jsonResponse(pingResp);
        }
        return jsonResponse({}, 404);
      },
    );
    vi.stubGlobal("fetch", fetchMock);

    const { container } = render(<App />);

    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Topology" })).toHaveAttribute(
      "aria-selected",
      "true",
    );

    // 4 KPI plates
    expect(container.querySelector("#kpi-local-proxy")).toHaveTextContent(
      "127.0.0.1:22880",
    );
    expect(container.querySelector("#kpi-exit-path")).toHaveTextContent(
      "AMP · GENEVE",
    );
    expect(container.querySelector("#kpi-exit-node")).toHaveTextContent(
      "alpha",
    );
    expect(container.querySelector("#kpi-daemon")).toHaveTextContent("PID 1234");

    // Isometric map shows relay tower, AMP exit L-bend, and active dial session
    expect(screen.getByTestId("topo-relay-tower")).toBeInTheDocument();
    const exitLink = screen.getByTestId("topo-exit-link");
    expect(exitLink).toHaveAttribute("data-route", "amp");
    expect(screen.getByText("VIA AMP · UDP")).toBeInTheDocument();
    expect(
      screen.getByTestId("topo-dial-link-client-only"),
    ).toBeInTheDocument();
    expect(screen.getByText("SSH · DIRECT")).toBeInTheDocument();

    // Inspector shows selected exit node alpha + NOTES.md description
    expect(container.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );
    expect(container.querySelector("#inspector-node-note")).toHaveTextContent(
      "Primary exit box in test-room",
    );

    // Click Ping -> POST /v1/ping and renders 4-route ping strip
    fireEvent.click(screen.getByRole("button", { name: "Ping" }));
    expect(await screen.findByText("12.4 ms")).toBeInTheDocument();
    expect(screen.getByText("21.8 ms")).toBeInTheDocument();
    expect(screen.getByText("41.0 ms")).toBeInTheDocument();
    expect(screen.getByText("PEER AMP")).toBeInTheDocument();
  });

  it("persists SYS | LIGHT | DARK theme toggle to localStorage and document dataset", async () => {
    const status = makeStatus();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(status.device.exit);
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await screen.findByText("127.0.0.1:22879");

    const themeGroup = screen.getByRole("group", { name: "Theme" });
    const sysBtn = within(themeGroup).getByRole("button", { name: "SYS" });
    const lightBtn = within(themeGroup).getByRole("button", { name: "LIGHT" });
    const darkBtn = within(themeGroup).getByRole("button", { name: "DARK" });

    expect(sysBtn).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(darkBtn);
    expect(darkBtn).toHaveAttribute("aria-pressed", "true");
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");

    fireEvent.click(lightBtn);
    expect(lightBtn).toHaveAttribute("aria-pressed", "true");
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");

    // Compact mobile theme-cycle button stays in sync and cycles light -> dark -> system -> light
    const cycleBtn = document.getElementById("theme-cycle") as HTMLButtonElement;
    expect(cycleBtn).toBeInTheDocument();
    expect(cycleBtn).toHaveAttribute("aria-label", "Theme: Light (switch to Dark)");

    fireEvent.click(cycleBtn);
    expect(cycleBtn).toHaveAttribute("aria-label", "Theme: Dark (switch to System)");
    expect(darkBtn).toHaveAttribute("aria-pressed", "true");
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("dark");
    expect(document.documentElement.dataset.theme).toBe("dark");

    fireEvent.click(cycleBtn);
    expect(cycleBtn).toHaveAttribute("aria-label", "Theme: System (switch to Light)");
    expect(sysBtn).toHaveAttribute("aria-pressed", "true");
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("system");

    fireEvent.click(cycleBtn);
    expect(cycleBtn).toHaveAttribute("aria-label", "Theme: Light (switch to Dark)");
    expect(lightBtn).toHaveAttribute("aria-pressed", "true");
    expect(window.localStorage.getItem(THEME_STORAGE_KEY)).toBe("light");
    expect(document.documentElement.dataset.theme).toBe("light");
  });

  it("renders status fields, PAC interfaces, and rewrite rows on Device tab", async () => {
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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

    // Device tab selected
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
    expect(
      screen.queryByRole("heading", { name: "Node" }),
    ).not.toBeInTheDocument();

    // Rewrite rows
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
    expect(document.getElementById("st-node-badge")).toHaveTextContent("Connected");
    expect(screen.getByText("pid 1234")).toBeInTheDocument();
    expect(screen.getByText("workstation-a")).toBeInTheDocument();
    expect(screen.getByText("test-room")).toBeInTheDocument();
    expect(screen.getByText(":22")).toBeInTheDocument();
    expect(screen.getByText("~/.config/tunn.sh/NOTES.md")).toBeInTheDocument();
    expect(
      screen.queryByRole("region", { name: "Proxy" }),
    ).not.toBeInTheDocument();
  });

  it("toggles web proxy via POST /v1/web, refetches status, and displays errors on failure", async () => {
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") {
          return jsonResponse({ results: {} });
        }
        if (url === "/v1/web" && init?.method === "POST") {
          if (failNextPost) {
            return jsonResponse({ error: "pac locked" }, 500);
          }
          const body = JSON.parse(String(init.body)) as { enabled: boolean };
          webEnabled = body.enabled;
          return jsonResponse({
            enabled: webEnabled,
            pac_url: "http://127.0.0.1:22879/proxy.pac",
            pac_state: webEnabled ? "active" : "off",
          });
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
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") {
          return jsonResponse({ results: {} });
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
    expect(
      options.some((o) => o.textContent?.includes("client-only")),
    ).toBe(false);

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

    failNextExitPost = true;
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(
      screen.getByText("Failed to update exit proxy: handshake refused"),
    ).toBeVisible();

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
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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

    fireEvent.click(defaultToggle);
    await waitFor(() =>
      expect(defaultToggle).toHaveAttribute("aria-checked", "true"),
    );
    expect(rewritePosts[0]).toEqual({ default: true });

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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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
    await waitFor(() => expect(window.location.search).toBe(""));
    unmount2();

    window.history.replaceState({}, "", "/?rewrite_prompt=evil");
    render(<App />);
    await waitFor(() => expect(window.location.search).toBe(""));
    expect(
      screen.queryByRole("region", { name: /rejected the Host header/i }),
    ).not.toBeInTheDocument();
  });

  it("streams logs via EventSource, clears output, and toggles auto-scroll", async () => {
    window.history.replaceState({}, "", "/#device");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await screen.findByText("127.0.0.1:22879");

    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0];
    expect(es.url).toBe("/v1/logs?n=200&follow=1&source=device");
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

    const autoBtn = screen.getByRole("button", { name: "Auto-scroll" });
    expect(autoBtn).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(autoBtn);
    expect(autoBtn).toHaveAttribute("aria-pressed", "false");

    fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    expect(screen.queryByText(/line one/)).not.toBeInTheDocument();

    act(() => {
      es.emitError();
    });
    expect(screen.getByText("reconnecting…")).toBeInTheDocument();
  });

  it("copies values via navigator.clipboard.writeText and flashes Copied", async () => {
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    window.history.replaceState({}, "", "/#node");
    const { unmount } = render(<App />);

    expect(await screen.findByText("workstation-a")).toBeInTheDocument();
    const tablist = screen.getByRole("tablist", { name: "Panel sections" });
    const topoTab = within(tablist).getByRole("tab", { name: "Topology" });
    const deviceTab = within(tablist).getByRole("tab", { name: "Device" });
    const nodeTab = within(tablist).getByRole("tab", { name: "Node" });

    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(nodeTab).toHaveAttribute("aria-controls", "panel-node");
    expect(deviceTab).toHaveAttribute("aria-selected", "false");
    expect(topoTab).toHaveAttribute("aria-selected", "false");

    fireEvent.click(deviceTab);
    expect(window.location.hash).toBe("#device");
    expect(deviceTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("region", { name: "Proxy" })).toBeInTheDocument();

    act(() => {
      window.location.hash = "#node";
      window.dispatchEvent(new HashChangeEvent("hashchange"));
    });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(screen.getByText("workstation-a")).toBeInTheDocument();
    unmount();

    // Unknown hash defaults to Topology tab
    window.history.replaceState({}, "", "/#unknown");
    render(<App />);
    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Topology" })).toHaveAttribute(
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
        room: "test-room",
        relay: "tunn.sh",
        transport: ":443 fallback",
        nat: "cone",
        direct_port: 54321,
        candidates: 3,
        shell: "/bin/zsh",
        since: sinceISO,
        mode: "launchd",
        unit_path: "/Users/alice/Library/LaunchAgents/sh.tunn.node.plist",
        binary: "/Users/alice/.local/bin/tunn",
        state_dir: "/Users/alice/.local/state/tunn",
        log_path: "/Users/alice/.local/state/tunn/daemon.log",
        notes_path: "/Users/alice/.config/tunn.sh/NOTES.md",
      },
    });

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(connectedStatus);
        if (url.startsWith("/v1/exit"))
          return jsonResponse(connectedStatus.device.exit);
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    window.history.replaceState({}, "", "/#node");
    const { unmount } = render(<App />);

    expect(await screen.findByText("workstation-a")).toBeInTheDocument();
    expect(document.getElementById("st-node-badge")).toHaveTextContent(
      "Connected",
    );
    expect(document.getElementById("st-node-badge")).toHaveClass("pill-ok");
    expect(screen.getByText("pid 4242")).toBeInTheDocument();
    expect(screen.getByText("test-room")).toBeInTheDocument();
    expect(screen.getByText(":443 fallback")).toBeInTheDocument();
    expect(
      screen.getByText("cone · udp :54321 (3 candidates)"),
    ).toBeInTheDocument();
    expect(screen.getByText("/bin/zsh")).toBeInTheDocument();
    expect(screen.getByTitle(sinceISO)).toBeInTheDocument();
    expect(screen.getByText("~/.local/bin/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn/daemon.log")).toBeInTheDocument();
    expect(screen.getByText("~/.config/tunn.sh/NOTES.md")).toBeInTheDocument();
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
    unmount();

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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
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

  it("supports keyboard navigation (Arrow/Home/End) across 3 tabs", async () => {
    const status = makeStatus();
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) return jsonResponse(status.device.exit);
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();

    const topoTab = screen.getByRole("tab", { name: "Topology" });
    const deviceTab = screen.getByRole("tab", { name: "Device" });
    const nodeTab = screen.getByRole("tab", { name: "Node" });

    topoTab.focus();
    fireEvent.keyDown(topoTab, { key: "ArrowRight" });
    expect(deviceTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(deviceTab);

    fireEvent.keyDown(deviceTab, { key: "ArrowRight" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(nodeTab);

    fireEvent.keyDown(nodeTab, { key: "Home" });
    expect(topoTab).toHaveAttribute("aria-selected", "true");
    expect(document.activeElement).toBe(topoTab);

    fireEvent.keyDown(topoTab, { key: "End" });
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
    window.history.replaceState({}, "", "/#device");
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
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    const { container } = render(<App />);
    await waitFor(() => {
      const pill = container.querySelector("#exit-status-pill");
      expect(pill?.textContent).toBe("amp");
    });
  });

  it("highlights the default topology node on initial render without a null-selection frame", () => {
    const status = makeStatus({ exit: { enabled: false } });
    // renderToStaticMarkup never runs useEffect, proving the default node is selected on frame 1
    const html = renderToStaticMarkup(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    expect(html).toContain('id="inspector-node-name">alpha</strong>');
    expect(html).toContain('aria-label="Inspect node alpha"');
    // With exit disabled, var(--kb-signal) on a node plate stroke only appears when isSelected is true
    expect(html).toContain('stroke="var(--kb-signal)"');
  });

  it("updates URL hash via replaceState on tab clicks while preserving hashchange navigation", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") return jsonResponse(makeStatus());
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    window.history.replaceState({}, "", "/#device");
    const replaceStateSpy = vi.spyOn(window.history, "replaceState");
    const onHashChange = vi.fn();
    window.addEventListener("hashchange", onHashChange);

    try {
      const { container } = render(<App />);
      expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();

      replaceStateSpy.mockClear();
      fireEvent.click(screen.getByRole("tab", { name: "Topology" }));
      expect(replaceStateSpy).toHaveBeenCalledWith(null, "", "#topology");
      expect(window.location.hash).toBe("#topology");
      expect(onHashChange).not.toHaveBeenCalled();
      expect(container.querySelector("#inspector-node-name")).toHaveTextContent(
        "alpha",
      );

      act(() => {
        window.location.hash = "#node";
        window.dispatchEvent(new HashChangeEvent("hashchange"));
      });
      expect(onHashChange).toHaveBeenCalledTimes(1);
      expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute(
        "aria-selected",
        "true",
      );
    } finally {
      window.removeEventListener("hashchange", onHashChange);
      replaceStateSpy.mockRestore();
    }
  });

  it("renders infinite isometric grid pattern and grid-routed AMP halo links without floating link badges", () => {
    const status = makeStatus({
      exit: {
        enabled: true,
        selected_node: "alpha",
        status: "peer-relay",
      },
      device: {
        sessions: [
          {
            pid: 9002,
            target: "client-only",
            port: "22",
            route: "peer-relay",
            amp: true,
            rtt_ms: 19,
            started_at: "2026-04-01T10:00:00Z",
            updated_at: "2026-04-01T10:00:01Z",
          },
        ],
      },
    });

    const { container } = render(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    const svg = container.querySelector("svg.topo-svg");
    expect(svg).toBeInTheDocument();

    // Infinite 2:1 isometric grid <pattern> referenced by oversized floor <rect>
    const pattern = svg?.querySelector("defs pattern");
    expect(pattern).toBeInTheDocument();
    const patternId = pattern?.getAttribute("id");
    expect(patternId).toMatch(/^topo-iso-grid-[a-zA-Z0-9_-]+$/);
    expect(pattern?.getAttribute("width")).toBe("108");
    expect(pattern?.getAttribute("height")).toBe("54");
    const floorRect = svg?.querySelector(`rect[fill="url(#${patternId})"]`);
    expect(floorRect).toBeInTheDocument();

    // AMP exit link renders halo + dual-lane curved paths without a fake corner <polygon>
    const exitLink = screen.getByTestId("topo-exit-link");
    expect(exitLink).toHaveAttribute("data-route", "amp");
    expect(exitLink.querySelector("polygon")).toBeNull();
    expect(exitLink.querySelector("path.link-amp-halo")).toBeInTheDocument();
    expect(exitLink.querySelector("path.link-flow-tx-amp")).toBeInTheDocument();
    expect(exitLink.querySelector("path.link-flow-rx-amp")).toBeInTheDocument();

    // Peer-relay dial link also uses curved AMP effect without corner <polygon>
    const dialLink = screen.getByTestId("topo-dial-link-client-only");
    expect(dialLink.querySelector("polygon")).toBeNull();
    expect(dialLink.querySelector("path.link-amp-halo")).toBeInTheDocument();
    expect(dialLink.querySelector("path.link-flow-tx-amp")).toBeInTheDocument();
    expect(dialLink.querySelector("path.link-flow-rx-amp")).toBeInTheDocument();

    // Link route info is conveyed via line styling + accessible <title>/aria-label,
    // not floating text boxes on the map
    expect(screen.queryByTestId("topo-link-badges")).not.toBeInTheDocument();
    expect(exitLink).toHaveAttribute("aria-label", "VIA AMP · UDP");
    expect(exitLink.querySelector("title")?.textContent).toBe("VIA AMP · UDP");
    expect(dialLink).toHaveAttribute("data-route", "amp");
    expect(dialLink.querySelector("title")?.textContent).toBe("SSH · AMP");
  });

  it("renders inbound SSH/Exit sessions, device peers without Ping, and non-overlapping dual links", () => {
    const status = makeStatus({
      exit: {
        enabled: true,
        selected_node: "alpha",
        status: "direct-wan",
      },
      status: {
        inbound_sessions: [
          {
            id: "ssh-1",
            service: "ssh",
            peer: "alpha",
            peer_kind: "node",
            route: "direct-lan",
            started_at: "2026-04-01T10:05:00Z",
            updated_at: "2026-04-01T10:05:00Z",
          },
          {
            id: "exit-2",
            service: "exit",
            peer: "tablet-1",
            peer_kind: "device",
            route: "peer-relay",
            started_at: "2026-04-01T10:04:00Z",
            updated_at: "2026-04-01T10:04:00Z",
          },
          {
            id: "ssh-3",
            service: "ssh",
            peer: "mobile-2",
            peer_kind: "device",
            route: "relay",
            started_at: "2026-04-01T10:03:00Z",
            updated_at: "2026-04-01T10:03:00Z",
          },
        ],
      },
    });

    const { container } = render(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    // Header pill reflects inbound count and legend includes Inbound swatch
    expect(screen.getByText("3 inbound sessions")).toBeInTheDocument();
    expect(screen.getByText("Inbound")).toBeInTheDocument();

    // Relay tower shows active when an inbound session uses relay
    const relayTower = screen.getByTestId("topo-relay-tower");
    expect(relayTower.textContent).toContain("ssh relay active");

    // Dual outbound (exit) + inbound (ssh) to alpha use distinct bends so paths don't overlap
    const exitLink = screen.getByTestId("topo-exit-link");
    const inboundAlpha = screen.getByTestId("topo-inbound-link-alpha");
    expect(inboundAlpha).toHaveAttribute("data-route", "direct");
    expect(inboundAlpha).toHaveAttribute("data-service", "ssh");
    expect(inboundAlpha).toHaveAttribute("data-bend", "alt");
    const exitD = exitLink.querySelector("path.link-flow-tx")?.getAttribute("d");
    const inboundD = inboundAlpha
      .querySelector("path.link-flow-tx")
      ?.getAttribute("d");
    expect(exitD).toBeTruthy();
    expect(inboundD).toBeTruthy();
    expect(inboundD).not.toBe(exitD);

    // Inbound exit via peer-relay renders AMP dual-lane styling in emerald green
    const inboundTablet = screen.getByTestId("topo-inbound-link-tablet-1");
    expect(inboundTablet).toHaveAttribute("data-route", "amp");
    expect(inboundTablet).toHaveAttribute("data-service", "exit");
    expect(inboundTablet.querySelector("path.link-amp-halo")).toBeInTheDocument();
    expect(
      inboundTablet.querySelector("path.link-flow-tx-amp"),
    ).toHaveAttribute("stroke", "var(--kb-ok)");

    // Inbound relay session routes through relay
    const inboundMobile = screen.getByTestId("topo-inbound-link-mobile-2");
    expect(inboundMobile).toHaveAttribute("data-route", "relay");

    // Default selected node (alpha) shows inbound SSH pill and Ping button
    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );
    expect(inspector.textContent).toContain("IN · SSH · DIRECT LAN");
    expect(inspector.querySelector(".pill.pill-ok")).toHaveTextContent(
      "IN · SSH · DIRECT LAN",
    );
    expect(
      inspector.querySelector("#inspector-ping-btn"),
    ).toBeInTheDocument();

    // Selecting pure client device (tablet-1) shows inbound Exit pill and hides Ping button
    fireEvent.click(screen.getByLabelText("Inspect node tablet-1"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "tablet-1",
    );
    expect(inspector.querySelector(".pill.pill-ok")).toHaveTextContent(
      "IN · EXIT · PEER RELAY",
    );
    expect(
      inspector.querySelector("#inspector-ping-btn"),
    ).not.toBeInTheDocument();
  });

  it("renders simultaneous out/in header pill, multiple inbound pills for one peer, and hides Ping for unknown peers", () => {
    const status = makeStatus({
      exit: { enabled: false },
      device: {
        sessions: [
          {
            pid: 4242,
            target: "alpha",
            port: "22",
            route: "direct-lan",
            started_at: "2026-04-01T10:00:00Z",
            updated_at: "2026-04-01T10:00:01Z",
          },
        ],
      },
      status: {
        inbound_sessions: [
          {
            id: "ssh-10",
            service: "ssh",
            peer: "alpha",
            peer_kind: "node",
            route: "direct-wan",
            started_at: "2026-04-01T10:06:00Z",
            updated_at: "2026-04-01T10:06:00Z",
          },
          {
            id: "exit-11",
            service: "exit",
            peer: "alpha",
            peer_kind: "node",
            route: "peer-relay",
            started_at: "2026-04-01T10:05:00Z",
            updated_at: "2026-04-01T10:05:00Z",
          },
          {
            id: "ssh-12",
            service: "ssh",
            peer: "abcdef123456",
            peer_kind: "unknown",
            route: "relay",
            started_at: "2026-04-01T10:04:00Z",
            updated_at: "2026-04-01T10:04:00Z",
          },
        ],
      },
    });

    const { container } = render(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    // Header pill shows simultaneous outbound + inbound counts
    expect(screen.getByText("1 out · 3 in")).toBeInTheDocument();

    // Inspector for alpha shows both SSH and Exit inbound pills
    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );
    const okPills = Array.from(inspector.querySelectorAll(".pill.pill-ok")).map(
      (el) => el.textContent,
    );
    expect(okPills).toEqual([
      "IN · SSH · DIRECT WAN",
      "IN · EXIT · PEER RELAY",
    ]);

    // Selecting unknown peer hides Ping button
    fireEvent.click(screen.getByLabelText("Inspect node abcdef123456"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "abcdef123456",
    );
    expect(
      inspector.querySelector("#inspector-ping-btn"),
    ).not.toBeInTheDocument();
  });

  it("aggregates duplicate outbound and inbound session badges in Inspector with ×N counts and tooltips", () => {
    const status = makeStatus({
      exit: { enabled: false },
      device: {
        sessions: [
          {
            pid: 1001,
            target: "alpha",
            port: "22",
            route: "direct-wan",
            rtt_ms: 284,
            started_at: "2026-04-01T10:00:00Z",
            updated_at: "2026-04-01T10:00:01Z",
          },
          {
            pid: 1002,
            target: "alpha",
            port: "22",
            route: "direct-wan",
            rtt_ms: 283,
            started_at: "2026-04-01T10:01:00Z",
            updated_at: "2026-04-01T10:01:01Z",
          },
          {
            pid: 1003,
            target: "alpha",
            port: "22",
            route: "peer-relay",
            amp: true,
            rtt_ms: 0,
            started_at: "2026-04-01T10:02:00Z",
            updated_at: "2026-04-01T10:02:01Z",
          },
          {
            pid: 1004,
            target: "alpha",
            port: "22",
            route: "peer-relay",
            amp: true,
            rtt_ms: 139,
            started_at: "2026-04-01T10:03:00Z",
            updated_at: "2026-04-01T10:03:01Z",
          },
          {
            pid: 1005,
            target: "alpha",
            port: "22",
            route: "relay",
            started_at: "2026-04-01T10:04:00Z",
            updated_at: "2026-04-01T10:04:01Z",
          },
          {
            pid: 1006,
            target: "alpha",
            port: "22",
            route: "relay",
            rtt_ms: 0,
            started_at: "2026-04-01T10:05:00Z",
            updated_at: "2026-04-01T10:05:01Z",
          },
          {
            pid: 1007,
            target: "alpha",
            port: "22",
            route: "relay",
            started_at: "2026-04-01T10:06:00Z",
            updated_at: "2026-04-01T10:06:01Z",
          },
        ],
      },
      status: {
        inbound_sessions: [
          ...Array.from({ length: 5 }, (_, i) => ({
            id: `ssh-${i + 1}`,
            service: "ssh",
            peer: "alpha",
            peer_kind: "node",
            route: "direct-wan",
            started_at: "2026-04-01T10:06:00Z",
            updated_at: "2026-04-01T10:06:00Z",
          })),
          {
            id: "exit-1",
            service: "exit",
            peer: "alpha",
            peer_kind: "node",
            route: "peer-relay",
            started_at: "2026-04-01T10:05:00Z",
            updated_at: "2026-04-01T10:05:00Z",
          },
        ],
      },
    });

    const { container } = render(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    // Header pill still shows total raw counts
    expect(screen.getByText("7 out · 6 in")).toBeInTheDocument();

    const inspector = container.querySelector("#topo-inspector")!;
    const outPills = Array.from(inspector.querySelectorAll(".pill.pill-info"));
    expect(outPills.map((el) => el.textContent)).toEqual([
      "SSH · DIRECT ×2 · 283ms",
      "SSH · AMP ×2 · 139ms",
      "SSH · RELAY ×3",
    ]);
    expect(outPills[0].getAttribute("title")).toContain("2 outbound sessions");
    expect(outPills[0].getAttribute("title")).toContain("283–284ms");
    expect(outPills[0].getAttribute("title")).toContain("PID 1001 (284ms)");
    expect(outPills[0].getAttribute("title")).toContain("PID 1002 (283ms)");
    expect(outPills[1].getAttribute("title")).toContain("RTT 139ms");
    expect(outPills[2].getAttribute("title")).toContain("3 outbound sessions");

    const inPills = Array.from(inspector.querySelectorAll(".pill.pill-ok"));
    expect(inPills.map((el) => el.textContent)).toEqual([
      "IN · SSH · DIRECT WAN ×5",
      "IN · EXIT · PEER RELAY",
    ]);
    expect(inPills[0]).toHaveAttribute(
      "title",
      "5 inbound SSH sessions (direct-wan)",
    );
    expect(inPills[1]).toHaveAttribute(
      "title",
      "1 inbound EXIT session (peer-relay)",
    );
  });

  it("renders Node tab live logs (source=node) without WebUI lifecycle buttons", async () => {
    window.history.replaceState({}, "", "/#node");

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: true,
                node_enabled: true,
                device_enabled: true,
                state: "connected",
              },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);

    // Node tab streams source=node logs
    expect(await screen.findByText("Node Logs")).toBeInTheDocument();
    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0];
    expect(es.url).toBe("/v1/logs?n=200&follow=1&source=node");
    act(() => {
      es.emitOpen();
      es.emitMessage("[node] connected to tunn.sh");
    });
    expect(screen.getByText(/\[node\] connected to tunn\.sh/)).toBeInTheDocument();

    // Topbar shows both Device and Node status dots
    expect(document.getElementById("tab-device-dot")).toHaveClass("ok");
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");

    // Node lifecycle buttons are CLI-only and absent from WebUI
    expect(document.getElementById("node-start-btn")).not.toBeInTheDocument();
    expect(document.getElementById("node-stop-btn")).not.toBeInTheDocument();
    expect(document.getElementById("node-reload-btn")).not.toBeInTheDocument();
  });

  it("renders DeviceCard status without Start/Stop Device lifecycle buttons", async () => {
    window.history.replaceState({}, "", "/#device");

    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              device: { running: true },
              status: { device_enabled: true },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("st-dev-badge")).toHaveTextContent("Running"),
    );
    expect(document.getElementById("tab-device-dot")).toHaveClass("ok");
    expect(document.getElementById("device-start-btn")).not.toBeInTheDocument();
    expect(document.getElementById("device-stop-btn")).not.toBeInTheDocument();
  });

  it("auto-selects Node tab on pure-Node machine when URL has no hash", async () => {
    window.history.replaceState({}, "", "/");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: { running: true, node_enabled: true, device_enabled: false },
              device: { running: false },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({ enabled: false, status: "idle" });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
    expect(document.getElementById("tab-device-dot")).not.toHaveClass("ok");
  });

  it("hides Node tab for device-only room role and shows Device + Topology", async () => {
    window.history.replaceState({}, "", "/");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: false,
                node_enabled: false,
                device_enabled: true,
                room_roles: { device: true, node: false },
              },
              device: { running: true },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("tab-node")).not.toBeInTheDocument(),
    );
    expect(document.getElementById("tab-topology")).toBeInTheDocument();
    expect(document.getElementById("tab-device")).toBeInTheDocument();
  });

  it("hides Device tab for node-only room role and auto-selects Node tab", async () => {
    window.history.replaceState({}, "", "/");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: true,
                node_enabled: true,
                device_enabled: false,
                room_roles: { device: false, node: true },
              },
              device: { running: false },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({ enabled: false, status: "idle" });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("tab-device")).not.toBeInTheDocument(),
    );
    expect(document.getElementById("tab-topology")).toBeInTheDocument();
    await waitFor(() =>
      expect(document.getElementById("tab-node")).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
  });

  it("shows all three tabs for dual-role and when room_roles is omitted (fail-open)", async () => {
    for (const roomRoles of [{ device: true, node: true }, undefined]) {
      cleanup();
      window.history.replaceState({}, "", "/");
      vi.stubGlobal(
        "fetch",
        vi.fn(async (input: RequestInfo | URL) => {
          const url = String(input);
          if (url === "/v1/status") {
            return jsonResponse(
              makeStatus({
                status: {
                  running: false,
                  node_enabled: false,
                  device_enabled: false,
                  room_roles: roomRoles,
                },
                device: { running: false },
              }),
            );
          }
          if (url.startsWith("/v1/exit")) {
            return jsonResponse({ enabled: false, status: "idle" });
          }
          if (url === "/v1/ping") return jsonResponse({ results: {} });
          return jsonResponse({}, 404);
        }),
      );

      render(<App />);
      await waitFor(() =>
        expect(document.getElementById("conn-status")).toHaveTextContent(
          "Connected",
        ),
      );
      expect(document.getElementById("tab-topology")).toBeInTheDocument();
      expect(document.getElementById("tab-device")).toBeInTheDocument();
      expect(document.getElementById("tab-node")).toBeInTheDocument();
    }
  });

  it("keeps Device or Node tab visible when that subsystem is running locally despite room_roles=false", async () => {
    // Device running locally while room_roles.device=false
    window.history.replaceState({}, "", "/");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: false,
                room_roles: { device: false, node: true },
              },
              device: { running: true },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("conn-status")).toHaveTextContent(
        "Connected",
      ),
    );
    expect(document.getElementById("tab-device")).toBeInTheDocument();
    expect(document.getElementById("tab-node")).toBeInTheDocument();

    // Node running locally while room_roles.node=false
    cleanup();
    window.history.replaceState({}, "", "/");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: true,
                room_roles: { device: true, node: false },
              },
              device: { running: false },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({ enabled: false, status: "idle" });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("conn-status")).toHaveTextContent(
        "Connected",
      ),
    );
    expect(document.getElementById("tab-device")).toBeInTheDocument();
    expect(document.getElementById("tab-node")).toBeInTheDocument();
  });

  it("falls back to Topology and updates hash when URL hash targets a hidden tab", async () => {
    window.history.replaceState({}, "", "/#node");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: false,
                node_enabled: false,
                device_enabled: true,
                room_roles: { device: true, node: false },
              },
              device: { running: true },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) return jsonResponse(makeExit());
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("tab-topology")).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
    expect(document.getElementById("tab-node")).not.toBeInTheDocument();
    await waitFor(() => expect(window.location.hash).toBe("#topology"));

    // Also verify #device fallback when device tab is hidden
    cleanup();
    window.history.replaceState({}, "", "/#device");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: true,
                node_enabled: true,
                device_enabled: false,
                room_roles: { device: false, node: true },
              },
              device: { running: false },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({ enabled: false, status: "idle" });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("tab-topology")).toHaveAttribute(
        "aria-selected",
        "true",
      ),
    );
    expect(document.getElementById("tab-device")).not.toBeInTheDocument();
    await waitFor(() => expect(window.location.hash).toBe("#topology"));
  });

  it("cycles keyboard navigation only through visible tabs", async () => {
    window.history.replaceState({}, "", "/#topology");
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL) => {
        const url = String(input);
        if (url === "/v1/status") {
          return jsonResponse(
            makeStatus({
              status: {
                running: true,
                node_enabled: true,
                device_enabled: false,
                room_roles: { device: false, node: true },
              },
              device: { running: false },
            }),
          );
        }
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({ enabled: false, status: "idle" });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    render(<App />);
    await waitFor(() =>
      expect(document.getElementById("tab-device")).not.toBeInTheDocument(),
    );

    const topoTab = document.getElementById("tab-topology")!;
    const nodeTab = document.getElementById("tab-node")!;
    expect(topoTab).toHaveAttribute("aria-selected", "true");

    // ArrowRight skips hidden Device tab and lands on Node
    fireEvent.keyDown(topoTab, { key: "ArrowRight" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");

    // ArrowRight wraps from Node back to Topology
    fireEvent.keyDown(nodeTab, { key: "ArrowRight" });
    expect(topoTab).toHaveAttribute("aria-selected", "true");

    // ArrowLeft from Topology wraps to Node
    fireEvent.keyDown(topoTab, { key: "ArrowLeft" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");

    // Home goes to Topology, End goes to Node
    fireEvent.keyDown(nodeTab, { key: "Home" });
    expect(topoTab).toHaveAttribute("aria-selected", "true");
    fireEvent.keyDown(topoTab, { key: "End" });
    expect(nodeTab).toHaveAttribute("aria-selected", "true");
  });

  it("shows stopped state and disables ProxyCard mutation controls when device is stopped", async () => {
    window.history.replaceState({}, "", "/#topology");
    const status = makeStatus({
      status: {
        running: true,
        node_enabled: true,
        device_enabled: false,
        room_roles: { device: true, node: true },
      },
      device: {
        running: false,
        web_enabled: false,
        pac_state: "off",
        rewrite: { "manual.tunn:3000": true },
        recent_origins: [
          { origin: "vite.tunn:5173", last_status: 403, rewrite_enabled: false },
        ],
      },
    });
    const postCalls: string[] = [];
    vi.stubGlobal(
      "fetch",
      vi.fn(async (input: RequestInfo | URL, init?: RequestInit) => {
        const url = String(input);
        if (init?.method === "POST") {
          postCalls.push(url);
          return jsonResponse({ error: "device subsystem is stopped" }, 409);
        }
        if (url === "/v1/status") return jsonResponse(status);
        if (url.startsWith("/v1/exit")) {
          return jsonResponse({
            enabled: false,
            status: "idle",
            nodes: [
              { name: "alpha", status: "online", relay: true, nat: "full-cone" },
            ],
          });
        }
        if (url === "/v1/ping") return jsonResponse({ results: {} });
        return jsonResponse({}, 404);
      }),
    );

    const { container } = render(<App />);

    // TopologyView Local Proxy KPI plate shows STOPPED + inactive
    await waitFor(() =>
      expect(container.querySelector("#kpi-local-proxy")).toHaveTextContent(
        "STOPPED",
      ),
    );
    const localProxyPlate = container
      .querySelector("#kpi-local-proxy")!
      .closest(".kpi-plate") as HTMLElement;
    expect(within(localProxyPlate).getByText("inactive")).toBeInTheDocument();

    // Switch to Device tab to inspect ProxyCard
    fireEvent.click(screen.getByRole("tab", { name: "Device" }));
    const proxyCard = await screen.findByRole("region", { name: "Proxy" });

    const modePill = proxyCard.querySelector("#proxy-mode-pill") as HTMLElement;
    expect(modePill).toHaveTextContent("Stopped");
    expect(modePill).toHaveClass("pill-muted");
    expect(modePill).not.toHaveClass("pill-ok");
    expect(proxyCard.querySelector("#proxy-hint")).toHaveTextContent(
      /Device subsystem is stopped/i,
    );

    const webToggle = proxyCard.querySelector("#web-toggle") as HTMLButtonElement;
    const exitToggle = proxyCard.querySelector("#exit-toggle") as HTMLButtonElement;
    const exitSelect = proxyCard.querySelector("#exit-node-select") as HTMLSelectElement;
    const rewriteDefault = proxyCard.querySelector("#rewrite-default-toggle") as HTMLButtonElement;
    const rewriteAddInput = proxyCard.querySelector("#rewrite-add-input") as HTMLInputElement;
    const rewriteAddBtn = proxyCard.querySelector("#rewrite-add-btn") as HTMLButtonElement;
    const rewriteResetBtn = proxyCard.querySelector(".rewrite-reset-btn") as HTMLButtonElement;
    const rewriteSwitches = Array.from(
      proxyCard.querySelectorAll<HTMLButtonElement>(".rewrite-switch"),
    );

    expect(webToggle).toBeDisabled();
    expect(exitToggle).toBeDisabled();
    expect(exitSelect).toBeDisabled();
    expect(rewriteDefault).toBeDisabled();
    expect(rewriteAddInput).toBeDisabled();
    expect(rewriteAddBtn).toBeDisabled();
    expect(rewriteResetBtn).toBeDisabled();
    expect(rewriteSwitches.length).toBeGreaterThan(0);
    for (const sw of rewriteSwitches) {
      expect(sw).toBeDisabled();
    }

    // Attempting to submit the rewrite form must not fire a 409 POST
    fireEvent.submit(proxyCard.querySelector("#rewrite-add-form")!);
    expect(postCalls).toEqual([]);
  });

  it("validates nodePanelUrl for single-label names and rejects invalid inputs", () => {
    expect(nodePanelUrl("alpha")).toBe("http://alpha.tunn:22879/");
    expect(nodePanelUrl("Build-Box-1")).toBe("http://build-box-1.tunn:22879/");
    expect(nodePanelUrl("a")).toBe("http://a.tunn:22879/");
    expect(nodePanelUrl("")).toBeNull();
    expect(nodePanelUrl("-leading")).toBeNull();
    expect(nodePanelUrl("trailing-")).toBeNull();
    expect(nodePanelUrl("a.b")).toBeNull();
    expect(nodePanelUrl("alpha.tunn")).toBeNull();
    expect(nodePanelUrl("alpha/path")).toBeNull();
    expect(nodePanelUrl("alpha:123")).toBeNull();
    expect(nodePanelUrl("bad name")).toBeNull();
  });

  it("renders clickable :22879 panel links on remote non-device nodes in Inspector and SVG map without changing selection", () => {
    const status = makeStatus({
      exit: {
        enabled: true,
        selected_node: "alpha",
        nodes: [
          {
            name: "alpha",
            status: "online",
            platform: "linux/amd64",
            nat: "restricted-cone",
            relay: true,
          },
          {
            name: "beta",
            status: "online",
            platform: "linux/amd64",
            nat: "full-cone",
            relay: false,
          },
        ],
      },
      status: {
        node: "workstation-a",
        inbound_sessions: [
          {
            id: "exit-1",
            service: "exit",
            peer: "tablet-1",
            peer_kind: "device",
            route: "peer-relay",
            started_at: "2026-04-01T10:00:00Z",
            updated_at: "2026-04-01T10:00:00Z",
          },
        ],
      },
    });

    const { container } = render(
      <TopologyView
        status={status}
        exitData={status.device.exit ?? null}
        pingResults={{}}
        pingBusyTargets={{}}
        pingErrors={{}}
        onPingNode={() => {}}
      />,
    );

    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );

    // Inspector bar shows clickable panel link alongside Ping for remote non-device node
    const panelLink = inspector.querySelector(
      "#inspector-panel-link",
    ) as HTMLAnchorElement | null;
    expect(panelLink).toBeInTheDocument();
    expect(panelLink).toHaveAttribute("href", "http://alpha.tunn:22879/");
    expect(panelLink).toHaveAttribute("target", "_blank");
    expect(panelLink).toHaveAttribute("rel", "noopener noreferrer");
    expect(
      inspector.querySelector(".inspector-actions #inspector-ping-btn"),
    ).toBeInTheDocument();

    // SVG map renders .topo-node-link on remote non-device nodes (alpha, beta) only
    const svgLinks = Array.from(
      container.querySelectorAll<HTMLAnchorElement>(".topo-node-link"),
    );
    expect(svgLinks.map((a) => a.getAttribute("href")).sort()).toEqual([
      "http://alpha.tunn:22879/",
      "http://beta.tunn:22879/",
    ]);
    for (const a of svgLinks) {
      expect(a).toHaveAttribute("target", "_blank");
      expect(a).toHaveAttribute("rel", "noopener noreferrer");
    }

    // Local node and device-only peer do not have SVG panel links
    expect(
      container.querySelector(
        ".topo-node-link[href=\"http://workstation-a.tunn:22879/\"]",
      ),
    ).toBeNull();
    expect(
      container.querySelector(
        ".topo-node-link[href=\"http://tablet-1.tunn:22879/\"]",
      ),
    ).toBeNull();

    // Clicking beta SVG panel link stops propagation so selection stays on alpha
    const betaLink = container.querySelector(
      ".topo-node-link[href=\"http://beta.tunn:22879/\"]",
    )!;
    fireEvent.click(betaLink);
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );
    fireEvent.keyDown(betaLink, { key: "Enter" });
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "alpha",
    );

    // Clicking beta node plate itself still selects beta and updates Inspector link
    fireEvent.click(screen.getByLabelText("Inspect node beta"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "beta",
    );
    expect(inspector.querySelector("#inspector-panel-link")).toHaveAttribute(
      "href",
      "http://beta.tunn:22879/",
    );

    // Local node omits #inspector-panel-link
    fireEvent.click(screen.getByLabelText("Inspect local node workstation-a"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "workstation-a",
    );
    expect(inspector.querySelector("#inspector-panel-link")).toBeNull();

    // Device-only peer omits #inspector-panel-link
    fireEvent.click(screen.getByLabelText("Inspect node tablet-1"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent(
      "tablet-1",
    );
    expect(inspector.querySelector("#inspector-panel-link")).toBeNull();
  });
});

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
import type { PingResult, RewritePrompt, StatusReport } from "../api";
import { THEME_STORAGE_KEY } from "../theme";
import {
  MockEventSource,
  jsonResponse,
  makeDial,
  makeExit,
  makeInbound,
  makeStatus,
  stubPanelFetch,
} from "./testHelpers";

function renderTopology(status: StatusReport) {
  return render(
    <TopologyView
      status={status}
      exitData={status.device.exit ?? null}
      pingResults={{}}
      pingBusyTargets={{}}
      pingErrors={{}}
      onPingNode={() => {}}
    />,
  );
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
        { route: "direct-wan", status: "ok", avg_ms: 12.4, min_ms: 11.2, p95_ms: 14.1, count: 3 },
        { route: "peer-relay", status: "ok", amp: true, avg_ms: 21.8, count: 3 },
        { route: "relay", status: "ok", avg_ms: 41.0, count: 3 },
      ],
    };

    const status = makeStatus({
      exit: { enabled: true, selected_node: "alpha", status: "peer-relay" },
      device: {
        sessions: [makeDial({ pid: 9001, target: "client-only", route: "direct-wan", rtt_ms: 15 })],
      },
    });

    stubPanelFetch(status, {
      onRequest: (url, init) =>
        url === "/v1/ping" && init?.method === "POST"
          ? jsonResponse(pingResp)
          : undefined,
    });

    const { container } = render(<App />);

    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();
    expect(screen.getByRole("tab", { name: "Topology" })).toHaveAttribute("aria-selected", "true");

    // 4 KPI plates
    expect(container.querySelector("#kpi-local-proxy")).toHaveTextContent("127.0.0.1:22880");
    expect(container.querySelector("#kpi-exit-path")).toHaveTextContent("AMP · GENEVE");
    expect(container.querySelector("#kpi-exit-node")).toHaveTextContent("alpha");
    expect(container.querySelector("#kpi-daemon")).toHaveTextContent("PID 1234");

    // Isometric map shows relay tower, AMP exit link, and active dial session
    expect(screen.getByTestId("topo-relay-tower")).toBeInTheDocument();
    expect(screen.getByTestId("topo-exit-link")).toHaveAttribute("data-route", "amp");
    expect(screen.getByText("VIA AMP · UDP")).toBeInTheDocument();
    expect(screen.getByTestId("topo-dial-link-client-only")).toBeInTheDocument();
    expect(screen.getByText("SSH · DIRECT")).toBeInTheDocument();

    // Inspector shows selected exit node alpha + NOTES.md description
    expect(container.querySelector("#inspector-node-name")).toHaveTextContent("alpha");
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
    stubPanelFetch();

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
    stubPanelFetch(
      makeStatus({
        device: {
          web_enabled: true,
          pac_state: "active",
          applied: ["Wi-Fi", "Ethernet", "USB", "Thunderbolt", "VPN", "Extra"],
          rewrite: { "*": false, "vite.tunn:5173": true, "manual.tunn:3000": false },
          recent_origins: [
            { origin: "vite.tunn:5173", last_status: 403, rewrite_enabled: true },
            { origin: "app.tunn:8080", last_status: 200, rewrite_enabled: false },
          ],
        },
      }),
    );

    render(<App />);

    expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();

    const webToggle = screen.getByRole("switch", { name: "*.tunn Web" });
    expect(webToggle).toHaveAttribute("aria-checked", "true");
    expect(webToggle).toHaveTextContent("ON");

    // Unified Proxy card endpoints & mode pill
    const proxyCard = screen.getByRole("region", { name: "Proxy" });
    expect(proxyCard.querySelector("#proxy-mode-pill")).toHaveTextContent("*.tunn");
    const proxyKV = proxyCard.querySelector("#proxy-kv") as HTMLElement;
    const webKV = proxyCard.querySelector("#web-kv") as HTMLElement;
    expect(within(proxyKV).getByText("socks5h://127.0.0.1:22880")).toBeInTheDocument();
    expect(within(proxyKV).getByText("http://127.0.0.1:22880")).toBeInTheDocument();
    expect(within(proxyKV).queryByText("http://127.0.0.1:22879/proxy.pac")).not.toBeInTheDocument();
    expect(within(webKV).getByText("http://127.0.0.1:22879/proxy.pac")).toBeInTheDocument();

    // PAC state: Active, 6 interfaces, +1 more expand toggle
    expect(screen.getByText("Active")).toBeInTheDocument();
    expect(screen.getByText("6 interfaces")).toBeInTheDocument();
    expect(screen.queryByText("Extra")).not.toBeInTheDocument();
    fireEvent.click(screen.getByRole("button", { name: "+1 more" }));
    expect(screen.getByText("Extra")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Show less" })).toBeInTheDocument();

    // Device tab selected & status indicators
    expect(screen.getByRole("tab", { name: "Device" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute("aria-selected", "false");
    expect(document.getElementById("st-dev-badge")).toHaveTextContent("Running");
    expect(document.getElementById("tab-device-dot")).toHaveClass("ok");
    expect(screen.getByText("Enabled")).toBeInTheDocument();
    expect(screen.queryByRole("heading", { name: "Node" })).not.toBeInTheDocument();

    // Rewrite rows
    expect(within(proxyCard).getByText("vite.tunn:5173")).toBeInTheDocument();
    expect(within(proxyCard).getByText("app.tunn:8080")).toBeInTheDocument();
    expect(within(proxyCard).getByText("manual.tunn:3000")).toBeInTheDocument();
    expect(within(proxyCard).getByText("HTTP 403")).toBeInTheDocument();
    expect(within(proxyCard).getAllByText("override")).toHaveLength(2);
    expect(
      within(proxyCard).getByRole("switch", { name: "Rewrite Host for vite.tunn:5173" }),
    ).toHaveAttribute("aria-checked", "true");

    // Switch to Node tab
    fireEvent.click(screen.getByRole("tab", { name: "Node" }));
    expect(screen.getByRole("tab", { name: "Node" })).toHaveAttribute("aria-selected", "true");
    expect(screen.getByRole("heading", { name: "Node" })).toBeInTheDocument();
    expect(document.getElementById("st-node-badge")).toHaveTextContent("Connected");
    expect(screen.getByText("pid 1234")).toBeInTheDocument();
    expect(screen.getByText("workstation-a")).toBeInTheDocument();
    expect(screen.getByText("test-room")).toBeInTheDocument();
    expect(screen.getByText(":22")).toBeInTheDocument();
    expect(screen.getByText("~/.config/tunn.sh/NOTES.md")).toBeInTheDocument();
    expect(screen.queryByRole("region", { name: "Proxy" })).not.toBeInTheDocument();
  });

  it("toggles web proxy via POST /v1/web, refetches status, and displays errors on failure", async () => {
    window.history.replaceState({}, "", "/#device");
    let webEnabled = false;
    let failNextPost = false;

    const fetchMock = stubPanelFetch(
      () => makeStatus({ device: { web_enabled: webEnabled } }),
      {
        onRequest: (url, init) => {
          if (url !== "/v1/web" || init?.method !== "POST") return undefined;
          if (failNextPost) return jsonResponse({ error: "pac locked" }, 500);
          webEnabled = (JSON.parse(String(init.body)) as { enabled: boolean }).enabled;
          return jsonResponse({
            enabled: webEnabled,
            pac_url: "http://127.0.0.1:22879/proxy.pac",
            pac_state: webEnabled ? "active" : "off",
          });
        },
      },
    );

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
    expect(postCall?.[1]?.headers).toEqual({ "Content-Type": "application/json" });
    expect(JSON.parse(String(postCall?.[1]?.body))).toEqual({ enabled: true });

    // Turn OFF -> fails
    failNextPost = true;
    fireEvent.click(webToggle);
    expect(
      await screen.findByText("Failed to toggle proxy: pac locked"),
    ).toBeInTheDocument();
  });

  it("filters relay-capable exit nodes, posts selection, displays amp for peer-relay, and keeps exit error across 3s status polls", async () => {
    window.history.replaceState({}, "", "/#device");
    vi.useFakeTimers();

    let exitState = makeExit();
    let failNextExitPost = false;

    const fetchMock = stubPanelFetch(() => makeStatus({ exit: exitState }), {
      exit: () => exitState,
      onRequest: (url, init) => {
        if (url !== "/v1/exit" || init?.method !== "POST") return undefined;
        if (failNextExitPost) return jsonResponse({ error: "handshake refused" }, 502);
        const req = JSON.parse(String(init.body)) as { enabled?: boolean; node?: string };
        exitState = makeExit({
          enabled: Boolean(req.enabled),
          selected_node: req.enabled ? req.node : "",
          status: !req.enabled
            ? "idle"
            : req.node === "beta"
              ? "peer-relay"
              : "direct",
        });
        return jsonResponse(exitState);
      },
    });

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
    expect(options.some((o) => o.textContent?.includes("client-only"))).toBe(false);

    const exitToggle = screen.getByRole("switch", { name: "Exit Node" });
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(exitToggle).toHaveAttribute("aria-checked", "true");
    expect(screen.getByText("*.tunn + exit")).toBeInTheDocument();
    expect(document.getElementById("exit-status-pill")).toHaveTextContent("direct");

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
    expect(document.getElementById("exit-status-pill")).toHaveTextContent("amp");

    failNextExitPost = true;
    await act(async () => {
      fireEvent.click(exitToggle);
      await Promise.resolve();
      await Promise.resolve();
    });
    expect(
      screen.getByText("Failed to update exit proxy: handshake refused"),
    ).toBeVisible();

    const statusCountBefore = fetchMock.mock.calls.filter(([u]) => u === "/v1/status").length;
    await act(async () => {
      await vi.advanceTimersByTimeAsync(6000);
    });
    const statusCountAfter = fetchMock.mock.calls.filter(([u]) => u === "/v1/status").length;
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
    const rewriteRules: Record<string, boolean> = {};
    const rewritePosts: unknown[] = [];

    stubPanelFetch(
      () => makeStatus({ device: { rewrite: { ...rewriteRules }, recent_origins: [] } }),
      {
        onRequest: (url, init) => {
          if (url !== "/v1/web/rewrite" || init?.method !== "POST") return undefined;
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
        },
      },
    );

    render(<App />);

    const defaultToggle = screen.getByRole("switch", { name: "Rewrite Host to localhost" });
    await waitFor(() => expect(defaultToggle).not.toBeDisabled());

    fireEvent.click(defaultToggle);
    await waitFor(() => expect(defaultToggle).toHaveAttribute("aria-checked", "true"));
    expect(rewritePosts[0]).toEqual({ default: true });

    const input = screen.getByLabelText("Add origin override (node.tunn:port)") as HTMLInputElement;
    fireEvent.change(input, { target: { value: "  host.tunn:5173  " } });
    fireEvent.click(screen.getByRole("button", { name: "Add" }));

    await waitFor(() => expect(screen.getByText("host.tunn:5173")).toBeInTheDocument());
    expect(input.value).toBe("");
    expect(rewritePosts[1]).toEqual({ origin: "host.tunn:5173", enabled: true });

    const originToggle = screen.getByRole("switch", { name: "Rewrite Host for host.tunn:5173" });
    fireEvent.click(originToggle);
    await waitFor(() => expect(originToggle).toHaveAttribute("aria-checked", "false"));
    expect(rewritePosts[2]).toEqual({ origin: "host.tunn:5173", enabled: false });

    fireEvent.click(screen.getByRole("button", { name: "Reset" }));
    await waitFor(() => expect(screen.queryByText("host.tunn:5173")).not.toBeInTheDocument());
    expect(rewritePosts[3]).toEqual({ origin: "host.tunn:5173", remove: true });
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
    stubPanelFetch(makeStatus(), {
      onRequest: (url, init) => {
        if (url === "/v1/web/rewrite-prompt?id=abc123") return jsonResponse(promptPayload);
        if (url === "/v1/web/rewrite-prompt?id=evil") {
          return jsonResponse({ ...promptPayload, id: "evil", url: "https://evil.example.com/phish" });
        }
        if (url === "/v1/web/rewrite" && init?.method === "POST") {
          rewritePosts.push(JSON.parse(String(init.body)));
          return jsonResponse({ rewrite: { "vite.tunn:5173": true } });
        }
        return undefined;
      },
    });

    window.history.replaceState({}, "", "/?rewrite_prompt=abc123");
    const { unmount } = render(<App />);

    expect(await screen.findByText("Blocked request. This host is not allowed.")).toBeVisible();
    expect(screen.getByText("vite.tunn:5173")).toBeVisible();
    expect(screen.getByText("HTTP 403")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Dismiss" }));
    expect(window.location.search).toBe("");
    unmount();

    window.history.replaceState({}, "", "/?rewrite_prompt=abc123");
    const { unmount: unmount2 } = render(<App />);
    expect(await screen.findByText("vite.tunn:5173")).toBeVisible();

    fireEvent.click(screen.getByRole("button", { name: "Enable Rewrite Host & Return" }));
    await waitFor(() => expect(rewritePosts).toHaveLength(1));
    expect(rewritePosts[0]).toEqual({ origin: "vite.tunn:5173", enabled: true });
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
    stubPanelFetch();

    render(<App />);
    await screen.findByText("127.0.0.1:22879");

    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0];
    expect(es.url).toBe("/v1/logs?n=200&follow=1&source=device");
    expect(screen.getByText("connecting…")).toBeInTheDocument();

    act(() => es.emitOpen());
    expect(screen.getByText("live")).toBeInTheDocument();

    act(() => {
      es.emitMessage("line one");
      es.emitMessage("line two");
    });
    expect(screen.getByText(/line one/).textContent).toBe("line one\nline two\n");

    const autoBtn = screen.getByRole("button", { name: "Auto-scroll" });
    expect(autoBtn).toHaveAttribute("aria-pressed", "true");
    fireEvent.click(autoBtn);
    expect(autoBtn).toHaveAttribute("aria-pressed", "false");

    fireEvent.click(screen.getByRole("button", { name: "Clear" }));
    expect(screen.queryByText(/line one/)).not.toBeInTheDocument();

    act(() => es.emitError());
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

    stubPanelFetch();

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

  it("syncs active tab with URL hash via replaceState on tab clicks, handles hashchange, and defaults unknown hash to Topology", async () => {
    stubPanelFetch();

    window.history.replaceState({}, "", "/#node");
    const replaceStateSpy = vi.spyOn(window.history, "replaceState");
    const onHashChange = vi.fn();
    window.addEventListener("hashchange", onHashChange);

    try {
      const { container, unmount } = render(<App />);

      expect(await screen.findByText("workstation-a")).toBeInTheDocument();
      const tablist = screen.getByRole("tablist", { name: "Panel sections" });
      const topoTab = within(tablist).getByRole("tab", { name: "Topology" });
      const deviceTab = within(tablist).getByRole("tab", { name: "Device" });
      const nodeTab = within(tablist).getByRole("tab", { name: "Node" });

      expect(nodeTab).toHaveAttribute("aria-selected", "true");
      expect(nodeTab).toHaveAttribute("aria-controls", "panel-node");
      expect(deviceTab).toHaveAttribute("aria-selected", "false");
      expect(topoTab).toHaveAttribute("aria-selected", "false");

      replaceStateSpy.mockClear();
      fireEvent.click(deviceTab);
      expect(replaceStateSpy).toHaveBeenCalledWith(null, "", "#device");
      expect(window.location.hash).toBe("#device");
      expect(onHashChange).not.toHaveBeenCalled();
      expect(deviceTab).toHaveAttribute("aria-selected", "true");
      expect(screen.getByRole("region", { name: "Proxy" })).toBeInTheDocument();

      replaceStateSpy.mockClear();
      fireEvent.click(topoTab);
      expect(replaceStateSpy).toHaveBeenCalledWith(null, "", "#topology");
      expect(window.location.hash).toBe("#topology");
      expect(onHashChange).not.toHaveBeenCalled();
      expect(container.querySelector("#inspector-node-name")).toHaveTextContent("alpha");

      act(() => {
        window.location.hash = "#node";
        window.dispatchEvent(new HashChangeEvent("hashchange"));
      });
      expect(onHashChange).toHaveBeenCalledTimes(1);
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
    } finally {
      window.removeEventListener("hashchange", onHashChange);
      replaceStateSpy.mockRestore();
    }
  });

  it("renders all Node tab fields for connected, reconnecting, and stopped states", async () => {
    const sinceISO = "2026-04-01T10:30:00Z";
    stubPanelFetch(
      makeStatus({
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
      }),
    );

    window.history.replaceState({}, "", "/#node");
    const { unmount } = render(<App />);

    expect(await screen.findByText("workstation-a")).toBeInTheDocument();
    expect(document.getElementById("st-node-badge")).toHaveTextContent("Connected");
    expect(document.getElementById("st-node-badge")).toHaveClass("pill-ok");
    expect(screen.getByText("pid 4242")).toBeInTheDocument();
    expect(screen.getByText("test-room")).toBeInTheDocument();
    expect(screen.getByText(":443 fallback")).toBeInTheDocument();
    expect(screen.getByText("cone · udp :54321 (3 candidates)")).toBeInTheDocument();
    expect(screen.getByText("/bin/zsh")).toBeInTheDocument();
    expect(screen.getByTitle(sinceISO)).toBeInTheDocument();
    expect(screen.getByText("~/.local/bin/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn")).toBeInTheDocument();
    expect(screen.getByText("~/.local/state/tunn/daemon.log")).toBeInTheDocument();
    expect(screen.getByText("~/.config/tunn.sh/NOTES.md")).toBeInTheDocument();
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
    unmount();

    stubPanelFetch(
      makeStatus({
        status: {
          running: true,
          pid: 4242,
          state: "reconnecting",
          last_error: "dial tcp: connection refused",
          retry_in: "8s",
        },
      }),
    );

    const { unmount: unmount2 } = render(<App />);
    expect(await screen.findByText("Reconnecting")).toHaveClass("pill-warn");
    expect(screen.getByText("retry in 8s")).toBeInTheDocument();
    expect(screen.getByRole("alert")).toHaveTextContent("dial tcp: connection refused");
    expect(document.getElementById("tab-node-dot")).toHaveClass("warn");
    unmount2();

    stubPanelFetch(
      makeStatus({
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

  it.each([
    [
      "full 3-tab mode",
      "/",
      makeStatus(),
      undefined,
      [
        ["ArrowRight", "tab-device"],
        ["ArrowRight", "tab-node"],
        ["Home", "tab-topology"],
        ["End", "tab-node"],
        ["ArrowLeft", "tab-device"],
      ],
    ],
    [
      "role-filtered 2-tab mode (skips hidden Device tab and wraps)",
      "/#topology",
      makeStatus({
        status: { running: true, node_enabled: true, device_enabled: false, room_roles: { device: false, node: true } },
        device: { running: false },
      }),
      "tab-device",
      [
        ["ArrowRight", "tab-node"],
        ["ArrowRight", "tab-topology"],
        ["ArrowLeft", "tab-node"],
        ["Home", "tab-topology"],
        ["End", "tab-node"],
      ],
    ],
  ] as const)(
    "supports keyboard navigation (Arrow/Home/End) in %s",
    async (_label, hash, status, hiddenTabId, steps) => {
      window.history.replaceState({}, "", hash);
      stubPanelFetch(status, hiddenTabId ? { exit: { enabled: false, status: "idle" } } : undefined);

      render(<App />);
      if (hiddenTabId) {
        await waitFor(() => expect(document.getElementById(hiddenTabId)).not.toBeInTheDocument());
      } else {
        expect(await screen.findByText("127.0.0.1:22879")).toBeInTheDocument();
      }

      let current = document.getElementById("tab-topology")!;
      expect(current).toHaveAttribute("aria-selected", "true");
      current.focus();

      for (const [key, expectedTabId] of steps) {
        fireEvent.keyDown(current, { key });
        const next = document.getElementById(expectedTabId)!;
        expect(next).toHaveAttribute("aria-selected", "true");
        expect(document.activeElement).toBe(next);
        current = next;
      }
    },
  );

  it("selects the default topology node on initial render without a null-selection frame", () => {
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
  });

  it("renders accessible AMP route attributes and titles for exit and peer-relay dial links without floating badges", () => {
    renderTopology(
      makeStatus({
        exit: { enabled: true, selected_node: "alpha", status: "peer-relay" },
        device: {
          sessions: [
            makeDial({ pid: 9002, target: "client-only", route: "peer-relay", amp: true, rtt_ms: 19 }),
          ],
        },
      }),
    );

    expect(screen.getByRole("img", { name: "Isometric room topology map" })).toBeInTheDocument();
    expect(screen.queryByTestId("topo-link-badges")).not.toBeInTheDocument();

    const exitLink = screen.getByTestId("topo-exit-link");
    expect(exitLink).toHaveAttribute("data-route", "amp");
    expect(exitLink).toHaveAttribute("aria-label", "VIA AMP · UDP");
    expect(exitLink.querySelector("title")?.textContent).toBe("VIA AMP · UDP");

    const dialLink = screen.getByTestId("topo-dial-link-client-only");
    expect(dialLink).toHaveAttribute("data-route", "amp");
    expect(dialLink).toHaveAttribute("aria-label", "SSH · AMP");
    expect(dialLink.querySelector("title")?.textContent).toBe("SSH · AMP");
  });

  it("renders inbound SSH/Exit sessions, device peers without Ping, and non-overlapping dual links", () => {
    const { container } = renderTopology(
      makeStatus({
        exit: { enabled: true, selected_node: "alpha", status: "direct-wan" },
        status: {
          inbound_sessions: [
            makeInbound({ id: "ssh-1", service: "ssh", peer: "alpha", peer_kind: "node", route: "direct-lan" }),
            makeInbound({ id: "exit-2", service: "exit", peer: "tablet-1", peer_kind: "device", route: "peer-relay" }),
            makeInbound({ id: "ssh-3", service: "ssh", peer: "mobile-2", peer_kind: "device", route: "relay" }),
          ],
        },
      }),
    );

    // Header pill reflects inbound count and legend includes Inbound swatch
    expect(screen.getByText("3 inbound sessions")).toBeInTheDocument();
    expect(screen.getByText("Inbound")).toBeInTheDocument();

    // Relay tower shows active when an inbound session uses relay
    expect(screen.getByTestId("topo-relay-tower").textContent).toContain("ssh relay active");

    // Dual outbound (exit) + inbound (ssh) to alpha use distinct bends so paths don't overlap
    const exitLink = screen.getByTestId("topo-exit-link");
    const inboundAlpha = screen.getByTestId("topo-inbound-link-alpha");
    expect(inboundAlpha).toHaveAttribute("data-route", "direct");
    expect(inboundAlpha).toHaveAttribute("data-service", "ssh");
    expect(inboundAlpha).toHaveAttribute("data-bend", "alt");
    const exitD = exitLink.querySelector("path")?.getAttribute("d");
    const inboundD = inboundAlpha.querySelector("path")?.getAttribute("d");
    expect(exitD).toBeTruthy();
    expect(inboundD).toBeTruthy();
    expect(inboundD).not.toBe(exitD);

    // Inbound exit via peer-relay renders AMP link semantics; relay routes through relay
    const inboundTablet = screen.getByTestId("topo-inbound-link-tablet-1");
    expect(inboundTablet).toHaveAttribute("data-route", "amp");
    expect(inboundTablet).toHaveAttribute("data-service", "exit");
    expect(inboundTablet).toHaveAttribute("aria-label", "IN · EXIT · PEER RELAY");
    expect(screen.getByTestId("topo-inbound-link-mobile-2")).toHaveAttribute("data-route", "relay");

    // Default selected node (alpha) shows inbound SSH pill and Ping button
    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("alpha");
    expect(inspector.querySelector(".pill.pill-ok")).toHaveTextContent("IN · SSH · DIRECT LAN");
    expect(inspector.querySelector("#inspector-ping-btn")).toBeInTheDocument();

    // Selecting pure client device (tablet-1) shows inbound Exit pill and hides Ping button
    fireEvent.click(screen.getByLabelText("Inspect node tablet-1"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("tablet-1");
    expect(inspector.querySelector(".pill.pill-ok")).toHaveTextContent("IN · EXIT · PEER RELAY");
    expect(inspector.querySelector("#inspector-ping-btn")).not.toBeInTheDocument();
  });

  it("renders simultaneous out/in header pill, multiple inbound pills for one peer, and hides Ping for unknown peers", () => {
    const { container } = renderTopology(
      makeStatus({
        exit: { enabled: false },
        device: { sessions: [makeDial({ pid: 4242, target: "alpha", route: "direct-lan" })] },
        status: {
          inbound_sessions: [
            makeInbound({ id: "ssh-10", service: "ssh", peer: "alpha", peer_kind: "node", route: "direct-wan" }),
            makeInbound({ id: "exit-11", service: "exit", peer: "alpha", peer_kind: "node", route: "peer-relay" }),
            makeInbound({ id: "ssh-12", service: "ssh", peer: "abcdef123456", peer_kind: "unknown", route: "relay" }),
          ],
        },
      }),
    );

    expect(screen.getByText("1 out · 3 in")).toBeInTheDocument();

    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("alpha");
    expect(
      Array.from(inspector.querySelectorAll(".pill.pill-ok")).map((el) => el.textContent),
    ).toEqual(["IN · SSH · DIRECT WAN", "IN · EXIT · PEER RELAY"]);

    fireEvent.click(screen.getByLabelText("Inspect node abcdef123456"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("abcdef123456");
    expect(inspector.querySelector("#inspector-ping-btn")).not.toBeInTheDocument();
  });

  it("wires aggregated outbound and inbound session badges and tooltips into Inspector", () => {
    const { container } = renderTopology(
      makeStatus({
        exit: { enabled: false },
        device: {
          sessions: [
            makeDial({ pid: 1001, target: "alpha", route: "direct-wan", rtt_ms: 284 }),
            makeDial({ pid: 1002, target: "alpha", route: "direct-wan", rtt_ms: 283 }),
          ],
        },
        status: {
          inbound_sessions: [
            makeInbound({ id: "ssh-1", route: "direct-wan" }),
            makeInbound({ id: "ssh-2", route: "direct-wan" }),
          ],
        },
      }),
    );

    expect(screen.getByText("2 out · 2 in")).toBeInTheDocument();
    const inspector = container.querySelector("#topo-inspector")!;
    const outPill = inspector.querySelector(".pill.pill-info");
    expect(outPill).toHaveTextContent("SSH · DIRECT ×2 · 283ms");
    expect(outPill).toHaveAttribute(
      "title",
      "2 outbound sessions (SSH · DIRECT) · RTT 283–284ms · PID 1001 (284ms), PID 1002 (283ms)",
    );
    const inPill = inspector.querySelector(".pill.pill-ok");
    expect(inPill).toHaveTextContent("IN · SSH · DIRECT WAN ×2");
    expect(inPill).toHaveAttribute("title", "2 inbound SSH sessions (direct-wan)");
  });

  it("renders Node tab live logs (source=node) and topbar status dots", async () => {
    window.history.replaceState({}, "", "/#node");
    stubPanelFetch(
      makeStatus({
        status: { running: true, node_enabled: true, device_enabled: true, state: "connected" },
      }),
    );

    render(<App />);

    expect(await screen.findByText("Node Logs")).toBeInTheDocument();
    expect(MockEventSource.instances).toHaveLength(1);
    const es = MockEventSource.instances[0];
    expect(es.url).toBe("/v1/logs?n=200&follow=1&source=node");
    act(() => {
      es.emitOpen();
      es.emitMessage("[node] connected to tunn.sh");
    });
    expect(screen.getByText(/\[node\] connected to tunn\.sh/)).toBeInTheDocument();
    expect(document.getElementById("tab-device-dot")).toHaveClass("ok");
    expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
  });

  it.each<
    [
      string,
      Partial<StatusReport>,
      boolean,
      Array<"topology" | "device" | "node">,
      Array<"device" | "node">,
      "topology" | "device" | "node",
      { nodeOk: boolean; deviceOk: boolean }?,
    ]
  >([
    [
      "pure-Node machine (no room_roles) auto-selects Node tab",
      { running: true, node_enabled: true, device_enabled: false },
      false,
      ["topology", "device", "node"],
      [],
      "node",
      { nodeOk: true, deviceOk: false },
    ],
    [
      "device-only room role hides Node tab",
      { running: false, node_enabled: false, device_enabled: true, room_roles: { device: true, node: false } },
      true,
      ["topology", "device"],
      ["node"],
      "topology",
    ],
    [
      "node-only room role hides Device tab and auto-selects Node tab",
      { running: true, node_enabled: true, device_enabled: false, room_roles: { device: false, node: true } },
      false,
      ["topology", "node"],
      ["device"],
      "node",
    ],
    [
      "dual-role shows all three tabs",
      { running: false, node_enabled: false, device_enabled: false, room_roles: { device: true, node: true } },
      false,
      ["topology", "device", "node"],
      [],
      "topology",
    ],
    [
      "omitted room_roles fails open with all three tabs",
      { running: false, node_enabled: false, device_enabled: false, room_roles: undefined },
      false,
      ["topology", "device", "node"],
      [],
      "topology",
    ],
    [
      "local running Device keeps Device tab visible despite room_roles.device=false",
      { running: false, room_roles: { device: false, node: true } },
      true,
      ["topology", "device", "node"],
      [],
      "topology",
    ],
    [
      "local running Node keeps Node tab visible despite room_roles.node=false",
      { running: true, room_roles: { device: true, node: false } },
      false,
      ["topology", "device", "node"],
      [],
      "node",
    ],
  ])(
    "applies room_roles tab visibility and auto-select: %s",
    async (_label, statusOverrides, deviceRunning, visibleTabs, hiddenTabs, selectedTab, checkDots) => {
      window.history.replaceState({}, "", "/");
      stubPanelFetch(
        makeStatus({ status: statusOverrides, device: { running: deviceRunning } }),
        deviceRunning ? undefined : { exit: { enabled: false, status: "idle" } },
      );

      render(<App />);
      await waitFor(() =>
        expect(document.getElementById("conn-status")).toHaveTextContent("Connected"),
      );
      for (const tab of hiddenTabs) {
        await waitFor(() => expect(document.getElementById(`tab-${tab}`)).not.toBeInTheDocument());
      }
      for (const tab of visibleTabs) {
        expect(document.getElementById(`tab-${tab}`)).toBeInTheDocument();
      }
      await waitFor(() =>
        expect(document.getElementById(`tab-${selectedTab}`)).toHaveAttribute("aria-selected", "true"),
      );
      if (checkDots) {
        if (checkDots.nodeOk) expect(document.getElementById("tab-node-dot")).toHaveClass("ok");
        else expect(document.getElementById("tab-node-dot")).not.toHaveClass("ok");
        if (checkDots.deviceOk) expect(document.getElementById("tab-device-dot")).toHaveClass("ok");
        else expect(document.getElementById("tab-device-dot")).not.toHaveClass("ok");
      }
    },
  );

  it.each<[string, "node" | "device", Partial<StatusReport>, boolean]>([
    [
      "/#node",
      "node",
      { running: false, node_enabled: false, device_enabled: true, room_roles: { device: true, node: false } },
      true,
    ],
    [
      "/#device",
      "device",
      { running: true, node_enabled: true, device_enabled: false, room_roles: { device: false, node: true } },
      false,
    ],
  ])(
    "falls back to Topology and rewrites hash when %s targets hidden %s tab",
    async (hash, hiddenTab, statusOverrides, deviceRunning) => {
      window.history.replaceState({}, "", hash);
      stubPanelFetch(
        makeStatus({ status: statusOverrides, device: { running: deviceRunning } }),
        deviceRunning ? undefined : { exit: { enabled: false, status: "idle" } },
      );

      render(<App />);
      await waitFor(() =>
        expect(document.getElementById("tab-topology")).toHaveAttribute("aria-selected", "true"),
      );
      expect(document.getElementById(`tab-${hiddenTab}`)).not.toBeInTheDocument();
      await waitFor(() => expect(window.location.hash).toBe("#topology"));
    },
  );

  it("shows stopped state and disables ProxyCard mutation controls when device is stopped", async () => {
    window.history.replaceState({}, "", "/#topology");
    const status = makeStatus({
      status: { running: true, node_enabled: true, device_enabled: false, room_roles: { device: true, node: true } },
      device: {
        running: false,
        web_enabled: false,
        pac_state: "off",
        rewrite: { "manual.tunn:3000": true },
        recent_origins: [{ origin: "vite.tunn:5173", last_status: 403, rewrite_enabled: false }],
      },
    });
    const postCalls: string[] = [];
    stubPanelFetch(status, {
      exit: {
        enabled: false,
        status: "idle",
        nodes: [{ name: "alpha", status: "online", relay: true, nat: "full-cone" }],
      },
      onRequest: (url, init) => {
        if (init?.method !== "POST") return undefined;
        postCalls.push(url);
        return jsonResponse({ error: "device subsystem is stopped" }, 409);
      },
    });

    const { container } = render(<App />);

    // TopologyView Local Proxy KPI plate shows STOPPED + inactive
    await waitFor(() => expect(container.querySelector("#kpi-local-proxy")).toHaveTextContent("STOPPED"));
    const localProxyPlate = container.querySelector("#kpi-local-proxy")!.closest(".kpi-plate") as HTMLElement;
    expect(within(localProxyPlate).getByText("inactive")).toBeInTheDocument();

    // Switch to Device tab to inspect ProxyCard
    fireEvent.click(screen.getByRole("tab", { name: "Device" }));
    const proxyCard = await screen.findByRole("region", { name: "Proxy" });

    const modePill = proxyCard.querySelector("#proxy-mode-pill") as HTMLElement;
    expect(modePill).toHaveTextContent("Stopped");
    expect(modePill).toHaveClass("pill-muted");
    expect(modePill).not.toHaveClass("pill-ok");
    expect(proxyCard.querySelector("#proxy-hint")).toHaveTextContent(/Device subsystem is stopped/i);

    for (const sel of [
      "#web-toggle",
      "#exit-toggle",
      "#exit-node-select",
      "#rewrite-default-toggle",
      "#rewrite-add-input",
      "#rewrite-add-btn",
      ".rewrite-reset-btn",
    ]) {
      expect(proxyCard.querySelector(sel)).toBeDisabled();
    }
    const rewriteSwitches = Array.from(proxyCard.querySelectorAll<HTMLButtonElement>(".rewrite-switch"));
    expect(rewriteSwitches.length).toBeGreaterThan(0);
    for (const sw of rewriteSwitches) {
      expect(sw).toBeDisabled();
    }

    // Attempting to submit the rewrite form must not fire a 409 POST
    fireEvent.submit(proxyCard.querySelector("#rewrite-add-form")!);
    expect(postCalls).toEqual([]);
  });

  it("renders clickable :22879 panel links on remote non-device nodes in Inspector and SVG map without changing selection", () => {
    const { container } = renderTopology(
      makeStatus({
        exit: {
          enabled: true,
          selected_node: "alpha",
          nodes: [
            { name: "alpha", status: "online", platform: "linux/amd64", nat: "restricted-cone", relay: true },
            { name: "beta", status: "online", platform: "linux/amd64", nat: "full-cone", relay: false },
          ],
        },
        status: {
          node: "workstation-a",
          inbound_sessions: [
            makeInbound({ id: "exit-1", service: "exit", peer: "tablet-1", peer_kind: "device", route: "peer-relay" }),
          ],
        },
      }),
    );

    const inspector = container.querySelector("#topo-inspector")!;
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("alpha");

    // Inspector bar shows clickable panel link alongside Ping for remote non-device node
    const panelLink = inspector.querySelector("#inspector-panel-link") as HTMLAnchorElement | null;
    expect(panelLink).toBeInTheDocument();
    expect(panelLink).toHaveAttribute("href", "http://alpha.tunn:22879/");
    expect(panelLink).toHaveAttribute("target", "_blank");
    expect(panelLink).toHaveAttribute("rel", "noopener noreferrer");
    expect(inspector.querySelector(".inspector-actions #inspector-ping-btn")).toBeInTheDocument();

    // SVG map renders .topo-node-link on remote non-device nodes (alpha, beta) only
    const svgLinks = Array.from(container.querySelectorAll<HTMLAnchorElement>(".topo-node-link"));
    expect(svgLinks.map((a) => a.getAttribute("href")).sort()).toEqual([
      "http://alpha.tunn:22879/",
      "http://beta.tunn:22879/",
    ]);
    for (const a of svgLinks) {
      expect(a).toHaveAttribute("target", "_blank");
      expect(a).toHaveAttribute("rel", "noopener noreferrer");
    }

    // Local node and device-only peer do not have SVG panel links
    expect(container.querySelector('.topo-node-link[href="http://workstation-a.tunn:22879/"]')).toBeNull();
    expect(container.querySelector('.topo-node-link[href="http://tablet-1.tunn:22879/"]')).toBeNull();

    // Clicking beta SVG panel link stops propagation so selection stays on alpha
    const betaLink = container.querySelector('.topo-node-link[href="http://beta.tunn:22879/"]')!;
    fireEvent.click(betaLink);
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("alpha");
    fireEvent.keyDown(betaLink, { key: "Enter" });
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("alpha");

    // Clicking beta node plate itself still selects beta and updates Inspector link
    fireEvent.click(screen.getByLabelText("Inspect node beta"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("beta");
    expect(inspector.querySelector("#inspector-panel-link")).toHaveAttribute(
      "href",
      "http://beta.tunn:22879/",
    );

    // Local node omits #inspector-panel-link
    fireEvent.click(screen.getByLabelText("Inspect local node workstation-a"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("workstation-a");
    expect(inspector.querySelector("#inspector-panel-link")).toBeNull();

    // Device-only peer omits #inspector-panel-link
    fireEvent.click(screen.getByLabelText("Inspect node tablet-1"));
    expect(inspector.querySelector("#inspector-node-name")).toHaveTextContent("tablet-1");
    expect(inspector.querySelector("#inspector-panel-link")).toBeNull();
  });

  it("renders read-only Node extensions with safe Open links and rejects unsafe meta URLs", async () => {
    window.history.replaceState({}, "", "/#node");
    const status = makeStatus({
      status: {
        extensions: {
          zeta: { transport: "http", meta: { url: "javascript:alert(1)" } },
          chat: { transport: "http", meta: { port: 7318 } },
          app: { transport: "yamux", meta: { mux: "hc" } },
          docs: { transport: "http", meta: { url: "http://localhost:8090/ui" } },
          evil: { meta: { url: "https://evil.com/steal" } },
        },
      },
    });
    stubPanelFetch(status);

    const { container } = render(<App />);

    const extCard = await screen.findByRole("region", { name: "Extensions" });
    expect(extCard.querySelector("#st-node-ext-count")).toHaveTextContent("5 online");

    // Sorted alphabetically by extension name
    const rows = Array.from(extCard.querySelectorAll<HTMLElement>(".ext-row"));
    expect(rows.map((r) => r.dataset.extName)).toEqual([
      "app",
      "chat",
      "docs",
      "evil",
      "zeta",
    ]);

    // app: yamux badge, Online pill, no Open link
    const appRow = rows[0];
    expect(within(appRow).getByText("Online")).toBeInTheDocument();
    expect(within(appRow).getByText("yamux")).toBeInTheDocument();
    expect(within(appRow).queryByRole("link")).toBeNull();

    // chat: http badge + safe meta.port Open link
    const chatRow = rows[1];
    expect(within(chatRow).getByText("http")).toBeInTheDocument();
    const chatLink = within(chatRow).getByRole("link", { name: "Open chat" });
    expect(chatLink).toHaveAttribute("href", "http://127.0.0.1:7318/");
    expect(chatLink).toHaveAttribute("target", "_blank");
    expect(chatLink).toHaveAttribute("rel", "noopener noreferrer");

    // docs: safe meta.url Open link
    const docsLink = within(rows[2]).getByRole("link", { name: "Open docs" });
    expect(docsLink).toHaveAttribute("href", "http://localhost:8090/ui");
    expect(docsLink).toHaveAttribute("target", "_blank");
    expect(docsLink).toHaveAttribute("rel", "noopener noreferrer");

    // evil (https://evil.com) & zeta (javascript:alert(1)): no Open link rendered
    expect(within(rows[3]).queryByRole("link")).toBeNull();
    expect(within(rows[4]).queryByRole("link")).toBeNull();

    // No extension mutation controls rendered anywhere in the card
    expect(within(extCard).queryAllByRole("button")).toHaveLength(0);
    expect(container.querySelector("#log-source-bar")).toBeInTheDocument();
  });

  it("shows empty extensions state and hides log source bar when no extensions are connected", async () => {
    window.history.replaceState({}, "", "/#node");
    stubPanelFetch(makeStatus());

    const { container } = render(<App />);

    const extCard = await screen.findByRole("region", { name: "Extensions" });
    expect(extCard.querySelector("#st-node-ext-count")).toHaveTextContent("None");
    expect(extCard.querySelector("#st-node-ext-empty")).toHaveTextContent(
      "No extensions connected",
    );
    expect(container.querySelector("#log-source-bar")).toBeNull();
  });

  it("switches Node Logs source to ext:app, re-subscribes SSE, and handles disappearing extension gracefully", async () => {
    window.history.replaceState({}, "", "/#node");
    let currentStatus = makeStatus({
      status: {
        extensions: {
          app: { transport: "yamux" },
          chat: { transport: "http", meta: { port: 7318 } },
        },
      },
    });
    stubPanelFetch(() => currentStatus);

    const { container } = render(<App />);

    await waitFor(() =>
      expect(container.querySelector("#log-source-bar")).toBeInTheDocument(),
    );
    expect(MockEventSource.instances).toHaveLength(1);
    const nodeES = MockEventSource.instances[0];
    expect(nodeES.url).toBe("/v1/logs?n=200&follow=1&source=node");

    act(() => {
      nodeES.emitOpen();
      nodeES.emitMessage("[node] initial line");
    });
    expect(container.querySelector("#log-output")).toHaveTextContent(
      "[node] initial line",
    );

    // Switch to ext:app
    const appSourceBtn = screen.getByRole("button", { name: "ext:app" });
    fireEvent.click(appSourceBtn);

    expect(nodeES.closed).toBe(true);
    expect(container.querySelector("#log-output")).toHaveTextContent("");
    expect(MockEventSource.instances).toHaveLength(2);
    const appES = MockEventSource.instances[1];
    expect(appES.url).toBe("/v1/logs?n=200&follow=1&source=ext%3Aapp");

    // Stale message on closed previous EventSource must be ignored
    act(() => {
      nodeES.emitMessage("[node] stale line");
      appES.emitOpen();
      appES.emitMessage("[ext:app] muxer ready");
    });
    expect(container.querySelector("#log-output")).toHaveTextContent(
      "[ext:app] muxer ready",
    );
    expect(container.querySelector("#log-output")).not.toHaveTextContent(
      "stale line",
    );

    // Simulate ext:app disconnecting on refresh: buffer stays readable & offline pill appears
    currentStatus = makeStatus({ status: { extensions: {} } });
    fireEvent.click(screen.getByRole("button", { name: "Refresh" }));

    expect(
      await screen.findByRole("button", { name: "ext:app (offline)" }),
    ).toBeInTheDocument();
    expect(container.querySelector("#log-output")).toHaveTextContent(
      "[ext:app] muxer ready",
    );

    // Switch back to Node cleanly
    fireEvent.click(screen.getByRole("button", { name: "Node" }));
    expect(appES.closed).toBe(true);
    expect(MockEventSource.instances).toHaveLength(3);
    expect(MockEventSource.instances[2].url).toBe(
      "/v1/logs?n=200&follow=1&source=node",
    );
    expect(container.querySelector("#log-source-bar")).toBeNull();
  });
});

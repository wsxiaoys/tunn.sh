import { describe, expect, it } from "vitest";
import type { ExitStatus, NodeConfig, PingResult, StatusReport } from "../api";
import { initialState, reducer } from "../store";

function makeExit(overrides: Partial<ExitStatus> = {}): ExitStatus {
  return {
    enabled: false,
    status: "idle",
    socks5_url: "socks5h://127.0.0.1:22880",
    http_url: "http://127.0.0.1:22880",
    nodes: [
      { name: "alpha", status: "online", relay: true },
      { name: "beta", status: "online", relay: true, nat: "symmetric" },
      { name: "norelay", status: "online", relay: false },
    ],
    ...overrides,
  };
}

function makeStatus(exit?: ExitStatus): StatusReport {
  return {
    running: true,
    pid: 4242,
    mode: "systemd",
    state_dir: "/home/alice/.local/state/tunn",
    log_path: "/home/alice/.local/state/tunn/node.log",
    notes_path: "/home/alice/.config/tunn.sh/NOTES.md",
    binary: "/usr/local/bin/tunn",
    state: "online",
    node: "workstation-a",
    room: "test-room",
    relay: "tunn.sh",
    transport: "quic",
    device: {
      installed: true,
      running: true,
      mode: "systemd",
      listen: "127.0.0.1:22879",
      log_path: "/home/alice/.local/state/tunn/up.log",
      web_enabled: false,
      pac: "http://127.0.0.1:22879/proxy.pac",
      pac_state: "off",
      exit: exit ?? makeExit(),
    },
  };
}

describe("panel store reducer", () => {
  it("preserves exit.actionError across subsequent STATUS_LOADED and EXIT_FETCHED updates", () => {
    let state = reducer(initialState, {
      type: "STATUS_LOADED",
      data: makeStatus(),
    });
    expect(state.exit.draftNode).toBe("alpha");

    state = reducer(state, { type: "EXIT_POST_START" });
    expect(state.exit.busy).toBe(true);
    expect(state.exit.actionError).toBe("");

    state = reducer(state, {
      type: "EXIT_POST_ERROR",
      error: "Failed to update exit proxy: dial timeout",
    });
    expect(state.exit.busy).toBe(false);
    expect(state.exit.actionError).toBe(
      "Failed to update exit proxy: dial timeout",
    );

    // Subsequent 3s status refresh must NOT clear the sticky actionError.
    state = reducer(state, {
      type: "STATUS_LOADED",
      data: makeStatus(makeExit({ status: "idle" })),
    });
    expect(state.exit.actionError).toBe(
      "Failed to update exit proxy: dial timeout",
    );

    // Subsequent GET /v1/exit refresh must NOT clear the sticky actionError either.
    state = reducer(state, {
      type: "EXIT_FETCHED",
      data: makeExit({ status: "idle" }),
    });
    expect(state.exit.actionError).toBe(
      "Failed to update exit proxy: dial timeout",
    );

    // Next user exit action clears it.
    state = reducer(state, { type: "EXIT_POST_START" });
    expect(state.exit.actionError).toBe("");
  });

  it("clears exit.actionError on EXIT_POST_SUCCESS and follows selected_node", () => {
    let state = reducer(initialState, {
      type: "STATUS_LOADED",
      data: makeStatus(),
    });
    state = reducer(state, {
      type: "EXIT_POST_ERROR",
      error: "Failed to update exit proxy: boom",
    });
    expect(state.exit.actionError).toContain("boom");

    state = reducer(state, {
      type: "EXIT_POST_SUCCESS",
      data: makeExit({
        enabled: true,
        selected_node: "beta",
        status: "direct",
      }),
    });
    expect(state.exit.actionError).toBe("");
    expect(state.exit.busy).toBe(false);
    expect(state.exit.draftNode).toBe("beta");
  });

  it("keeps user draftNode across refreshes with same node list when no selected_node", () => {
    let state = reducer(initialState, {
      type: "STATUS_LOADED",
      data: makeStatus(),
    });
    state = reducer(state, { type: "EXIT_SELECT_DRAFT", node: "beta" });
    state = reducer(state, {
      type: "STATUS_LOADED",
      data: makeStatus(),
    });
    expect(state.exit.draftNode).toBe("beta");
  });

  it("tracks per-target ping cache, busy state, and errors", () => {
    const sample: PingResult = {
      target: "build-box",
      verdict: "direct-wan",
      routes: [
        { route: "direct-wan", status: "ok", avg_ms: 14.2, min_ms: 12.1, p95_ms: 16.0 },
      ],
    };

    let state = reducer(initialState, {
      type: "PING_START",
      target: "build-box.tunn",
    });
    expect(state.ping.busyTargets["build-box"]).toBe(true);

    state = reducer(state, {
      type: "PING_SUCCESS",
      target: "build-box",
      result: sample,
    });
    expect(state.ping.busyTargets["build-box"]).toBeUndefined();
    expect(state.ping.results["build-box"]?.verdict).toBe("direct-wan");

    state = reducer(state, {
      type: "PING_ERROR",
      target: "exit-box",
      error: "Ping failed: offline",
    });
    expect(state.ping.errors["exit-box"]).toBe("Ping failed: offline");

    state = reducer(state, {
      type: "PING_CACHE_LOADED",
      results: { "exit-box": { target: "exit-box", verdict: "relay", routes: [] } },
    });
    expect(state.ping.results["exit-box"]?.verdict).toBe("relay");
    expect(state.ping.results["build-box"]?.verdict).toBe("direct-wan");
  });

  it("tracks nodeConfig, nodeAction, deviceAction, and nodeLogs independently", () => {
    const cfg: NodeConfig = {
      relay: "tunn.sh",
      panel_port: 22879,
      enabled: true,
      shell: "herdr",
      peer_relay: true,
      mdns: true,
      direct_port: 0,
      ssh_config: true,
      skill: true,
      auto_update: true,
      ssh_443: false,
      shell_options: [{ value: "", label: "Login shell (zsh)", installed: true }],
    };

    let state = reducer(initialState, { type: "NODE_CONFIG_LOADED", data: cfg });
    expect(state.nodeConfig.data?.shell).toBe("herdr");
    expect(state.nodeConfig.saved).toBe(false);

    state = reducer(state, { type: "NODE_CONFIG_SAVE_START" });
    expect(state.nodeConfig.busy).toBe(true);
    state = reducer(state, {
      type: "NODE_CONFIG_SAVE_SUCCESS",
      data: { ...cfg, direct_port: 41234 },
    });
    expect(state.nodeConfig.busy).toBe(false);
    expect(state.nodeConfig.saved).toBe(true);
    expect(state.nodeConfig.data?.direct_port).toBe(41234);

    state = reducer(state, {
      type: "NODE_CONFIG_SAVE_ERROR",
      error: "bad port",
    });
    expect(state.nodeConfig.error).toBe("bad port");
    expect(state.nodeConfig.saved).toBe(false);

    state = reducer(state, { type: "NODE_ACTION_START" });
    expect(state.nodeAction.busy).toBe(true);
    state = reducer(state, { type: "NODE_ACTION_ERROR", error: "stop failed" });
    expect(state.nodeAction.busy).toBe(false);
    expect(state.nodeAction.error).toBe("stop failed");
    state = reducer(state, { type: "NODE_ACTION_DONE" });
    expect(state.nodeAction.error).toBe("");

    state = reducer(state, { type: "DEVICE_ACTION_START" });
    expect(state.deviceAction.busy).toBe(true);
    state = reducer(state, { type: "DEVICE_ACTION_ERROR", error: "409 conflict" });
    expect(state.deviceAction.error).toBe("409 conflict");

    state = reducer(state, { type: "NODE_LOGS_OPEN" });
    state = reducer(state, { type: "NODE_LOGS_LINE", line: "[node] ready" });
    expect(state.nodeLogs.streamState).toBe("live");
    expect(state.nodeLogs.lines).toEqual(["[node] ready"]);
    expect(state.logs.lines).toEqual([]);
    state = reducer(state, { type: "NODE_LOGS_TOGGLE_AUTOSCROLL" });
    expect(state.nodeLogs.autoScroll).toBe(false);
    expect(state.logs.autoScroll).toBe(true);
    state = reducer(state, { type: "NODE_LOGS_CLEAR" });
    expect(state.nodeLogs.lines).toEqual([]);
  });
});

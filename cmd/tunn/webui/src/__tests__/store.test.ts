import { describe, expect, it } from "vitest";
import type { ExitStatus, StatusReport } from "../api";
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
    binary: "/usr/local/bin/tunn",
    state: "online",
    node: "workstation",
    room: "dev",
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
});

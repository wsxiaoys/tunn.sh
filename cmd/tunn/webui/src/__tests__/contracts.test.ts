import { afterEach, describe, expect, it, vi } from "vitest";
import localapiExitContract from "../../../../../testdata/contracts/localapi_exit.json";
import localapiStatusContract from "../../../../../testdata/contracts/localapi_status.json";
import localapiWebToggleContract from "../../../../../testdata/contracts/localapi_web_toggle.json";
import pingResultContract from "../../../../../testdata/contracts/ping_result.json";
import {
  postWeb,
  type Conflict,
  type ExitStatus,
  type PingResult,
  type StatusReport,
  type WebToggleResp,
} from "../api";
import { initialState, normalizePingKey, reducer } from "../store";
import {
  aggregateDialSessions,
  aggregateInboundSessions,
  exitStatusVariant,
  extensionOpenUrl,
  formatDirectLine,
  formatExitNodeOption,
  formatExitPathHeadline,
} from "../utils";

interface ContractCase<T> {
  name: string;
  description: string;
  wire: T;
}

interface ContractDoc<T> {
  version: number;
  contract: string;
  cases: ContractCase<T>[];
}

const VALID_NODE_STATES = new Set(["", "connected", "reconnecting"]);
const VALID_NODE_TRANSPORTS = new Set(["", ":22", ":443 fallback"]);
const VALID_EXIT_STATUSES = new Set([
  "idle",
  "direct",
  "direct-wan",
  "peer-relay",
  "UDP blocked",
]);

describe("Go <-> WebUI LocalAPI golden contracts", () => {
  const originalFetch = globalThis.fetch;

  afterEach(() => {
    vi.stubGlobal("fetch", originalFetch);
  });

  it("validates localapi_status.json against StatusReport, store reducer, and utils", () => {
    const doc: ContractDoc<StatusReport> = localapiStatusContract;
    expect(doc.version).toBe(1);
    expect(doc.contract).toBe("localapi_status");
    expect(doc.cases.length).toBeGreaterThanOrEqual(4);

    for (const tc of doc.cases) {
      const wire: StatusReport = tc.wire;
      expect(typeof wire.running).toBe("boolean");
      expect(typeof wire.mode).toBe("string");
      expect(VALID_NODE_STATES.has(wire.state ?? "")).toBe(true);
      expect(VALID_NODE_TRANSPORTS.has(wire.transport ?? "")).toBe(true);
      expect(wire.device).toBeDefined();
      expect(typeof wire.device.pac_state).toBe("string");

      if (wire.device.exit) {
        expect(VALID_EXIT_STATUSES.has(wire.device.exit.status)).toBe(true);
      }

      // Feed real Go wire payload through the WebUI store reducer.
      const state = reducer(initialState, { type: "STATUS_LOADED", data: wire });
      expect(state.connection).toBe("ok");
      expect(state.status).toEqual(wire);

      if (tc.name === "unified_connected_with_exit_and_sessions") {
        expect(wire.panel_port).toBe(22879);
        expect(wire.node_enabled).toBe(true);
        expect(wire.device_enabled).toBe(true);
        expect(wire.room_roles).toEqual({ device: true, node: true });
        expect(formatDirectLine(wire.nat, wire.direct_port, wire.candidates)).toBe(
          "cone · udp :41641 (4 candidates)",
        );
        expect(state.exit.draftNode).toBe("exit-box");
        expect(
          formatExitPathHeadline(
            wire.device.exit?.enabled,
            wire.device.exit?.status,
          ),
        ).toEqual({ label: "AMP · GENEVE", variant: "signal" });

        const dialAgg = aggregateDialSessions(wire.device.sessions ?? []);
        expect(dialAgg.map((g) => g.text)).toEqual([
          "SSH · DIRECT · 15ms",
          "SSH · AMP · 24ms",
        ]);
        const inboundAgg = aggregateInboundSessions(wire.inbound_sessions ?? []);
        expect(inboundAgg.map((g) => g.text)).toEqual([
          "IN · SSH · DIRECT LAN",
          "IN · EXIT · PEER RELAY",
        ]);
        expect(wire.extensions).toEqual({
          app: { transport: "yamux", meta: { mux: "hc" } },
          chat: { transport: "http", meta: { port: 7318 } },
        });
        expect(extensionOpenUrl(wire.extensions?.app?.meta)).toBeNull();
        expect(extensionOpenUrl(wire.extensions?.chat?.meta)).toBe(
          "http://127.0.0.1:7318/",
        );
      }

      if (tc.name === "reconnecting_with_pac_conflict_and_udp_blocked_exit") {
        const conflicts: Conflict[] = wire.device.conflicts ?? [];
        expect(conflicts).toHaveLength(1);
        expect(conflicts[0]).toEqual({
          target: "Wi-Fi",
          kind: "http",
          detail: "HTTP proxy already enabled (127.0.0.1:7890)",
        });
        expect(
          formatExitPathHeadline(
            wire.device.exit?.enabled,
            wire.device.exit?.status,
          ),
        ).toEqual({ label: "UDP BLOCKED", variant: "warn" });
      }

      if (tc.name === "foreground_device_only_node_stopped") {
        expect(wire.device.mode).toBe("foreground");
        expect(wire.device.unsupported).toBe(true);
        expect(wire.node_enabled).toBe(false);
        expect(wire.device_enabled).toBe(true);
      }

      if (tc.name === "pure_node_device_stopped") {
        expect(wire.node_enabled).toBe(true);
        expect(wire.device_enabled).toBe(false);
        expect(wire.device.running).toBe(false);
        expect(wire.room_roles).toEqual({ device: false, node: true });
      }
    }
  });

  it("validates localapi_exit.json against ExitStatus, store reducer, and utils", () => {
    const doc: ContractDoc<ExitStatus> = localapiExitContract;
    expect(doc.version).toBe(1);
    expect(doc.contract).toBe("localapi_exit");

    const seenStatuses = new Set<string>();
    for (const tc of doc.cases) {
      const wire: ExitStatus = tc.wire;
      expect(VALID_EXIT_STATUSES.has(wire.status)).toBe(true);
      seenStatuses.add(wire.status);

      const state = reducer(initialState, { type: "EXIT_FETCHED", data: wire });
      expect(state.exit.data).toEqual(wire);

      const headline = formatExitPathHeadline(wire.enabled, wire.status);
      const variant = exitStatusVariant(wire.status);

      switch (wire.status) {
        case "direct":
        case "direct-wan":
          expect(variant).toBe("ok");
          expect(headline).toEqual({ label: "DIRECT QUIC", variant: "ok" });
          break;
        case "peer-relay":
          expect(variant).toBe("signal");
          expect(headline).toEqual({ label: "AMP · GENEVE", variant: "signal" });
          break;
        case "UDP blocked":
          expect(variant).toBe("warn");
          expect(headline).toEqual({ label: "UDP BLOCKED", variant: "warn" });
          break;
        case "idle":
          expect(variant).toBe("muted");
          expect(headline).toEqual({ label: "LOCAL EGRESS", variant: "muted" });
          break;
      }

      if (wire.nodes && wire.nodes.length > 0) {
        const formatted = wire.nodes
          .filter((n) => n.relay)
          .map((n) => formatExitNodeOption(n));
        expect(formatted).toEqual([
          "exit-box (online)",
          "backup-exit (online, symmetric NAT)",
          "offline-exit (offline)",
        ]);
      }
    }

    // Ensure golden vectors cover all 5 real Go exit.Status values.
    expect(seenStatuses).toEqual(VALID_EXIT_STATUSES);

    // Impossible legacy Go values must fall through to muted/default, never ok/signal/warn.
    for (const impossible of ["direct-lan", "amp", "connecting"]) {
      expect(exitStatusVariant(impossible)).toBe("muted");
      expect(formatExitPathHeadline(true, impossible)).toEqual({
        label: impossible.toUpperCase(),
        variant: "muted",
      });
    }
  });

  it("validates localapi_web_toggle.json against WebToggleResp and postWeb()", async () => {
    const doc: ContractDoc<WebToggleResp> = localapiWebToggleContract;
    expect(doc.version).toBe(1);
    expect(doc.contract).toBe("localapi_web_toggle");
    expect(doc.cases.length).toBeGreaterThanOrEqual(4);

    for (const tc of doc.cases) {
      vi.stubGlobal(
        "fetch",
        vi.fn(async () => {
          return new Response(JSON.stringify(tc.wire), {
            status: 200,
            headers: { "Content-Type": "application/json" },
          });
        }),
      );

      const resp: WebToggleResp = await postWeb(tc.wire.enabled);
      expect(resp).toEqual(tc.wire);
      expect(typeof resp.enabled).toBe("boolean");
      expect(typeof resp.pac_url).toBe("string");
      expect(typeof resp.pac_state).toBe("string");

      if (tc.name === "enabled_conflict") {
        expect(resp.conflicts).toHaveLength(1);
        expect(resp.conflicts?.[0].kind).toBe("pac");
        expect(resp.conflicts?.[0].target).toBe("Wi-Fi");
      }
      if (tc.name === "enabled_unsupported") {
        expect(resp.unsupported).toBe(true);
        expect(resp.unsupported_reason).toBeTruthy();
      }
      if (tc.name === "disabled_off") {
        expect(resp.restored).toEqual(["Wi-Fi"]);
        expect(resp.skipped).toEqual(["Ethernet"]);
      }
    }
  });

  it("validates shared Go ping_result.json against PingResult and store reducer", () => {
    const doc: ContractDoc<PingResult> = pingResultContract;
    expect(doc.version).toBe(1);
    expect(doc.contract).toBe("ping_result");
    expect(doc.cases.length).toBeGreaterThanOrEqual(4);

    let state = initialState;
    for (const tc of doc.cases) {
      const wire: PingResult = tc.wire;
      expect(typeof wire.target).toBe("string");
      expect(Array.isArray(wire.routes)).toBe(true);
      expect(typeof wire.verdict).toBe("string");

      const key = normalizePingKey(wire.target);
      state = reducer(state, {
        type: "PING_SUCCESS",
        target: wire.target,
        result: wire,
      });
      expect(state.ping.results[key]).toEqual(wire);
    }

    const full = doc.cases.find((c) => c.name === "full_four_routes_with_bw");
    expect(full).toBeDefined();
    expect(full?.wire.routes.map((r) => r.route)).toEqual([
      "direct-lan",
      "direct-wan",
      "peer-relay",
      "relay",
    ]);
  });
});

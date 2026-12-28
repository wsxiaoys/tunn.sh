import { vi } from "vitest";
import type {
  DialSessionRecord,
  ExitStatus,
  InboundSessionRecord,
  PingResult,
  StatusReport,
} from "../api";

export class MockEventSource {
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

export function makeDial(
  overrides: Partial<DialSessionRecord> & { pid: number },
): DialSessionRecord {
  return {
    target: "alpha",
    port: "22",
    started_at: "2026-04-01T10:00:00Z",
    updated_at: "2026-04-01T10:00:01Z",
    ...overrides,
  };
}

export function makeInbound(
  overrides: Partial<InboundSessionRecord> & { id: string },
): InboundSessionRecord {
  return {
    service: "ssh",
    peer: "alpha",
    peer_kind: "node",
    started_at: "2026-04-01T10:05:00Z",
    updated_at: "2026-04-01T10:05:00Z",
    ...overrides,
  };
}

export function makeExit(overrides: Partial<ExitStatus> = {}): ExitStatus {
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

export function makeStatus(overrides?: {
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

export function jsonResponse(body: unknown, status = 200): Response {
  return new Response(JSON.stringify(body), {
    status,
    headers: { "Content-Type": "application/json" },
  });
}

export interface StubPanelFetchOptions {
  exit?: unknown | (() => unknown);
  pingResults?: Record<string, PingResult>;
  onRequest?: (
    url: string,
    init?: RequestInit,
  ) => Response | undefined | Promise<Response | undefined>;
}

export function stubPanelFetch(
  statusOrGetter: StatusReport | (() => StatusReport) = makeStatus(),
  options?: StubPanelFetchOptions,
) {
  const getStatus =
    typeof statusOrGetter === "function"
      ? statusOrGetter
      : () => statusOrGetter;

  const fetchMock = vi.fn(
    async (input: RequestInfo | URL, init?: RequestInit) => {
      const url = String(input);
      if (options?.onRequest) {
        const custom = await options.onRequest(url, init);
        if (custom) return custom;
      }
      if (url === "/v1/status") {
        return jsonResponse(getStatus());
      }
      if (url.startsWith("/v1/exit") && (!init?.method || init.method === "GET")) {
        const exitBody =
          options?.exit !== undefined
            ? typeof options.exit === "function"
              ? (options.exit as () => unknown)()
              : options.exit
            : getStatus().device.exit;
        return jsonResponse(exitBody);
      }
      if (url === "/v1/ping" && (!init?.method || init.method === "GET")) {
        return jsonResponse({ results: options?.pingResults ?? {} });
      }
      return jsonResponse({}, 404);
    },
  );

  vi.stubGlobal("fetch", fetchMock);
  return fetchMock;
}

export interface Conflict {
  target?: string;
  detail?: string;
}

export interface RecentOrigin {
  origin: string;
  last_status: number;
  rewrite_enabled: boolean;
}

export interface ExitNodeInfo {
  name: string;
  status: string;
  platform?: string;
  note?: string;
  host_key?: string;
  nat?: string;
  relay?: boolean;
}

export interface ExitStatus {
  enabled: boolean;
  selected_node?: string;
  status: string;
  last_error?: string;
  listen?: string;
  socks5_url?: string;
  http_url?: string;
  nodes?: ExitNodeInfo[];
  nodes_fetch_error?: string;
}

export interface DialSessionRecord {
  pid: number;
  target: string;
  port?: string;
  route?: string;
  amp?: boolean;
  rtt_ms?: number;
  started_at: string;
  updated_at: string;
}

export interface InboundSessionRecord {
  id: string;
  service: string; // "ssh" | "exit"
  peer: string;
  peer_kind?: string; // "node" | "device" | "unknown"
  device?: string;
  fp?: string;
  route?: string;
  started_at: string;
  updated_at: string;
}

export interface DeviceStatus {
  installed: boolean;
  running: boolean;
  mode: string;
  unit_path?: string;
  listen?: string;
  panel_url?: string;
  relay?: string;
  log_path: string;
  web_enabled: boolean;
  rewrite?: Record<string, boolean>;
  recent_origins?: RecentOrigin[];
  pac?: string;
  pac_state: string;
  applied?: string[];
  conflicts?: Conflict[];
  unsupported?: boolean;
  unsupported_reason?: string;
  exit?: ExitStatus;
  sessions?: DialSessionRecord[];
}

export interface StatusReport {
  running: boolean;
  pid: number;
  mode: string;
  unit_path?: string;
  state_dir: string;
  log_path: string;
  notes_path?: string;
  binary: string;
  state?: string;
  room?: string;
  node?: string;
  relay?: string;
  panel_port?: number;
  node_enabled?: boolean;
  device_enabled?: boolean;
  transport?: string;
  nat?: string;
  direct_port?: number;
  candidates?: number;
  shell?: string;
  since?: string;
  last_error?: string;
  retry_in?: string;
  inbound_sessions?: InboundSessionRecord[];
  device: DeviceStatus;
}

export interface PingRouteResult {
  route: string;
  amp?: boolean;
  status: string;
  detail?: string;
  count?: number;
  lost?: number;
  min_ms?: number;
  avg_ms?: number;
  p95_ms?: number;
  up_mbs?: number;
  down_mbs?: number;
  connect_ms?: number;
  error?: string;
}

export interface PingResult {
  target: string;
  caller_nat?: string;
  node_nat?: string;
  region?: string;
  routes: PingRouteResult[];
  verdict: string;
}

export interface PingCacheResp {
  results: Record<string, PingResult>;
}

export interface RewriteReq {
  default?: boolean;
  origin?: string;
  enabled?: boolean;
  remove?: boolean;
}

export interface RewriteResp {
  rewrite: Record<string, boolean>;
}

export interface RewritePrompt {
  id: string;
  origin: string;
  url: string;
  status: number;
  snippet?: string;
}

export interface ExitUpdateReq {
  enabled?: boolean;
  node?: string;
}

export interface ShellOption {
  value: string;
  label: string;
  installed: boolean;
}

export interface NodeConfig {
  relay: string;
  panel_port: number;
  enabled: boolean;
  shell: string;
  peer_relay: boolean;
  mdns: boolean;
  direct_port: number;
  ssh_config: boolean;
  skill: boolean;
  auto_update: boolean;
  ssh_443: boolean;
  shell_options: ShellOption[];
}

export interface NodeConfigUpdateReq {
  shell?: string;
  peer_relay?: boolean;
  mdns?: boolean;
  direct_port?: number;
  ssh_config?: boolean;
  skill?: boolean;
  auto_update?: boolean;
  ssh_443?: boolean;
}

export type LogSource = "all" | "node" | "device" | "panel";

export class ApiHttpError extends Error {
  readonly status: number;

  constructor(status: number, message: string) {
    super(message);
    this.name = "ApiHttpError";
    this.status = status;
  }
}

async function parseErrorBody(res: Response): Promise<string> {
  const body = (await res.json().catch(() => ({}))) as { error?: string };
  return body.error || `HTTP ${res.status}`;
}

export async function fetchStatus(): Promise<StatusReport> {
  const res = await fetch("/v1/status", { cache: "no-store" });
  if (!res.ok) {
    throw new ApiHttpError(res.status, `HTTP ${res.status}`);
  }
  return (await res.json()) as StatusReport;
}

export async function postWeb(enabled: boolean): Promise<unknown> {
  const res = await fetch("/v1/web", {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ enabled }),
  });
  const body = (await res.json().catch(() => ({}))) as { error?: string };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

export async function postRewrite(payload: RewriteReq): Promise<RewriteResp> {
  const res = await fetch("/v1/web/rewrite", {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  const body = (await res.json().catch(() => ({}))) as RewriteResp & {
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

export async function fetchRewritePrompt(id: string): Promise<RewritePrompt> {
  const res = await fetch(
    `/v1/web/rewrite-prompt?id=${encodeURIComponent(id)}`,
    { cache: "no-store" },
  );
  if (!res.ok) {
    throw new ApiHttpError(res.status, await parseErrorBody(res));
  }
  return (await res.json()) as RewritePrompt;
}

export async function fetchExit(force = false): Promise<ExitStatus> {
  const url = force ? "/v1/exit?refresh=1" : "/v1/exit";
  const res = await fetch(url, { cache: "no-store" });
  if (!res.ok) {
    throw new ApiHttpError(res.status, `HTTP ${res.status}`);
  }
  return (await res.json()) as ExitStatus;
}

export async function postExit(payload: ExitUpdateReq): Promise<ExitStatus> {
  const res = await fetch("/v1/exit", {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  const body = (await res.json().catch(() => ({}))) as ExitStatus & {
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

export async function fetchPingCache(): Promise<Record<string, PingResult>> {
  const res = await fetch("/v1/ping", { cache: "no-store" });
  if (!res.ok) {
    throw new ApiHttpError(res.status, `HTTP ${res.status}`);
  }
  const body = (await res.json()) as PingCacheResp;
  return body && body.results ? body.results : {};
}

export async function postPing(target: string): Promise<PingResult> {
  const res = await fetch("/v1/ping", {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify({ target }),
  });
  const body = (await res.json().catch(() => ({}))) as PingResult & {
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

export async function fetchNodeConfig(): Promise<NodeConfig> {
  const res = await fetch("/v1/node/config", { cache: "no-store" });
  if (!res.ok) {
    throw new ApiHttpError(res.status, await parseErrorBody(res));
  }
  return (await res.json()) as NodeConfig;
}

export async function postNodeConfig(
  payload: NodeConfigUpdateReq,
): Promise<NodeConfig> {
  const res = await fetch("/v1/node/config", {
    method: "POST",
    cache: "no-store",
    headers: { "Content-Type": "application/json" },
    body: JSON.stringify(payload),
  });
  const body = (await res.json().catch(() => ({}))) as NodeConfig & {
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return body;
}

export async function postNodeAction(
  action: "start" | "stop" | "reload",
): Promise<{ running: boolean }> {
  const res = await fetch(`/v1/node/${action}`, {
    method: "POST",
    cache: "no-store",
  });
  const body = (await res.json().catch(() => ({}))) as {
    running?: boolean;
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return { running: Boolean(body.running) };
}

export async function postDeviceAction(
  action: "start" | "stop",
): Promise<{ running: boolean }> {
  const res = await fetch(`/v1/device/${action}`, {
    method: "POST",
    cache: "no-store",
  });
  const body = (await res.json().catch(() => ({}))) as {
    running?: boolean;
    error?: string;
  };
  if (!res.ok) {
    throw new ApiHttpError(res.status, body.error || `HTTP ${res.status}`);
  }
  return { running: Boolean(body.running) };
}

export interface OpenLogsOptions {
  url?: string;
  source?: LogSource;
  onOpen: () => void;
  onLine: (line: string) => void;
  onError: () => void;
}

export function openLogs(options: OpenLogsOptions): () => void {
  const defaultURL = options.source
    ? `/v1/logs?n=200&follow=1&source=${encodeURIComponent(options.source)}`
    : "/v1/logs?n=200&follow=1";
  const es = new EventSource(options.url ?? defaultURL);
  es.onopen = () => {
    options.onOpen();
  };
  es.onmessage = (ev: MessageEvent<string>) => {
    options.onLine(ev.data);
  };
  es.onerror = () => {
    options.onError();
  };
  return () => {
    es.close();
  };
}

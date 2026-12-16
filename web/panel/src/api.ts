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
  online: boolean;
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
  rules?: string;
  exit_port?: number;
  exit?: ExitStatus;
}

export interface StatusReport {
  running: boolean;
  pid: number;
  mode: string;
  unit_path?: string;
  state_dir: string;
  log_path: string;
  binary: string;
  state?: string;
  room?: string;
  node?: string;
  relay?: string;
  transport?: string;
  nat?: string;
  direct_port?: number;
  candidates?: number;
  shell?: string;
  since?: string;
  last_error?: string;
  retry_in?: string;
  device: DeviceStatus;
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

export interface OpenLogsOptions {
  url?: string;
  onOpen: () => void;
  onLine: (line: string) => void;
  onError: () => void;
}

export function openLogs(options: OpenLogsOptions): () => void {
  const es = new EventSource(options.url ?? "/v1/logs?n=200&follow=1");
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

import type { ExitStatus } from "../api";
import { exitStatusVariant, formatExitNodeOption } from "../utils";
import { CopyButton } from "./CopyButton";

export interface ExitProxyCardProps {
  exitData: ExitStatus | null;
  busy: boolean;
  actionError: string;
  draftNode: string;
  onToggleExit: () => void;
  onChangeNode: (node: string) => void;
}

export function ExitProxyCard({
  exitData,
  busy,
  actionError,
  draftNode,
  onToggleExit,
  onChangeNode,
}: ExitProxyCardProps) {
  const exitEnabled = Boolean(exitData?.enabled);
  const relayNodes = Array.isArray(exitData?.nodes)
    ? exitData.nodes.filter((n) => Boolean(n && n.relay && n.name))
    : [];
  const hasNodes = relayNodes.length > 0;

  const selectDisabled = !exitData || busy || !hasNodes;
  const toggleDisabled = !exitData || busy || (!exitEnabled && !hasNodes);

  const statusLabel = exitData?.status || "idle";
  const detailParts: string[] = [];
  if (exitData?.selected_node) {
    detailParts.push(exitData.selected_node);
  }
  if (exitData?.last_error) {
    detailParts.push(exitData.last_error);
  }
  const detailText = detailParts.join(" · ");

  const socksURL = exitData?.socks5_url || "socks5h://127.0.0.1:22880";
  const httpURL = exitData?.http_url || "http://127.0.0.1:22880";

  const errorText = exitData?.nodes_fetch_error
    ? `Room node discovery failed: ${exitData.nodes_fetch_error}`
    : actionError;

  return (
    <section className="card card-hero" aria-labelledby="exit-heading">
      <div className="hero-head">
        <div className="hero-title-group">
          <div className="title-row">
            <h2 id="exit-heading">Exit Proxy</h2>
            <span className="code-pill">SOCKS5 / HTTP</span>
          </div>
          <p className="hint">
            Route outbound traffic through a relay-capable node in your room
            (local routing only).
          </p>
        </div>
        <div className="switch-wrap">
          <button
            id="exit-toggle"
            className="switch"
            type="button"
            role="switch"
            aria-checked={exitEnabled}
            aria-labelledby="exit-heading"
            disabled={toggleDisabled}
            onClick={onToggleExit}
          >
            <span className="switch-track">
              <span className="switch-thumb" />
            </span>
            <span className="switch-label" id="exit-toggle-label">
              {exitEnabled ? "ON" : "OFF"}
            </span>
          </button>
        </div>
      </div>

      <div className="divider" />

      <dl className="kv kv-hero" id="exit-kv">
        <dt>Exit node</dt>
        <dd>
          <div className="exit-select-row">
            <select
              id="exit-node-select"
              className="select-input"
              aria-label="Exit node"
              disabled={selectDisabled}
              value={hasNodes ? draftNode : ""}
              onChange={(ev) => onChangeNode(ev.target.value)}
            >
              {!hasNodes ? (
                <option value="">No relay-capable nodes in this room</option>
              ) : (
                relayNodes.map((n) => (
                  <option key={n.name} value={n.name}>
                    {formatExitNodeOption(n)}
                  </option>
                ))
              )}
            </select>
          </div>
        </dd>

        <dt>Status</dt>
        <dd>
          <div className="exit-status-row">
            <span
              className={`pill pill-${exitStatusVariant(statusLabel)}`}
              id="exit-status-pill"
            >
              {statusLabel}
            </span>
            <span
              className="exit-status-detail"
              id="exit-status-detail"
              title={detailText || undefined}
            >
              {detailText}
            </span>
          </div>
        </dd>

        <dt>SOCKS5</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="kv-exit-socks5"
              title={exitData ? socksURL : undefined}
            >
              {socksURL}
            </span>
            <CopyButton id="copy-exit-socks5" value={socksURL} />
          </div>
        </dd>

        <dt>HTTP</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="kv-exit-http"
              title={exitData ? httpURL : undefined}
            >
              {httpURL}
            </span>
            <CopyButton id="copy-exit-http" value={httpURL} />
          </div>
        </dd>
      </dl>

      <div
        id="exit-error"
        className="alert alert-err"
        role="alert"
        hidden={!errorText}
      >
        {errorText}
      </div>
    </section>
  );
}

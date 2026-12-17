import type { StatusReport } from "../api";
import { capitalize, shortenHomePath } from "../utils";
import { CopyButton } from "./CopyButton";

export interface StatusRowProps {
  status: StatusReport | null;
}

export function StatusRow({ status }: StatusRowProps) {
  const dev = status?.device ?? null;

  let devBadgeLabel = "—";
  let devBadgeVariant = "muted";
  if (dev) {
    if (dev.running) {
      devBadgeLabel = "Running";
      devBadgeVariant = "ok";
    } else if (dev.installed) {
      devBadgeLabel = "Stopped";
      devBadgeVariant = "warn";
    } else {
      devBadgeLabel = "Not running";
      devBadgeVariant = "muted";
    }
  }

  const devWebEnabled = Boolean(dev?.web_enabled);
  const devUnitPath = dev?.unit_path || "";
  const devLogPath = dev?.log_path || "";

  let nodeBadgeLabel = "—";
  let nodeBadgeVariant = "muted";
  let nodePidText = "";
  if (status) {
    if (status.running) {
      nodeBadgeLabel = capitalize(status.state || "running");
      nodeBadgeVariant = "ok";
      if (status.pid) {
        nodePidText = `pid ${status.pid}`;
      }
    } else {
      nodeBadgeLabel = "Stopped";
      nodeBadgeVariant = "muted";
    }
  }

  const nodeUnitPath = status?.unit_path || "";
  const nodeLogPath = status?.log_path || "";
  const showTransport = Boolean(status?.relay && status?.transport);

  return (
    <div className="status-row">
      <section className="card" aria-labelledby="device-heading">
        <div className="card-head">
          <h2 id="device-heading">Device</h2>
          <span className={`pill pill-${devBadgeVariant}`} id="st-dev-badge">
            {devBadgeLabel}
          </span>
        </div>
        <dl className="kv kv-compact">
          <dt>Proxy</dt>
          <dd>
            <span
              className="mono-trunc"
              id="st-dev-proxy"
              title={dev?.exit?.listen || undefined}
            >
              {dev?.exit?.listen || "—"}
            </span>
          </dd>

          <dt>*.tunn Web</dt>
          <dd id="st-dev-web">
            {!dev ? (
              "—"
            ) : (
              <span
                className={
                  devWebEnabled ? "inline-status" : "inline-status is-off"
                }
              >
                <span
                  className={devWebEnabled ? "mini-dot ok" : "mini-dot"}
                  aria-hidden="true"
                />
                {devWebEnabled ? "Enabled" : "Disabled"}
              </span>
            )}
          </dd>

          <dt>Service</dt>
          <dd id="st-dev-service">
            <div className="service-cell">
              <span className="mode-badge" id="st-dev-mode">
                {dev?.mode || "none"}
              </span>
              <div
                className="copy-row sub-path-row"
                id="st-dev-unit-row"
                hidden={!devUnitPath}
              >
                <span
                  className="mono-trunc path-muted"
                  id="st-dev-unit"
                  title={devUnitPath || undefined}
                >
                  {devUnitPath ? shortenHomePath(devUnitPath) : ""}
                </span>
                <CopyButton id="copy-dev-unit" value={devUnitPath} />
              </div>
            </div>
          </dd>

          <dt>Relay</dt>
          <dd>
            <span
              className="mono-trunc"
              id="st-dev-relay"
              title={dev?.relay || undefined}
            >
              {dev?.relay || "—"}
            </span>
          </dd>

          <dt>Log</dt>
          <dd>
            <div className="copy-row">
              <span
                className="mono-trunc"
                id="st-dev-log"
                title={devLogPath || undefined}
              >
                {devLogPath ? shortenHomePath(devLogPath) : "—"}
              </span>
              <CopyButton
                id="copy-dev-log"
                value={devLogPath}
                hidden={!devLogPath}
              />
            </div>
          </dd>
        </dl>
      </section>

      <section className="card" aria-labelledby="node-heading">
        <div className="card-head">
          <h2 id="node-heading">Node Daemon</h2>
          <div className="badge-group">
            <span className="pid-tag" id="st-node-pid" hidden={!nodePidText}>
              {nodePidText}
            </span>
            <span
              className={`pill pill-${nodeBadgeVariant}`}
              id="st-node-badge"
            >
              {nodeBadgeLabel}
            </span>
          </div>
        </div>
        <dl className="kv kv-compact">
          <dt>Node</dt>
          <dd>
            <span
              className="mono-trunc"
              id="st-node-name"
              title={status?.node || undefined}
            >
              {status?.node || "—"}
            </span>
          </dd>

          <dt>Room</dt>
          <dd>
            <span
              className="mono-trunc"
              id="st-node-room"
              title={status?.room || undefined}
            >
              {status?.room || "—"}
            </span>
          </dd>

          <dt>Relay</dt>
          <dd>
            <div className="inline-meta">
              <span
                className="mono-trunc"
                id="st-node-relay"
                title={status?.relay || undefined}
              >
                {status?.relay || "—"}
              </span>
              <span
                className="transport-tag"
                id="st-node-transport"
                hidden={!showTransport}
              >
                {showTransport ? status?.transport : ""}
              </span>
            </div>
          </dd>

          <dt>Service</dt>
          <dd id="st-node-service">
            <div className="service-cell">
              <span className="mode-badge" id="st-node-mode">
                {status?.mode || "none"}
              </span>
              <div
                className="copy-row sub-path-row"
                id="st-node-unit-row"
                hidden={!nodeUnitPath}
              >
                <span
                  className="mono-trunc path-muted"
                  id="st-node-unit"
                  title={nodeUnitPath || undefined}
                >
                  {nodeUnitPath ? shortenHomePath(nodeUnitPath) : ""}
                </span>
                <CopyButton id="copy-node-unit" value={nodeUnitPath} />
              </div>
            </div>
          </dd>

          <dt>Log</dt>
          <dd>
            <div className="copy-row">
              <span
                className="mono-trunc"
                id="st-node-log"
                title={nodeLogPath || undefined}
              >
                {nodeLogPath ? shortenHomePath(nodeLogPath) : "—"}
              </span>
              <CopyButton
                id="copy-node-log"
                value={nodeLogPath}
                hidden={!nodeLogPath}
              />
            </div>
          </dd>
        </dl>
      </section>
    </div>
  );
}

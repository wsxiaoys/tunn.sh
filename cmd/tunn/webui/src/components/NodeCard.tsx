import type { StatusReport } from "../api";
import {
  capitalize,
  formatDirectLine,
  formatSince,
  shortenHomePath,
  type PillVariant,
} from "../utils";
import { CopyButton } from "./CopyButton";
import { NodeCritter } from "./NodeCritter";

export interface NodeCardProps {
  status: StatusReport | null;
  actionBusy?: boolean;
  actionError?: string;
  onStart?: () => void;
  onStop?: () => void;
  onReload?: () => void;
}

export function NodeCard({
  status,
  actionBusy = false,
  actionError = "",
  onStart,
  onStop,
  onReload,
}: NodeCardProps) {
  let badgeLabel = "—";
  let badgeVariant: PillVariant = "muted";
  let pidText = "";
  let retryText = "";

  if (status) {
    if (status.running) {
      if (status.state === "reconnecting") {
        badgeLabel = "Reconnecting";
        badgeVariant = "warn";
        if (status.retry_in) {
          retryText = `retry in ${status.retry_in}`;
        }
      } else {
        badgeLabel = capitalize(status.state || "running");
        badgeVariant = "ok";
      }
      if (status.pid) {
        pidText = `pid ${status.pid}`;
      }
    } else {
      badgeLabel = "Stopped";
      badgeVariant = "muted";
    }
  }

  const unitPath = status?.unit_path || "";
  const binaryPath = status?.binary || "";
  const stateDir = status?.state_dir || "";
  const logPath = status?.log_path || "";
  const notesPath = status?.notes_path || "";
  const showTransport = Boolean(status?.relay && status?.transport);
  const directText = formatDirectLine(
    status?.nat,
    status?.direct_port,
    status?.candidates,
  );
  const shellText = status?.shell || "";
  const sinceRaw = status?.since || "";
  const sinceText = formatSince(sinceRaw);
  const lastError = status?.last_error || "";

  return (
    <section className="card" aria-labelledby="node-heading">
      <div className="card-head">
        <h2 id="node-heading">Node</h2>
        <div className="badge-group">
          {retryText && (
            <span className="transport-tag" id="st-node-retry">
              {retryText}
            </span>
          )}
          {pidText && (
            <span className="pid-tag" id="st-node-pid">
              {pidText}
            </span>
          )}
          <span className={`pill pill-${badgeVariant}`} id="st-node-badge">
            {badgeLabel}
          </span>
        </div>
      </div>

      <div className="node-hero-row">
        <NodeCritter seed={status?.node || "local-node"} />
        <div style={{ minWidth: 0, flex: "1 1 auto" }}>
          <div className="label">Local Node Runtime</div>
          <div
            className="mono-trunc"
            id="st-node-name"
            style={{ fontSize: "16px", fontWeight: 600, marginTop: "2px" }}
            title={status?.node || undefined}
          >
            {status?.node || "—"}
          </div>
          <div className="hint" style={{ marginTop: "2px" }}>
            Room:{" "}
            <span className="mono" id="st-node-room" title={status?.room || undefined}>
              {status?.room || "—"}
            </span>
          </div>
        </div>
        {status && (
          <div className="role-actions">
            {status.running ? (
              <>
                {onReload && (
                  <button
                    id="node-reload-btn"
                    type="button"
                    className="btn btn-sm"
                    disabled={actionBusy}
                    onClick={onReload}
                  >
                    Restart
                  </button>
                )}
                {onStop && (
                  <button
                    id="node-stop-btn"
                    type="button"
                    className="btn btn-sm"
                    disabled={actionBusy}
                    onClick={onStop}
                  >
                    Stop
                  </button>
                )}
              </>
            ) : (
              onStart && (
                <button
                  id="node-start-btn"
                  type="button"
                  className="btn btn-sm btn-primary"
                  disabled={actionBusy}
                  onClick={onStart}
                >
                  Start Node
                </button>
              )
            )}
          </div>
        )}
      </div>

      {actionError && (
        <div
          className="alert alert-err"
          id="node-action-error"
          role="alert"
        >
          {actionError}
        </div>
      )}

      {lastError && (
        <div
          className="alert alert-err node-error"
          id="st-node-error"
          role="alert"
        >
          {lastError}
          {status?.retry_in && !retryText ? ` (retry in ${status.retry_in})` : ""}
        </div>
      )}

      <dl className="kv kv-hero">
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
            {showTransport && (
              <span className="transport-tag" id="st-node-transport">
                {status?.transport}
              </span>
            )}
          </div>
        </dd>

        {directText && (
          <>
            <dt>Direct</dt>
            <dd>
              <span
                className="mono-trunc"
                id="st-node-direct"
                title={directText}
              >
                {directText}
              </span>
            </dd>
          </>
        )}

        {shellText && (
          <>
            <dt>Shell</dt>
            <dd>
              <span className="mono-trunc" id="st-node-shell" title={shellText}>
                {shellText}
              </span>
            </dd>
          </>
        )}

        {sinceText && (
          <>
            <dt>Since</dt>
            <dd>
              <span className="mono-trunc" id="st-node-since" title={sinceRaw}>
                {sinceText}
              </span>
            </dd>
          </>
        )}

        <dt>Service</dt>
        <dd id="st-node-service">
          <div className="service-cell">
            <span className="mode-badge" id="st-node-mode">
              {status?.mode || "none"}
            </span>
            <div
              className="copy-row sub-path-row"
              id="st-node-unit-row"
              hidden={!unitPath}
            >
              <span
                className="mono-trunc path-muted"
                id="st-node-unit"
                title={unitPath || undefined}
              >
                {unitPath ? shortenHomePath(unitPath) : ""}
              </span>
              <CopyButton id="copy-node-unit" value={unitPath} />
            </div>
          </div>
        </dd>

        <dt>Binary</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="st-node-binary"
              title={binaryPath || undefined}
            >
              {binaryPath ? shortenHomePath(binaryPath) : "—"}
            </span>
            <CopyButton
              id="copy-node-binary"
              value={binaryPath}
              hidden={!binaryPath}
            />
          </div>
        </dd>

        <dt>State Dir</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="st-node-state-dir"
              title={stateDir || undefined}
            >
              {stateDir ? shortenHomePath(stateDir) : "—"}
            </span>
            <CopyButton
              id="copy-node-state-dir"
              value={stateDir}
              hidden={!stateDir}
            />
          </div>
        </dd>

        <dt>Log</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="st-node-log"
              title={logPath || undefined}
            >
              {logPath ? shortenHomePath(logPath) : "—"}
            </span>
            <CopyButton id="copy-node-log" value={logPath} hidden={!logPath} />
          </div>
        </dd>

        <dt>Notes</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="st-node-notes"
              title={notesPath || undefined}
            >
              {notesPath ? shortenHomePath(notesPath) : "—"}
            </span>
            <CopyButton
              id="copy-node-notes"
              value={notesPath}
              hidden={!notesPath}
            />
          </div>
        </dd>
      </dl>
    </section>
  );
}

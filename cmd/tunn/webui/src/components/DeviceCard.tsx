import type { DeviceStatus } from "../api";
import { shortenHomePath } from "../utils";
import { CopyButton } from "./CopyButton";

export interface DeviceCardProps {
  device: DeviceStatus | null;
  actionBusy?: boolean;
  actionError?: string;
  onStart?: () => void;
  onStop?: () => void;
}

export function DeviceCard({
  device,
  actionBusy = false,
  actionError = "",
  onStart,
  onStop,
}: DeviceCardProps) {
  let badgeLabel = "—";
  let badgeVariant = "muted";
  if (device) {
    if (device.running) {
      badgeLabel = "Running";
      badgeVariant = "ok";
    } else if (device.installed) {
      badgeLabel = "Stopped";
      badgeVariant = "warn";
    } else {
      badgeLabel = "Not running";
      badgeVariant = "muted";
    }
  }

  const webEnabled = Boolean(device?.web_enabled);
  const unitPath = device?.unit_path || "";
  const logPath = device?.log_path || "";

  return (
    <section className="card" aria-labelledby="device-heading">
      <div className="card-head">
        <h2 id="device-heading">Device</h2>
        <div className="badge-group">
          <span className={`pill pill-${badgeVariant}`} id="st-dev-badge">
            {badgeLabel}
          </span>
          {device &&
            (device.running
              ? onStop && (
                  <button
                    id="device-stop-btn"
                    type="button"
                    className="btn btn-sm"
                    disabled={actionBusy}
                    onClick={onStop}
                  >
                    Stop Device
                  </button>
                )
              : onStart && (
                  <button
                    id="device-start-btn"
                    type="button"
                    className="btn btn-sm btn-primary"
                    disabled={actionBusy}
                    onClick={onStart}
                  >
                    Start Device
                  </button>
                ))}
        </div>
      </div>
      {actionError && (
        <div
          className="alert alert-err"
          id="device-action-error"
          role="alert"
        >
          {actionError}
        </div>
      )}
      <dl className="kv kv-hero">
        <dt>Proxy</dt>
        <dd>
          <span
            className="mono-trunc"
            id="st-dev-proxy"
            title={device?.exit?.listen || undefined}
          >
            {device?.exit?.listen || "—"}
          </span>
        </dd>

        <dt>*.tunn Web</dt>
        <dd id="st-dev-web">
          {!device ? (
            "—"
          ) : (
            <span
              className={webEnabled ? "inline-status" : "inline-status is-off"}
            >
              <span
                className={webEnabled ? "mini-dot ok" : "mini-dot"}
                aria-hidden="true"
              />
              {webEnabled ? "Enabled" : "Disabled"}
            </span>
          )}
        </dd>

        <dt>Service</dt>
        <dd id="st-dev-service">
          <div className="service-cell">
            <span className="mode-badge" id="st-dev-mode">
              {device?.mode || "none"}
            </span>
            <div
              className="copy-row sub-path-row"
              id="st-dev-unit-row"
              hidden={!unitPath}
            >
              <span
                className="mono-trunc path-muted"
                id="st-dev-unit"
                title={unitPath || undefined}
              >
                {unitPath ? shortenHomePath(unitPath) : ""}
              </span>
              <CopyButton id="copy-dev-unit" value={unitPath} />
            </div>
          </div>
        </dd>

        <dt>Relay</dt>
        <dd>
          <span
            className="mono-trunc"
            id="st-dev-relay"
            title={device?.relay || undefined}
          >
            {device?.relay || "—"}
          </span>
        </dd>

        <dt>Log</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="st-dev-log"
              title={logPath || undefined}
            >
              {logPath ? shortenHomePath(logPath) : "—"}
            </span>
            <CopyButton id="copy-dev-log" value={logPath} hidden={!logPath} />
          </div>
        </dd>
      </dl>
    </section>
  );
}

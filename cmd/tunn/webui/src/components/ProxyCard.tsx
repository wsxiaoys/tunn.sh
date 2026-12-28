import { useState, type FormEvent } from "react";
import type { DeviceStatus, ExitStatus, RewriteReq } from "../api";
import {
  MAX_VISIBLE_INTERFACES,
  capitalize,
  exitStatusVariant,
  formatExitNodeOption,
} from "../utils";
import { CopyButton } from "./CopyButton";

export interface ProxyCardProps {
  device: DeviceStatus | null;
  webBusy: boolean;
  webError: string;
  rewriteBusy: boolean;
  rewriteError: string;
  exitData: ExitStatus | null;
  exitBusy: boolean;
  exitActionError: string;
  exitDraftNode: string;
  onToggleWeb: () => void;
  onUpdateRewrite: (payload: RewriteReq) => Promise<boolean>;
  onToggleExit: () => void;
  onChangeExitNode: (node: string) => void;
}

interface RewriteRow {
  origin: string;
  lastStatus: number;
  explicit: boolean;
  enabled: boolean;
}

function buildRewriteRows(
  device: DeviceStatus | null,
  rewriteDefault: boolean,
): RewriteRow[] {
  const rules =
    device && device.rewrite && typeof device.rewrite === "object"
      ? device.rewrite
      : {};
  const recents = Array.isArray(device?.recent_origins)
    ? device.recent_origins
    : [];

  const seen = new Set<string>();
  const rows: RewriteRow[] = [];

  for (const ro of recents) {
    if (!ro || !ro.origin || seen.has(ro.origin)) continue;
    seen.add(ro.origin);
    const hasOverride = Object.prototype.hasOwnProperty.call(rules, ro.origin);
    rows.push({
      origin: ro.origin,
      lastStatus: ro.last_status || 0,
      explicit: hasOverride,
      enabled: hasOverride ? Boolean(rules[ro.origin]) : rewriteDefault,
    });
  }

  const extraOrigins = Object.keys(rules)
    .filter((k) => k !== "*" && !seen.has(k))
    .sort();
  for (const origin of extraOrigins) {
    rows.push({
      origin,
      lastStatus: 0,
      explicit: true,
      enabled: Boolean(rules[origin]),
    });
  }

  return rows;
}

export function ProxyCard({
  device,
  webBusy,
  webError,
  rewriteBusy,
  rewriteError,
  exitData,
  exitBusy,
  exitActionError,
  exitDraftNode,
  onToggleWeb,
  onUpdateRewrite,
  onToggleExit,
  onChangeExitNode,
}: ProxyCardProps) {
  const [pacExpanded, setPacExpanded] = useState(false);
  const [addInput, setAddInput] = useState("");

  const deviceRunning = Boolean(device?.running);
  const webEnabled = Boolean(device?.web_enabled);
  const pacURL = device?.pac || "";

  const proxyAddr = exitData?.listen || device?.exit?.listen || "127.0.0.1:22880";
  const socksURL =
    exitData?.socks5_url ||
    device?.exit?.socks5_url ||
    `socks5h://${proxyAddr}`;
  const httpURL =
    exitData?.http_url || device?.exit?.http_url || `http://${proxyAddr}`;

  const applied = Array.isArray(device?.applied) ? device.applied : [];
  const conflicts = Array.isArray(device?.conflicts) ? device.conflicts : [];
  const visibleInterfaces = pacExpanded
    ? applied
    : applied.slice(0, MAX_VISIBLE_INTERFACES);

  const exitEnabled = Boolean(exitData?.enabled);
  const relayNodes = Array.isArray(exitData?.nodes)
    ? exitData.nodes.filter((n) => Boolean(n && n.relay && n.name))
    : [];
  const hasNodes = relayNodes.length > 0;
  const selectDisabled = !deviceRunning || !exitData || exitBusy || !hasNodes;
  const exitToggleDisabled =
    !deviceRunning || !exitData || exitBusy || (!exitEnabled && !hasNodes);

  const exitStatusLabel =
    exitData?.status === "peer-relay" ? "amp" : exitData?.status || "idle";
  const detailParts: string[] = [];
  if (exitData?.selected_node) {
    detailParts.push(exitData.selected_node);
  }
  if (exitData?.last_error) {
    detailParts.push(exitData.last_error);
  }
  const exitDetailText = detailParts.join(" · ");
  const exitErrorText = exitData?.nodes_fetch_error
    ? `Room node discovery failed: ${exitData.nodes_fetch_error}`
    : exitActionError;

  const rules =
    device && device.rewrite && typeof device.rewrite === "object"
      ? device.rewrite
      : {};
  const rewriteDefault = Boolean(rules["*"]);
  const rewriteRows = buildRewriteRows(device, rewriteDefault);

  const handleAddSubmit = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    if (!deviceRunning || rewriteBusy) return;
    const raw = addInput.trim();
    if (!raw) return;
    const ok = await onUpdateRewrite({ origin: raw, enabled: true });
    if (ok) {
      setAddInput("");
    }
  };

  return (
    <section className="card card-hero" aria-labelledby="proxy-heading">
      <div className="hero-head">
        <div className="hero-title-group">
          <div className="title-row">
            <h2 id="proxy-heading">Proxy</h2>
            <span className="code-pill">SOCKS5 / HTTP</span>
          </div>
          <p className="hint" id="proxy-hint">
            {deviceRunning ? (
              <>
                Unified local proxy on <code>{proxyAddr}</code>.{" "}
                <code>*.tunn</code> always routes to room nodes.
              </>
            ) : (
              <>
                Device subsystem is stopped. Run <code>tunn up</code> to start
                the local proxy and change proxy settings.
              </>
            )}
          </p>
        </div>
        <div className="badge-group">
          <span
            className={deviceRunning ? "pill pill-ok" : "pill pill-muted"}
            id="proxy-mode-pill"
          >
            {deviceRunning
              ? exitEnabled
                ? "*.tunn + exit"
                : "*.tunn"
              : "Stopped"}
          </span>
        </div>
      </div>

      <div className="endpoint-plates" id="proxy-kv">
        <div className="endpoint-plate">
          <span className="label">SOCKS5</span>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="kv-exit-socks5"
              title={socksURL}
            >
              {socksURL}
            </span>
            <CopyButton id="copy-exit-socks5" value={socksURL} />
          </div>
        </div>
        <div className="endpoint-plate">
          <span className="label">HTTP</span>
          <div className="copy-row">
            <span className="mono-trunc" id="kv-exit-http" title={httpURL}>
              {httpURL}
            </span>
            <CopyButton id="copy-exit-http" value={httpURL} />
          </div>
        </div>
      </div>

      <div className="divider" />

      <div className="proxy-section">
        <div className="switch-row">
          <div className="hero-title-group">
            <div className="title-row">
              <h3 id="pac-heading">*.tunn Web</h3>
              <span className="pill pill-muted">PAC</span>
            </div>
            <p className="hint">
              Open <code>*.tunn</code> URLs directly in browsers via OS PAC.
              Only routes <code>*.tunn</code> — public traffic stays DIRECT.
            </p>
          </div>
          <div className="switch-wrap">
            <button
              id="web-toggle"
              className="switch switch-sm"
              type="button"
              role="switch"
              aria-checked={webEnabled}
              aria-labelledby="pac-heading"
              disabled={!deviceRunning || webBusy}
              onClick={onToggleWeb}
            >
              <span className="switch-track">
                <span className="switch-thumb" />
              </span>
              <span className="switch-label" id="web-toggle-label">
                {webEnabled ? "ON" : "OFF"}
              </span>
            </button>
          </div>
        </div>

        <dl className="kv kv-hero" id="web-kv">
          <dt>PAC URL</dt>
          <dd>
            <div className="copy-row">
              <span
                className="mono-trunc"
                id="kv-pac"
                title={pacURL || undefined}
              >
                {pacURL || "—"}
              </span>
              <CopyButton id="copy-pac" value={pacURL} hidden={!pacURL} />
            </div>
          </dd>

          <dt>Status</dt>
          <dd id="kv-pac-state">
            {!device ? (
              <span className="pill pill-muted">Off</span>
            ) : (
              <div className="pac-block">
                {applied.length > 0 ? (
                  <>
                    <div className="pac-summary">
                      <span className="pill pill-ok">Active</span>
                      <span className="pac-count">
                        {applied.length}{" "}
                        {applied.length === 1 ? "interface" : "interfaces"}
                      </span>
                    </div>
                    <div className="chip-list">
                      {visibleInterfaces.map((iface) => (
                        <span className="chip" key={iface}>
                          {iface}
                        </span>
                      ))}
                      {applied.length > MAX_VISIBLE_INTERFACES && (
                        <button
                          type="button"
                          className="chip chip-toggle"
                          onClick={() => setPacExpanded((v) => !v)}
                        >
                          {pacExpanded
                            ? "Show less"
                            : `+${applied.length - MAX_VISIBLE_INTERFACES} more`}
                        </button>
                      )}
                    </div>
                  </>
                ) : conflicts.length > 0 ? (
                  <>
                    <div className="pac-summary">
                      <span className="pill pill-warn">Conflict</span>
                    </div>
                    <div className="conflict-list">
                      {conflicts.map((c, idx) => (
                        <div
                          className="conflict-item"
                          key={`${c.target || "system"}-${idx}`}
                        >
                          <span className="conflict-target">
                            {c.target || "system"}
                          </span>
                          {c.detail ? `: ${c.detail}` : ""}
                        </div>
                      ))}
                    </div>
                  </>
                ) : device.unsupported ? (
                  <div className="pac-summary">
                    <span className="pill pill-warn">Manual</span>
                    <span className="pac-reason">
                      {device.unsupported_reason ||
                        "Automatic system PAC is unavailable"}
                    </span>
                  </div>
                ) : (
                  <div className="pac-summary">
                    <span className="pill pill-muted">
                      {device.pac_state && device.pac_state !== "off"
                        ? capitalize(device.pac_state)
                        : "Off"}
                    </span>
                  </div>
                )}
              </div>
            )}
          </dd>
        </dl>

        <div
          id="web-error"
          className="alert alert-err"
          role="alert"
          hidden={!webError}
        >
          {webError}
        </div>
      </div>

      <div className="divider" />

      <div className="proxy-section">
        <div className="switch-row">
          <div className="hero-title-group">
            <div className="title-row">
              <h3 id="exit-heading">Exit Node</h3>
              <span className="pill pill-muted">Public</span>
            </div>
            <p className="hint">
              Route public traffic sent to <code>{proxyAddr}</code> through a
              room node. Does not modify OS system proxy.
            </p>
          </div>
          <div className="switch-wrap">
            <button
              id="exit-toggle"
              className="switch switch-sm"
              type="button"
              role="switch"
              aria-checked={exitEnabled}
              aria-labelledby="exit-heading"
              disabled={exitToggleDisabled}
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

        <dl className="kv kv-hero" id="exit-kv">
          <dt>Node</dt>
          <dd>
            <div className="exit-select-row">
              <select
                id="exit-node-select"
                className="select-input"
                aria-label="Exit node"
                disabled={selectDisabled}
                value={hasNodes ? exitDraftNode : ""}
                onChange={(ev) => onChangeExitNode(ev.target.value)}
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
                className={`pill pill-${exitStatusVariant(exitStatusLabel)}`}
                id="exit-status-pill"
              >
                {exitStatusLabel}
              </span>
              <span
                className="exit-status-detail"
                id="exit-status-detail"
                title={exitDetailText || undefined}
              >
                {exitDetailText}
              </span>
            </div>
          </dd>
        </dl>

        <div
          id="exit-error"
          className="alert alert-err"
          role="alert"
          hidden={!exitErrorText}
        >
          {exitErrorText}
        </div>
      </div>

      <div className="divider" />

      <div className="rewrite-section">
        <div className="switch-row">
          <div className="hero-title-group">
            <div className="title-row">
              <h3 id="rewrite-heading">Rewrite Host to localhost</h3>
              <span className="pill pill-muted">HTTP</span>
            </div>
            <p className="hint">
              HTTP only — helps Vite &amp; local dev servers accept{" "}
              <code>.tunn</code> URLs.
            </p>
          </div>
          <div className="switch-wrap">
            <button
              id="rewrite-default-toggle"
              className="switch switch-sm"
              type="button"
              role="switch"
              aria-checked={rewriteDefault}
              aria-labelledby="rewrite-heading"
              disabled={!deviceRunning || rewriteBusy}
              onClick={() => void onUpdateRewrite({ default: !rewriteDefault })}
            >
              <span className="switch-track">
                <span className="switch-thumb" />
              </span>
              <span className="switch-label" id="rewrite-default-label">
                {rewriteDefault ? "ON" : "OFF"}
              </span>
            </button>
          </div>
        </div>

        <div
          id="rewrite-list"
          className="rewrite-list"
          hidden={rewriteRows.length === 0}
        >
          {rewriteRows.map((row) => {
            const hasStatusPill =
              row.lastStatus === 400 ||
              row.lastStatus === 403 ||
              row.lastStatus === 421;
            const hasMeta = hasStatusPill || row.explicit;
            return (
              <div className="rewrite-row" key={row.origin}>
                <span className="rewrite-origin" title={row.origin}>
                  {row.origin}
                </span>
                {hasMeta && (
                  <div className="rewrite-row-tags">
                    {hasStatusPill && (
                      <span className="pill pill-warn">
                        HTTP {row.lastStatus}
                      </span>
                    )}
                    {row.explicit && (
                      <span className="mode-badge">override</span>
                    )}
                  </div>
                )}
                {row.explicit && (
                  <button
                    type="button"
                    className="btn btn-sm rewrite-reset-btn"
                    disabled={!deviceRunning || rewriteBusy}
                    onClick={() =>
                      void onUpdateRewrite({ origin: row.origin, remove: true })
                    }
                  >
                    Reset
                  </button>
                )}
                <button
                  type="button"
                  className="switch switch-sm rewrite-switch"
                  role="switch"
                  aria-checked={row.enabled}
                  aria-label={`Rewrite Host for ${row.origin}`}
                  disabled={!deviceRunning || rewriteBusy}
                  onClick={() =>
                    void onUpdateRewrite({
                      origin: row.origin,
                      enabled: !row.enabled,
                    })
                  }
                >
                  <span className="switch-track">
                    <span className="switch-thumb" />
                  </span>
                  <span className="switch-label">
                    {row.enabled ? "ON" : "OFF"}
                  </span>
                </button>
              </div>
            );
          })}
        </div>

        <form
          id="rewrite-add-form"
          className="rewrite-add-form"
          autoComplete="off"
          onSubmit={(ev) => void handleAddSubmit(ev)}
        >
          <input
            id="rewrite-add-input"
            className="text-input mono"
            type="text"
            placeholder="node.tunn:5173"
            aria-label="Add origin override (node.tunn:port)"
            disabled={!deviceRunning || rewriteBusy}
            value={addInput}
            onChange={(ev) => setAddInput(ev.target.value)}
          />
          <button
            id="rewrite-add-btn"
            className="btn"
            type="submit"
            disabled={!deviceRunning || rewriteBusy}
          >
            Add
          </button>
        </form>
        <div
          id="rewrite-error"
          className="alert alert-err"
          role="alert"
          hidden={!rewriteError}
        >
          {rewriteError}
        </div>
      </div>
    </section>
  );
}

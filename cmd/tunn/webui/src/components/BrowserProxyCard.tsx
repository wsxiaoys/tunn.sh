import { useState, type FormEvent } from "react";
import type { DeviceStatus, RewriteReq } from "../api";
import { MAX_VISIBLE_INTERFACES, capitalize } from "../utils";
import { CopyButton } from "./CopyButton";

export interface BrowserProxyCardProps {
  device: DeviceStatus | null;
  webBusy: boolean;
  webError: string;
  rewriteBusy: boolean;
  rewriteError: string;
  onToggleWeb: () => void;
  onUpdateRewrite: (payload: RewriteReq) => Promise<boolean>;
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

export function BrowserProxyCard({
  device,
  webBusy,
  webError,
  rewriteBusy,
  rewriteError,
  onToggleWeb,
  onUpdateRewrite,
}: BrowserProxyCardProps) {
  const [pacExpanded, setPacExpanded] = useState(false);
  const [addInput, setAddInput] = useState("");

  const hasStatus = device !== null;
  const webEnabled = Boolean(device?.web_enabled);
  const proxyURL = device?.listen ? `http://${device.listen}` : "";
  const pacURL = device?.pac || "";

  const applied = Array.isArray(device?.applied) ? device.applied : [];
  const conflicts = Array.isArray(device?.conflicts) ? device.conflicts : [];
  const visibleInterfaces = pacExpanded
    ? applied
    : applied.slice(0, MAX_VISIBLE_INTERFACES);

  const rules =
    device && device.rewrite && typeof device.rewrite === "object"
      ? device.rewrite
      : {};
  const rewriteDefault = Boolean(rules["*"]);
  const rewriteRows = buildRewriteRows(device, rewriteDefault);

  let rulesReason = "System proxy slot is managed by another tool.";
  if (device?.rules) {
    if (conflicts.length > 0) {
      rulesReason =
        "Another proxy manager owns the system slot. Add these rules:";
    } else {
      rulesReason =
        device.unsupported_reason ||
        "Automatic system PAC is unavailable here. Add these rules:";
    }
  }

  const handleAddSubmit = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    if (rewriteBusy) return;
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
            <h2 id="proxy-heading">Browser Proxy</h2>
            <span className="code-pill">*.tunn</span>
          </div>
          <p className="hint">
            Route <code>http(s)://&lt;node&gt;.tunn:&lt;port&gt;</code> in your
            browser without a VPN or root.
          </p>
        </div>
        <div className="switch-wrap">
          <button
            id="web-toggle"
            className="switch"
            type="button"
            role="switch"
            aria-checked={webEnabled}
            aria-labelledby="proxy-heading"
            disabled={!hasStatus || webBusy}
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

      <div className="divider" />

      <dl className="kv kv-hero" id="web-kv">
        <dt>Proxy</dt>
        <dd>
          <div className="copy-row">
            <span
              className="mono-trunc"
              id="kv-listen"
              title={proxyURL || undefined}
            >
              {proxyURL || "—"}
            </span>
            <CopyButton
              id="copy-listen"
              value={proxyURL}
              hidden={!proxyURL}
            />
          </div>
        </dd>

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

        <dt>System PAC</dt>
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

      <div id="rules-box" className="rules-box" hidden={!device?.rules}>
        <div className="rules-head">
          <span id="rules-reason">{rulesReason}</span>
          <CopyButton
            id="copy-rules"
            className="btn btn-sm"
            value={device?.rules || ""}
            label="Copy rules"
          />
        </div>
        <pre id="rules-pre">{device?.rules || ""}</pre>
      </div>

      <div className="divider" />

      <div className="rewrite-section">
        <div className="rewrite-head">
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
              disabled={!hasStatus || rewriteBusy}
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
          {rewriteRows.map((row) => (
            <div className="rewrite-row" key={row.origin}>
              <div className="rewrite-row-info">
                <span className="rewrite-origin" title={row.origin}>
                  {row.origin}
                </span>
                {(row.lastStatus === 400 ||
                  row.lastStatus === 403 ||
                  row.lastStatus === 421) && (
                  <span className="pill pill-warn">HTTP {row.lastStatus}</span>
                )}
                {row.explicit && <span className="mode-badge">override</span>}
              </div>
              <div className="rewrite-row-actions">
                {row.explicit && (
                  <button
                    type="button"
                    className="btn btn-sm"
                    disabled={rewriteBusy}
                    onClick={() =>
                      void onUpdateRewrite({ origin: row.origin, remove: true })
                    }
                  >
                    Reset
                  </button>
                )}
                <button
                  type="button"
                  className="switch switch-sm"
                  role="switch"
                  aria-checked={row.enabled}
                  aria-label={`Rewrite Host for ${row.origin}`}
                  disabled={rewriteBusy}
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
            </div>
          ))}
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
            value={addInput}
            onChange={(ev) => setAddInput(ev.target.value)}
          />
          <button
            id="rewrite-add-btn"
            className="btn"
            type="submit"
            disabled={rewriteBusy}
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

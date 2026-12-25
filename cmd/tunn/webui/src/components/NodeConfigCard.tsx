import { useEffect, useState, type FormEvent } from "react";
import type { NodeConfig, NodeConfigUpdateReq } from "../api";

export interface NodeConfigCardProps {
  config: NodeConfig | null;
  busy: boolean;
  error: string;
  saved: boolean;
  onUpdate: (payload: NodeConfigUpdateReq) => Promise<boolean>;
}

interface ToggleSpec {
  key: keyof Pick<
    NodeConfig,
    "peer_relay" | "mdns" | "ssh_config" | "skill" | "auto_update" | "ssh_443"
  >;
  id: string;
  label: string;
  hint: string;
}

const NODE_TOGGLES: ToggleSpec[] = [
  {
    key: "peer_relay",
    id: "cfg-peer-relay",
    label: "Peer Relay",
    hint: "Serve as an in-room peer relay when reachable.",
  },
  {
    key: "mdns",
    id: "cfg-mdns",
    label: "mDNS",
    hint: "Advertise and discover LAN peers over mDNS.",
  },
  {
    key: "ssh_config",
    id: "cfg-ssh-config",
    label: "SSH Config",
    hint: "Manage Host *.tunn in ~/.ssh/config.",
  },
  {
    key: "skill",
    id: "cfg-skill",
    label: "Agent Skill",
    hint: "Install coding agent skill (~/.agents/skills/tunn).",
  },
  {
    key: "auto_update",
    id: "cfg-auto-update",
    label: "Auto Update",
    hint: "Automatically update the tunn binary.",
  },
  {
    key: "ssh_443",
    id: "cfg-ssh-443",
    label: "SSH over 443",
    hint: "Always connect to relay over TCP port 443.",
  },
];

export function NodeConfigCard({
  config,
  busy,
  error,
  saved,
  onUpdate,
}: NodeConfigCardProps) {
  const [portDraft, setPortDraft] = useState<string>(
    config ? String(config.direct_port ?? 0) : "0",
  );

  useEffect(() => {
    if (config) {
      setPortDraft(String(config.direct_port ?? 0));
    }
  }, [config?.direct_port]);

  const shellOptions = config?.shell_options ?? [];
  const currentShell = config?.shell ?? "";
  const hasCustomShell =
    currentShell !== "" &&
    !shellOptions.some((opt) => opt.value === currentShell);

  const parsedPort = Number.parseInt(portDraft.trim(), 10);
  const portValid =
    /^\d+$/.test(portDraft.trim()) &&
    Number.isInteger(parsedPort) &&
    parsedPort >= 0 &&
    parsedPort <= 65535;
  const portDirty = config !== null && portValid && parsedPort !== config.direct_port;

  const handlePortSubmit = async (ev: FormEvent<HTMLFormElement>) => {
    ev.preventDefault();
    if (!config || busy || !portValid) return;
    await onUpdate({ direct_port: parsedPort });
  };

  return (
    <section className="card" aria-labelledby="node-config-heading">
      <div className="card-head">
        <h2 id="node-config-heading">Node Settings</h2>
        <div className="badge-group">
          {busy ? (
            <span className="pill pill-muted" id="node-config-status">
              Saving…
            </span>
          ) : saved && !error ? (
            <span className="pill pill-ok" id="node-config-status">
              Saved
            </span>
          ) : null}
        </div>
      </div>

      {!config ? (
        <p className="hint" id="node-config-loading">
          Loading node configuration…
        </p>
      ) : (
        <>
          <dl className="kv kv-hero">
            <dt>
              <label htmlFor="node-shell-select">Shell</label>
            </dt>
            <dd>
              <select
                id="node-shell-select"
                className="select-input"
                aria-label="Node shell"
                disabled={busy}
                value={currentShell}
                onChange={(ev) => void onUpdate({ shell: ev.target.value })}
              >
                {hasCustomShell && (
                  <option value={currentShell}>{currentShell} (custom)</option>
                )}
                {shellOptions.map((opt) => (
                  <option
                    key={opt.value || "__login__"}
                    value={opt.value}
                    disabled={!opt.installed && opt.value !== currentShell}
                  >
                    {opt.installed ? opt.label : `${opt.label} (not installed)`}
                  </option>
                ))}
              </select>
            </dd>

            <dt>
              <label htmlFor="node-direct-port-input">Direct Port</label>
            </dt>
            <dd>
              <form
                id="node-direct-port-form"
                className="rewrite-add-form"
                onSubmit={(ev) => void handlePortSubmit(ev)}
              >
                <input
                  id="node-direct-port-input"
                  className="text-input mono"
                  type="number"
                  min={0}
                  max={65535}
                  step={1}
                  aria-label="Direct UDP port"
                  disabled={busy}
                  value={portDraft}
                  onChange={(ev) => setPortDraft(ev.target.value)}
                />
                <button
                  id="node-direct-port-apply"
                  className="btn"
                  type="submit"
                  disabled={busy || !portDirty}
                >
                  Apply
                </button>
              </form>
              <p className="hint">0 = random ephemeral UDP port (1–65535 fixed).</p>
            </dd>
          </dl>

          <div className="divider" />

          <div className="node-config-toggles">
            {NODE_TOGGLES.map((item) => {
              const checked = Boolean(config[item.key]);
              return (
                <div className="config-toggle-row" key={item.key}>
                  <div className="config-toggle-copy">
                    <span className="config-toggle-title" id={`${item.id}-label`}>
                      {item.label}
                    </span>
                    <span className="config-toggle-hint">{item.hint}</span>
                  </div>
                  <div className="switch-wrap">
                    <button
                      id={item.id}
                      className="switch switch-sm"
                      type="button"
                      role="switch"
                      aria-checked={checked}
                      aria-labelledby={`${item.id}-label`}
                      disabled={busy}
                      onClick={() => void onUpdate({ [item.key]: !checked })}
                    >
                      <span className="switch-track">
                        <span className="switch-thumb" />
                      </span>
                      <span className="switch-label">
                        {checked ? "ON" : "OFF"}
                      </span>
                    </button>
                  </div>
                </div>
              );
            })}
          </div>
        </>
      )}

      <div
        id="node-config-error"
        className="alert alert-err"
        role="alert"
        hidden={!error}
      >
        {error}
      </div>
    </section>
  );
}

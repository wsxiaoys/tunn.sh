import type { KeyboardEvent } from "react";
import type { ConnectionState } from "../store";
import type { ThemePref } from "../theme";
import { StatusLamp } from "./StatusLamp";

export type PanelTab = "topology" | "device" | "node";

export interface TopbarProps {
  connection: ConnectionState;
  listen?: string;
  activeTab: PanelTab;
  showDeviceTab: boolean;
  showNodeTab: boolean;
  deviceDotClass: string;
  nodeDotClass: string;
  themePref: ThemePref;
  onSelectTab: (tab: PanelTab) => void;
  onTabKeyDown: (e: KeyboardEvent<HTMLButtonElement>) => void;
  onChangeTheme: (pref: ThemePref) => void;
  onRefresh: () => void;
}

export function Topbar({
  connection,
  listen,
  activeTab,
  showDeviceTab,
  showNodeTab,
  deviceDotClass,
  nodeDotClass,
  themePref,
  onSelectTab,
  onTabKeyDown,
  onChangeTheme,
  onRefresh,
}: TopbarProps) {
  let endpointText = "connecting…";
  let endpointTitle = "Local panel endpoint";
  let endpointClass = "endpoint-tag";

  if (connection === "ok") {
    endpointText = listen || "local";
    endpointTitle = listen ? `http://${listen}` : "Local panel";
  } else if (connection === "error") {
    endpointText = "disconnected";
    endpointClass = "endpoint-tag is-disconnected";
    if (listen) {
      endpointTitle = `http://${listen}`;
    }
  }

  const lampVariant =
    connection === "ok" ? "ok" : connection === "error" ? "err" : "muted";
  const lampLabel =
    connection === "ok"
      ? "Connected"
      : connection === "error"
        ? "Offline"
        : "Connecting";

  const nextTheme: ThemePref =
    themePref === "system" ? "light" : themePref === "light" ? "dark" : "system";
  const themeLabel =
    themePref === "system"
      ? "Theme: System (switch to Light)"
      : themePref === "light"
        ? "Theme: Light (switch to Dark)"
        : "Theme: Dark (switch to System)";

  return (
    <header className="topbar">
      <div className="topbar-inner">
        <div className="topbar-brand">
          <span className="brand-mark" aria-hidden="true">
            <svg width="14" height="14" viewBox="0 0 16 16" fill="none">
              <path
                d="M2.5 5.5L8 2.5L13.5 5.5V10.5L8 13.5L2.5 10.5V5.5Z"
                stroke="currentColor"
                strokeWidth="1.8"
              />
              <circle cx="8" cy="8" r="2" fill="currentColor" />
            </svg>
          </span>
          <h1>tunn.sh</h1>
          <span className={endpointClass} id="listen-meta" title={endpointTitle}>
            {endpointText}
          </span>
        </div>

        <div className="tab-bar" role="tablist" aria-label="Panel sections">
          <button
            id="tab-topology"
            type="button"
            role="tab"
            className="tab-btn"
            aria-selected={activeTab === "topology"}
            aria-controls="panel-topology"
            tabIndex={activeTab === "topology" ? 0 : -1}
            onClick={() => onSelectTab("topology")}
            onKeyDown={onTabKeyDown}
          >
            Topology
          </button>
          {showDeviceTab && (
            <button
              id="tab-device"
              type="button"
              role="tab"
              className="tab-btn"
              aria-selected={activeTab === "device"}
              aria-controls="panel-device"
              tabIndex={activeTab === "device" ? 0 : -1}
              onClick={() => onSelectTab("device")}
              onKeyDown={onTabKeyDown}
            >
              <span
                className={deviceDotClass}
                id="tab-device-dot"
                aria-hidden="true"
              />
              Device
            </button>
          )}
          {showNodeTab && (
            <button
              id="tab-node"
              type="button"
              role="tab"
              className="tab-btn"
              aria-selected={activeTab === "node"}
              aria-controls="panel-node"
              tabIndex={activeTab === "node" ? 0 : -1}
              onClick={() => onSelectTab("node")}
              onKeyDown={onTabKeyDown}
            >
              <span
                className={nodeDotClass}
                id="tab-node-dot"
                aria-hidden="true"
              />
              Node
            </button>
          )}
        </div>

        <div className="topbar-right">
          <StatusLamp
            id="conn-status"
            variant={lampVariant}
            label={lampLabel}
            title={endpointTitle}
          />
          <div className="seg-group" role="group" aria-label="Theme">
            <button
              type="button"
              className="seg-btn"
              aria-pressed={themePref === "system"}
              onClick={() => onChangeTheme("system")}
            >
              SYS
            </button>
            <button
              type="button"
              className="seg-btn"
              aria-pressed={themePref === "light"}
              onClick={() => onChangeTheme("light")}
            >
              LIGHT
            </button>
            <button
              type="button"
              className="seg-btn"
              aria-pressed={themePref === "dark"}
              onClick={() => onChangeTheme("dark")}
            >
              DARK
            </button>
          </div>
          <button
            id="theme-cycle"
            className="btn btn-topbar theme-cycle-btn"
            type="button"
            title={themeLabel}
            aria-label={themeLabel}
            onClick={() => onChangeTheme(nextTheme)}
          >
            {themePref === "light" ? (
              <svg
                className="icon"
                viewBox="0 0 16 16"
                width="13"
                height="13"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.6"
                strokeLinecap="round"
                aria-hidden="true"
              >
                <circle cx="8" cy="8" r="3" />
                <path d="M8 1.75v1.5M8 12.75v1.5M1.75 8h1.5M12.75 8h1.5M3.6 3.6l1.05 1.05M11.35 11.35l1.05 1.05M12.4 3.6l-1.05 1.05M4.65 11.35L3.6 12.4" />
              </svg>
            ) : themePref === "dark" ? (
              <svg
                className="icon"
                viewBox="0 0 16 16"
                width="13"
                height="13"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.6"
                strokeLinecap="round"
                strokeLinejoin="round"
                aria-hidden="true"
              >
                <path d="M13 9.75A5.25 5.25 0 0 1 6.25 3a5.25 5.25 0 1 0 6.75 6.75Z" />
              </svg>
            ) : (
              <svg
                className="icon"
                viewBox="0 0 16 16"
                width="13"
                height="13"
                fill="none"
                stroke="currentColor"
                strokeWidth="1.6"
                aria-hidden="true"
              >
                <circle cx="8" cy="8" r="5.25" />
                <path d="M8 2.75v10.5a5.25 5.25 0 0 0 0-10.5Z" fill="currentColor" />
              </svg>
            )}
          </button>
          <button
            id="refresh-status"
            className="btn btn-topbar"
            type="button"
            title="Refresh status"
            onClick={onRefresh}
          >
            <svg
              className="icon"
              viewBox="0 0 16 16"
              width="13"
              height="13"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.7"
              strokeLinecap="round"
              strokeLinejoin="round"
              aria-hidden="true"
            >
              <path d="M13.5 8a5.5 5.5 0 1 1-1.35-3.62" />
              <path d="M13.5 2.75v2.75h-2.75" />
            </svg>
            <span>Refresh</span>
          </button>
        </div>
      </div>
    </header>
  );
}

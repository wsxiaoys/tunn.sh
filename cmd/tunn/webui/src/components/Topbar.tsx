import type { KeyboardEvent } from "react";
import type { ConnectionState } from "../store";

export type PanelTab = "device" | "node";

export interface TopbarProps {
  connection: ConnectionState;
  listen?: string;
  activeTab: PanelTab;
  nodeDotClass: string;
  onSelectTab: (tab: PanelTab) => void;
  onTabKeyDown: (e: KeyboardEvent<HTMLButtonElement>) => void;
  onRefresh: () => void;
}

export function Topbar({
  connection,
  listen,
  activeTab,
  nodeDotClass,
  onSelectTab,
  onTabKeyDown,
  onRefresh,
}: TopbarProps) {
  const dotClass =
    connection === "ok"
      ? "dot ok"
      : connection === "error"
        ? "dot err"
        : "dot";

  let endpointText = "connecting…";
  let endpointTitle = "Local panel endpoint";
  let endpointClass = "endpoint-pill";

  if (connection === "ok") {
    endpointText = listen || "local";
    endpointTitle = listen ? `http://${listen}` : "Local panel";
  } else if (connection === "error") {
    endpointText = "disconnected";
    endpointClass = "endpoint-pill is-disconnected";
    if (listen) {
      endpointTitle = `http://${listen}`;
    }
  }

  return (
    <header className="topbar">
      <div className="topbar-inner">
        <div className="brand">
          <span className={dotClass} id="conn-dot" aria-hidden="true" />
          <h1>tunn.sh</h1>
          <span className="sep" aria-hidden="true">
            /
          </span>
          <div className="tab-bar" role="tablist" aria-label="Panel sections">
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
              Device
            </button>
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
          </div>
        </div>
        <div className="topbar-right">
          <span
            className={endpointClass}
            id="listen-meta"
            title={endpointTitle}
          >
            {endpointText}
          </span>
          <button
            id="refresh-status"
            className="btn btn-icon"
            type="button"
            title="Refresh status"
            onClick={onRefresh}
          >
            <svg
              className="icon"
              viewBox="0 0 16 16"
              width="14"
              height="14"
              fill="none"
              stroke="currentColor"
              strokeWidth="1.6"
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

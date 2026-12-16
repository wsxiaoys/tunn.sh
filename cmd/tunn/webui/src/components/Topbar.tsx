import type { ConnectionState } from "../store";

export interface TopbarProps {
  connection: ConnectionState;
  listen?: string;
  onRefresh: () => void;
}

export function Topbar({ connection, listen, onRefresh }: TopbarProps) {
  const dotClass =
    connection === "ok"
      ? "dot ok"
      : connection === "error"
        ? "dot err"
        : "dot";

  let endpointText = "connecting…";
  let endpointTitle = "Local device panel endpoint";
  let endpointClass = "endpoint-pill";

  if (connection === "ok") {
    endpointText = listen || "local";
    endpointTitle = listen ? `http://${listen}` : "Local device panel";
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
          <span className="subtitle">device panel</span>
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

import type { ExtensionStatus } from "../api";
import { extensionOpenUrl } from "../utils";

export interface NodeExtensionsCardProps {
  extensions?: Record<string, ExtensionStatus> | null;
}

export function NodeExtensionsCard({ extensions }: NodeExtensionsCardProps) {
  const names =
    extensions && typeof extensions === "object"
      ? Object.keys(extensions).sort()
      : [];

  return (
    <section
      className="card"
      id="node-extensions-card"
      aria-labelledby="node-extensions-heading"
    >
      <div className="card-head">
        <h2 id="node-extensions-heading">Extensions</h2>
        <div className="badge-group">
          <span
            className={`pill pill-${names.length > 0 ? "ok" : "muted"}`}
            id="st-node-ext-count"
          >
            {names.length > 0 ? `${names.length} online` : "None"}
          </span>
        </div>
      </div>

      {names.length === 0 ? (
        <p className="ext-empty" id="st-node-ext-empty">
          No extensions connected
        </p>
      ) : (
        <div className="ext-list" id="st-node-ext-list">
          {names.map((name) => {
            const entry = extensions?.[name];
            const transport =
              typeof entry?.transport === "string" ? entry.transport.trim() : "";
            const openUrl = extensionOpenUrl(entry?.meta);
            return (
              <div className="ext-row" key={name} data-ext-name={name}>
                <span className="ext-name" title={name}>
                  {name}
                </span>
                <div className="ext-row-tags">
                  <span className="pill pill-ok">Online</span>
                  {transport && (
                    <span className="transport-tag">{transport}</span>
                  )}
                </div>
                {openUrl && (
                  <a
                    className="btn btn-sm ext-open-link"
                    href={openUrl}
                    target="_blank"
                    rel="noopener noreferrer"
                    aria-label={`Open ${name}`}
                    title={openUrl}
                  >
                    Open ↗
                  </a>
                )}
              </div>
            );
          })}
        </div>
      )}
    </section>
  );
}

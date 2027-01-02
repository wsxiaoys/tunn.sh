import { useLayoutEffect, useRef } from "react";
import type { NodeLogSource } from "../api";
import type { StreamState } from "../store";
import { CopyButton } from "./CopyButton";

export interface LogSourceOption {
  value: NodeLogSource;
  label: string;
  offline?: boolean;
}

export interface LogsCardProps {
  title?: string;
  lines: string[];
  streamState: StreamState;
  autoScroll: boolean;
  sourceOptions?: LogSourceOption[];
  selectedSource?: NodeLogSource;
  onSelectSource?: (source: NodeLogSource) => void;
  onToggleAutoScroll: () => void;
  onClear: () => void;
}

function streamLabel(state: StreamState): string {
  switch (state) {
    case "live":
      return "live";
    case "reconnecting":
      return "reconnecting\u2026";
    default:
      return "connecting\u2026";
  }
}

export function LogsCard({
  title = "Live Logs",
  lines,
  streamState,
  autoScroll,
  sourceOptions,
  selectedSource,
  onSelectSource,
  onToggleAutoScroll,
  onClear,
}: LogsCardProps) {
  const preRef = useRef<HTMLPreElement | null>(null);
  const logText = lines.length > 0 ? `${lines.join("\n")}\n` : "";
  const showSourceSelector =
    Boolean(onSelectSource) &&
    Array.isArray(sourceOptions) &&
    sourceOptions.length > 1;

  useLayoutEffect(() => {
    if (autoScroll && preRef.current) {
      preRef.current.scrollTop = preRef.current.scrollHeight;
    }
  }, [lines, autoScroll]);

  return (
    <section
      className="card logs-card-stretch"
      aria-labelledby="logs-heading"
    >
      <div className="card-head logs-head">
        <div className="title-row">
          <h2 id="logs-heading">{title}</h2>
          <span
            className="stream-badge"
            id="log-stream-state"
            data-state={streamState}
          >
            <span className="stream-dot" aria-hidden="true" />
            <span id="log-stream-text">{streamLabel(streamState)}</span>
          </span>
        </div>
        <div className="actions">
          <button
            id="log-autoscroll"
            className="btn btn-sm btn-toggle"
            type="button"
            aria-pressed={autoScroll}
            onClick={onToggleAutoScroll}
          >
            Auto-scroll
          </button>
          <CopyButton
            id="log-copy"
            className="btn btn-sm"
            value={logText}
            label="Copy"
          />
          <button
            id="log-clear"
            className="btn btn-sm"
            type="button"
            onClick={onClear}
          >
            Clear
          </button>
        </div>
      </div>
      {showSourceSelector && sourceOptions && onSelectSource && (
        <div className="log-source-bar" id="log-source-bar">
          <span className="label">Source</span>
          <div
            className="log-source-pills"
            role="group"
            aria-label="Node log source"
          >
            {sourceOptions.map((opt) => (
              <button
                key={opt.value}
                type="button"
                className="log-source-btn"
                data-source={opt.value}
                data-offline={opt.offline ? "true" : undefined}
                aria-pressed={selectedSource === opt.value}
                onClick={() => onSelectSource(opt.value)}
              >
                {opt.label}
              </button>
            ))}
          </div>
        </div>
      )}
      <pre ref={preRef} id="log-output" className="logs" aria-live="off">
        {logText}
      </pre>
    </section>
  );
}

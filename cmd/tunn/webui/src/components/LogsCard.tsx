import { useLayoutEffect, useRef } from "react";
import type { StreamState } from "../store";
import { CopyButton } from "./CopyButton";

export interface LogsCardProps {
  title?: string;
  lines: string[];
  streamState: StreamState;
  autoScroll: boolean;
  onToggleAutoScroll: () => void;
  onClear: () => void;
}

function streamLabel(state: StreamState): string {
  switch (state) {
    case "live":
      return "live";
    case "reconnecting":
      return "reconnecting…";
    default:
      return "connecting…";
  }
}

export function LogsCard({
  title = "Live Logs",
  lines,
  streamState,
  autoScroll,
  onToggleAutoScroll,
  onClear,
}: LogsCardProps) {
  const preRef = useRef<HTMLPreElement | null>(null);
  const logText = lines.length > 0 ? `${lines.join("\n")}\n` : "";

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
      <pre ref={preRef} id="log-output" className="logs" aria-live="off">
        {logText}
      </pre>
    </section>
  );
}

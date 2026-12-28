import type { RewritePrompt } from "../api";

export interface RewritePromptBannerProps {
  active: RewritePrompt | null;
  busy: boolean;
  error: string;
  onChoose: (enabled: boolean) => void;
  onDismiss: () => void;
}

export function RewritePromptBanner({
  active,
  busy,
  error,
  onChoose,
  onDismiss,
}: RewritePromptBannerProps) {
  return (
    <section
      id="rewrite-prompt"
      className="card prompt-banner"
      role="region"
      aria-labelledby="prompt-title"
      hidden={!active}
    >
      <div className="prompt-stripe tx-hatch" aria-hidden="true" />
      <div className="prompt-body">
        <div className="prompt-head">
          <div className="prompt-title-group">
            <div className="title-row">
              <span className="pill pill-warn" id="prompt-status">
                HTTP {active?.status || 403}
              </span>
              <h2 id="prompt-title">
                <code id="prompt-origin">{active?.origin ?? ""}</code> rejected
                the <code>Host</code> header
              </h2>
            </div>
            <p
              className="prompt-snippet"
              id="prompt-snippet"
              hidden={!active?.snippet}
            >
              {active?.snippet ?? ""}
            </p>
          </div>
          <button
            id="prompt-dismiss"
            className="btn btn-sm"
            type="button"
            aria-label="Dismiss"
            onClick={onDismiss}
          >
            Dismiss
          </button>
        </div>
        <div className="prompt-actions">
          <button
            id="prompt-enable"
            className="btn btn-primary"
            type="button"
            disabled={busy}
            onClick={() => onChoose(true)}
          >
            Enable Rewrite Host &amp; Return
          </button>
          <button
            id="prompt-keep"
            className="btn"
            type="button"
            disabled={busy}
            onClick={() => onChoose(false)}
          >
            Keep Original Host
          </button>
        </div>
        <div
          id="prompt-error"
          className="alert alert-err"
          role="alert"
          hidden={!error}
        >
          {error}
        </div>
      </div>
    </section>
  );
}

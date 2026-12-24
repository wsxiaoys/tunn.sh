import type { PillVariant } from "../utils";

export interface StatusLampProps {
  id?: string;
  variant: PillVariant;
  label: string;
  compact?: boolean;
  title?: string;
}

function LampGlyph({ variant }: { variant: PillVariant }) {
  switch (variant) {
    case "ok":
    case "info":
      return (
        <svg width="9" height="9" viewBox="0 0 10 10" aria-hidden="true">
          <circle cx="5" cy="5" r="4" fill="currentColor" />
        </svg>
      );
    case "warn":
      return (
        <svg width="10" height="9" viewBox="0 0 10 9" aria-hidden="true">
          <polygon points="5,0.5 9.5,8.5 0.5,8.5" fill="currentColor" />
        </svg>
      );
    case "err":
    case "signal":
      return (
        <svg width="10" height="10" viewBox="0 0 10 10" aria-hidden="true">
          <polygon points="5,0.5 9.5,5 5,9.5 0.5,5" fill="currentColor" />
        </svg>
      );
    default:
      return (
        <svg width="9" height="9" viewBox="0 0 10 10" aria-hidden="true">
          <rect x="1.5" y="1.5" width="7" height="7" fill="currentColor" />
        </svg>
      );
  }
}

export function StatusLamp({
  id,
  variant,
  label,
  compact = false,
  title,
}: StatusLampProps) {
  return (
    <span
      id={id}
      className={compact ? "status-lamp is-compact" : "status-lamp"}
      data-variant={variant}
      title={title}
    >
      <LampGlyph variant={variant} />
      <span>{label}</span>
    </span>
  );
}

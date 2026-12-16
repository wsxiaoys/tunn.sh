import { useCallback, useEffect, useRef, useState } from "react";
import { COPY_FEEDBACK_MS } from "../utils";

async function writeClipboard(text: string): Promise<void> {
  if (navigator.clipboard && navigator.clipboard.writeText) {
    await navigator.clipboard.writeText(text);
    return;
  }
  throw new Error("clipboard unavailable");
}

export function useCopyFeedback(defaultLabel = "Copy") {
  const [label, setLabel] = useState(defaultLabel);
  const [isCopied, setIsCopied] = useState(false);
  const timerRef = useRef<number | null>(null);

  useEffect(() => {
    setLabel(defaultLabel);
  }, [defaultLabel]);

  useEffect(() => {
    return () => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
    };
  }, []);

  const flash = useCallback(
    (tempLabel: string) => {
      if (timerRef.current !== null) {
        window.clearTimeout(timerRef.current);
      }
      setLabel(tempLabel);
      setIsCopied(true);
      timerRef.current = window.setTimeout(() => {
        setLabel(defaultLabel);
        setIsCopied(false);
        timerRef.current = null;
      }, COPY_FEEDBACK_MS);
    },
    [defaultLabel],
  );

  const copy = useCallback(
    async (value: string) => {
      if (!value) return;
      try {
        await writeClipboard(value);
        flash("Copied");
      } catch {
        flash("Failed");
      }
    },
    [flash],
  );

  return { label, isCopied, copy };
}

export interface CopyButtonProps {
  id?: string;
  className?: string;
  value: string;
  label?: string;
  hidden?: boolean;
}

export function CopyButton({
  id,
  className = "btn-copy",
  value,
  label = "Copy",
  hidden,
}: CopyButtonProps) {
  const { label: displayLabel, isCopied, copy } = useCopyFeedback(label);
  const fullClass = isCopied ? `${className} is-copied` : className;

  return (
    <button
      id={id}
      className={fullClass}
      type="button"
      hidden={hidden}
      data-copy-value={value}
      onClick={() => void copy(value)}
    >
      {displayLabel}
    </button>
  );
}

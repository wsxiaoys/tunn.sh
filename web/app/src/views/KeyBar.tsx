import type { ComponentChildren } from "preact";
import { useEffect, useRef } from "preact/hooks";
import { ARROWS, ENTER, type Key, type Latch, type Latches, PRIMARY, SECONDARY } from "../term/keys";
import { Icon } from "./icons";

const REPEAT_DELAY = 400;
const REPEAT_EVERY = 50;
const SLOP = 10; // px a finger may drift before a press becomes a scroll of the row

/** A light tick under the finger where the platform has one (Android). */
const tick = () => navigator.vibrate?.(6);

/**
 * One key. Pressing never moves the focus, so the soft keyboard (and the text
 * the IME is composing) stays where it is. Repeatable keys auto-repeat while held.
 */
function Btn(p: {
  onPress: () => void;
  repeat?: boolean;
  title?: string;
  cls?: string;
  pressed?: boolean;
  children: ComponentChildren;
}) {
  const press = useRef(p.onPress);
  press.current = p.onPress;
  const hold = useRef<{ x: number; y: number; timer: number; repeated: boolean } | null>(null);

  const stop = () => {
    if (hold.current) window.clearTimeout(hold.current.timer);
  };
  useEffect(() => stop, []);

  return (
    <button
      type="button"
      tabIndex={-1}
      class={"key" + (p.cls ? " " + p.cls : "")}
      title={p.title}
      aria-label={p.title}
      aria-pressed={p.pressed}
      onPointerDown={(e) => {
        e.preventDefault(); // keep the focus (and the keyboard) where it is
        if (!p.repeat || !e.isPrimary) return;
        stop();
        const h = { x: e.clientX, y: e.clientY, timer: 0, repeated: false };
        const again = () => {
          h.repeated = true;
          press.current();
          h.timer = window.setTimeout(again, REPEAT_EVERY);
        };
        h.timer = window.setTimeout(again, REPEAT_DELAY);
        hold.current = h;
      }}
      onPointerMove={(e) => {
        const h = hold.current;
        if (h && !h.repeated && Math.hypot(e.clientX - h.x, e.clientY - h.y) > SLOP) stop();
      }}
      onPointerUp={stop}
      onPointerCancel={stop}
      onPointerLeave={stop}
      onMouseDown={(e) => e.preventDefault()}
      onContextMenu={(e) => e.preventDefault()}
      onClick={() => {
        const h = hold.current;
        hold.current = null;
        if (h?.repeated) return; // the hold already sent it
        tick();
        p.onPress();
      }}
    >
      {p.children}
    </button>
  );
}

/** Lone symbols drawn small in a monospace font: shown larger. */
const SYM = /^[⇧⏎⌫←↓↑→]$/;

const MODS: { m: keyof Latches; label: string }[] = [
  { m: "ctrl", label: "Ctrl" },
  { m: "alt", label: "Alt" },
  { m: "shift", label: "⇧" },
];

/** The on-screen keys a phone keyboard lacks (touch screens only). */
export function KeyBar(p: {
  onKey: (k: Key) => void;
  latches: Latches;
  onLatch: (m: keyof Latches) => void;
  expanded: boolean;
  onExpand: () => void;
  keyboard: boolean;
  onKeyboard: () => void;
}) {
  const key = (k: Key) => (
    <Btn key={k.id} onPress={() => p.onKey(k)} repeat={k.repeat} title={k.title ?? k.label} cls={SYM.test(k.label) ? "sym" : undefined}>
      {k.label}
    </Btn>
  );
  const latchCls = (l: Latch) => (l === "locked" ? "mod locked" : l === "once" ? "mod armed" : "mod");
  const latchTitle = (label: string, l: Latch) =>
    `${label === "⇧" ? "Shift" : label}${l === "locked" ? " (locked)" : l === "once" ? " (next key)" : ""}`;

  return (
    <div class={"keybar" + (p.expanded ? " expanded" : "")} role="group" aria-label="Terminal keys">
      {p.expanded && (
        <div class="keyrow scroll">
          {SECONDARY.map(key)}
        </div>
      )}
      <div class="keyrow">
        <Btn
          onPress={p.onKeyboard}
          cls="icon"
          pressed={p.keyboard}
          title={p.keyboard ? "Hide keyboard" : "Show keyboard"}
        >
          <Icon name={p.keyboard ? "keyboard-down" : "keyboard"} />
        </Btn>
        <div class="scroll">
          {PRIMARY.map(key)}
          {MODS.map(({ m, label }) => (
            <Btn
              key={m}
              onPress={() => p.onLatch(m)}
              cls={latchCls(p.latches[m]) + (SYM.test(label) ? " sym" : "")}
              pressed={p.latches[m] !== "off"}
              title={latchTitle(label, p.latches[m])}
            >
              {label}
            </Btn>
          ))}
          <span class="gap" />
          {ARROWS.map(key)}
          {key(ENTER)}
        </div>
        <Btn onPress={p.onExpand} cls="icon" pressed={p.expanded} title={p.expanded ? "Fewer keys" : "More keys"}>
          <Icon name={p.expanded ? "chevron-down" : "chevron-up"} />
        </Btn>
      </div>
    </div>
  );
}

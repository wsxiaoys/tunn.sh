import { useEffect, useState } from "preact/hooks";

/** A touch-first device: on-screen keys, a page header, pinch to zoom the terminal. */
export const TOUCH = "(pointer: coarse)";

export function useMedia(query: string): boolean {
  const [on, setOn] = useState(() => window.matchMedia?.(query).matches ?? false);
  useEffect(() => {
    const m = window.matchMedia?.(query);
    if (!m) return;
    const f = () => setOn(m.matches);
    m.addEventListener("change", f);
    return () => m.removeEventListener("change", f);
  }, [query]);
  return on;
}

/**
 * Pins an element to the visual viewport: on phones the soft keyboard shrinks
 * the visual viewport but not (on iOS) the layout one, so a full-height page
 * would put its bottom bar under the keyboard.
 */
export function useVisualViewport(el: { current: HTMLElement | null }, on: boolean) {
  useEffect(() => {
    const vv = window.visualViewport;
    const node = el.current;
    if (!on || !vv || !node) return;
    let frame = 0;
    const apply = () => {
      frame = 0;
      node.style.height = `${vv.height}px`;
      node.style.transform = vv.offsetTop ? `translateY(${vv.offsetTop}px)` : "";
      // iOS scrolls the window to reveal a focused field; the page itself never scrolls.
      if (window.scrollY && !vv.offsetTop) window.scrollTo(0, 0);
    };
    const schedule = () => {
      if (!frame) frame = requestAnimationFrame(apply);
    };
    apply();
    vv.addEventListener("resize", schedule);
    vv.addEventListener("scroll", schedule);
    return () => {
      cancelAnimationFrame(frame);
      vv.removeEventListener("resize", schedule);
      vv.removeEventListener("scroll", schedule);
      node.style.height = "";
      node.style.transform = "";
    };
  }, [on]);
}

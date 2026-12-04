// Keyboard modifiers for the terminal widget's key encoder.

export interface Mods {
  ctrl: boolean;
  alt: boolean;
  shift: boolean;
}
export const NO_MODS: Mods = { ctrl: false, alt: false, shift: false };
export const anyMod = (m: Mods) => m.ctrl || m.alt || m.shift;

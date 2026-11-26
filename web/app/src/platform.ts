// Where the page runs: iOS browsers keep a Home Screen web app's storage
// apart from the browser's, so pairing must happen in the place it'll be used.

/** iPhone, iPad (iPadOS claims to be a Mac, but has touch). */
export const isIOS =
  /iPhone|iPad|iPod/.test(navigator.userAgent) ||
  (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);

/** Opened from a Home Screen icon (or an installed app), not a browser tab. */
export const standalone =
  window.matchMedia?.("(display-mode: standalone)").matches ||
  !!(navigator as { standalone?: boolean }).standalone;

export const isSafari =
  /Safari\//.test(navigator.userAgent) && !/Chrome\/|Chromium\/|Edg\/|CriOS\/|FxiOS\/|EdgiOS\//.test(navigator.userAgent);

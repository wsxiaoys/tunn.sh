/** Phone or tablet (iPadOS claims to be a Mac, but has touch). */
export const isPhone =
  /Android|iPhone|iPad|iPod|Mobile/.test(navigator.userAgent) ||
  (/Macintosh/.test(navigator.userAgent) && navigator.maxTouchPoints > 1);

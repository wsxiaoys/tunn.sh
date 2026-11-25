// A few line icons (24×24, stroke = currentColor), drawn inline: no icon font, no requests.
const PATHS: Record<string, string> = {
  keyboard:
    "M3 7a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v8a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z M7 9h.01 M11 9h.01 M15 9h.01 M7 13h10",
  "keyboard-down":
    "M3 5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2v6a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z M7 7h.01 M11 7h.01 M15 7h.01 M8 10h8 M9 17l3 3 3-3",
  "chevron-up": "M6 15l6-6 6 6",
  "chevron-down": "M6 9l6 6 6-6",
  "chevron-left": "M15 6l-6 6 6 6",
  paste: "M9 4h6v3H9z M9 5.5H7a2 2 0 0 0-2 2V19a2 2 0 0 0 2 2h10a2 2 0 0 0 2-2V7.5a2 2 0 0 0-2-2h-2 M9 13h6 M9 17h4",
  line: "M4 7h16 M4 12h10 M4 17h7 M17 14v6 M15 14h4 M15 20h4",
  send: "M9 10l-5 5 5 5 M4 15h11a5 5 0 0 0 5-5V4",
  insert: "M5 12h11 M12 8l4 4-4 4 M20 6v12",
  close: "M6 6l12 12 M18 6L6 18",
  image:
    "M5 4h14a2 2 0 0 1 2 2v12a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V6a2 2 0 0 1 2-2z M8.5 10a1.5 1.5 0 1 0 0-3 1.5 1.5 0 0 0 0 3z M21 15l-5-5L5 20",
  share: "M12 3v12 M8 7l4-4 4 4 M7 10H6a2 2 0 0 0-2 2v7a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-7a2 2 0 0 0-2-2h-1",
  "add-square": "M5 3h14a2 2 0 0 1 2 2v14a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2V5a2 2 0 0 1 2-2z M12 8v8 M8 12h8",
};

export function Icon({ name }: { name: keyof typeof PATHS | string }) {
  return (
    <svg
      class="icon-svg"
      viewBox="0 0 24 24"
      fill="none"
      stroke="currentColor"
      stroke-width="1.8"
      stroke-linecap="round"
      stroke-linejoin="round"
      aria-hidden="true"
    >
      <path d={PATHS[name] ?? ""} />
    </svg>
  );
}

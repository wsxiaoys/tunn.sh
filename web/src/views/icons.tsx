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
  folder: "M3 7.5A2.5 2.5 0 0 1 5.5 5h3.6l2 2.2h7.4A2.5 2.5 0 0 1 21 9.7v7.8a2.5 2.5 0 0 1-2.5 2.5h-13A2.5 2.5 0 0 1 3 17.5z",
  file: "M14 3H7.5A2.5 2.5 0 0 0 5 5.5v13A2.5 2.5 0 0 0 7.5 21h9a2.5 2.5 0 0 0 2.5-2.5V8z M14 3v3.5A1.5 1.5 0 0 0 15.5 8H19",
  "file-text":
    "M14 3H7.5A2.5 2.5 0 0 0 5 5.5v13A2.5 2.5 0 0 0 7.5 21h9a2.5 2.5 0 0 0 2.5-2.5V8z M14 3v3.5A1.5 1.5 0 0 0 15.5 8H19 M9 13h6 M9 16.5h4",
  "file-code":
    "M14 3H7.5A2.5 2.5 0 0 0 5 5.5v13A2.5 2.5 0 0 0 7.5 21h9a2.5 2.5 0 0 0 2.5-2.5V8z M14 3v3.5A1.5 1.5 0 0 0 15.5 8H19 M10 12l-2 2.25 2 2.25 M14 12l2 2.25-2 2.25",
  "file-zip":
    "M14 3H7.5A2.5 2.5 0 0 0 5 5.5v13A2.5 2.5 0 0 0 7.5 21h9a2.5 2.5 0 0 0 2.5-2.5V8z M14 3v3.5A1.5 1.5 0 0 0 15.5 8H19 M10 6h1 M10 9h1 M10 12h1 M10 15h1.5v2.5h-1.5z",
  home: "M4 10.5L12 4l8 6.5 M6 9v9.5A1.5 1.5 0 0 0 7.5 20H10v-5h4v5h2.5a1.5 1.5 0 0 0 1.5-1.5V9",
  upload: "M12 15V4 M7.5 8.5L12 4l4.5 4.5 M4 15v3a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-3",
  download: "M12 4v11 M7.5 10.5L12 15l4.5-4.5 M4 15v3a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2v-3",
  eye: "M2.5 12S6 5.5 12 5.5 21.5 12 21.5 12 18 18.5 12 18.5 2.5 12 2.5 12z M12 15a3 3 0 1 0 0-6 3 3 0 0 0 0 6z",
  "eye-off":
    "M4 4l16 16 M10.3 5.7A9 9 0 0 1 12 5.5c6 0 9.5 6.5 9.5 6.5a16 16 0 0 1-2.9 3.6 M6.6 6.9C4 8.6 2.5 12 2.5 12S6 18.5 12 18.5a8.7 8.7 0 0 0 4.7-1.4 M9.9 9.9a3 3 0 0 0 4.2 4.2",
  refresh: "M19.5 10A7.5 7.5 0 0 0 5.6 7.3 M5 4v3.8h3.8 M4.5 14a7.5 7.5 0 0 0 13.9 2.7 M19 20v-3.8h-3.8",
  copy: "M9 9.5A1.5 1.5 0 0 1 10.5 8h8A1.5 1.5 0 0 1 20 9.5v9a1.5 1.5 0 0 1-1.5 1.5h-8A1.5 1.5 0 0 1 9 18.5z M16 8V5.5A1.5 1.5 0 0 0 14.5 4h-9A1.5 1.5 0 0 0 4 5.5v9A1.5 1.5 0 0 0 5.5 16H9",
  check: "M5 12.5l4.5 4.5L19 7.5",
  search: "M11 18a7 7 0 1 0 0-14 7 7 0 0 0 0 14z M20 20l-4-4",
  "chevron-right": "M9 6l6 6-6 6",
  code: "M8.5 7L3.5 12l5 5 M15.5 7l5 5-5 5",
  book: "M12 6.5C10.5 5.3 8.5 4.8 4 5v13c4.5-.2 6.5.3 8 1.5 1.5-1.2 3.5-1.7 8-1.5V5c-4.5-.2-6.5.3-8 1.5z M12 6.5v13",
  terminal: "M4 5h16a1 1 0 0 1 1 1v12a1 1 0 0 1-1 1H4a1 1 0 0 1-1-1V6a1 1 0 0 1 1-1z M7 9.5l3 2.5-3 2.5 M12.5 15H17",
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

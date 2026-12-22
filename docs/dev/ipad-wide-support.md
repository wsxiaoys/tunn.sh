# iPad / wide-screen support — Flutter client additions

Status: **implemented on the Flutter client** (last updated 2026-12-22).

This document records the iPad/wide-screen surface added to the Flutter client:
a native tablet shell for iPadOS (`TargetPlatform.iOS`) and the supporting
navigation, sidebar, terminal and preference behavior. Phone and Android
layouts keep the compact bottom-navigation shell.

> The macOS desktop work (window title bridge, native menu bar, desktop
> shortcuts, soft-keyboard simulator, desktop IME/mouse input, 64dp rail, and
> desktop tab bar) has been removed from this branch for now; the wide layout
> is iPad-only.

## Layout model

`flutter/lib/core/presentation/shell_layout_class.dart` resolves one of three
shell classes from the window size on iOS:

| Platform | Window | Class | Behavior |
| --- | --- | --- | --- |
| iOS | `< 600dp` wide or `< 480dp` high | `compact` | Phone shell: bottom nav, pushed terminal route |
| iOS | `600–1023dp` wide (`>= 480dp` high) | `tabletOverlay` | Embedded terminal; sidebar is inline while idle, slide-over while a terminal is visible |
| iOS | `>= 1024dp` wide (`>= 480dp` high) | `tabletDocked` | Embedded terminal; persistent collapsible sidebar |
| Android / other | any | `compact` | Original phone shell |

`isTabletShellWindow` is the same iPad form-factor check used by the tablet
shell classes and iPad-only controls so they follow the window form factor, not
just `TargetPlatform.iOS`.

Onboarding uses the same form-factor guard: two-column onboarding is shown only
when the window is an iPad-class window **and** landscape (`width > height`).
iPad portrait is a centered single column; iPhone portrait and landscape (e.g.
932×430) stay single-column too.

Phone/Android parity is enforced inside shared widgets as well: behavior that
changes for iPad is gated on `shellLayoutClassOf(context).isTablet` (or
`isTabletShellWindow` / `isAdaptiveSheetWide`). iPhones and Android keep the
master behavior — 40px header row / 59px header, original onboarding copy and
full-width column, original tab labels/status dots and Appearance controls, the
720dp files-panel drawer breakpoint, and routing `showTunnAdaptiveSheet` to the
original `showModalBottomSheet` flags. The iPad keyboard-bar preference is OFF
by default, while compact phones and iPad Slide Over always keep the bar (master
behavior); the keyboard-bar toggle button (header icon and Appearance switch)
is iPad-only. The `RoomWatchCoordinator` is unchanged from master.

## Shell and navigation

- The workspace uses the collapsible tree sidebar (`WideWorkspaceSidebar`) as
  the single navigation surface.
- Sidebar widths: docked **320dp** default, resizable in `[260, 400]`;
  double-tapping the resize handle resets it to **320dp**. The portrait/slide-over
  sidebar is capped at `min(340dp, 85% of window width)`.
- `WorkspaceNavCluster` appears whenever the sidebar is not shown inline:
  sidebar toggle plus an Inbox button carrying the shared unread pill. Inbox is
  a first-class entry above Appearance in the sidebar footer.
- `TabletSidebarOverlay` is the left slide-over used in `tabletOverlay` while a
  terminal is visible: scrim dismissal, left-edge swipe to open, focus
  save/restore, and overlay dismissal when a node/tab is selected.
- Tablet hardware-keyboard support lives in `TabletKeyboardShortcuts`
  (`Cmd+K` quick switcher, `Cmd+\` sidebar toggle, `Cmd+,` appearance, `Cmd+R`
  refresh, `Cmd+T`/`Cmd+W` tab, `Cmd+1…9` tab select, `Shift+Cmd+Enter` input
  line, `Escape` closes the overlay). The shell owns the tablet shortcut focus
  node. `Cmd+W` matches the phone tab-list close behavior: it closes directly
  without the sidebar's working/blocked/last-tab confirmation, awaits the close
  RPC, and shows a failure toast instead of silently dropping errors.
- Adaptive modals (`usesFloatingModals`) use floating dialogs for pickers/actions
  and right drawers of **400dp** (Inbox), **420dp** (Web Hub) and **440dp**
  (SFTP Files). Appearance (`520×680`, surface key `appearance-wide-dialog`),
  Network (`maxWidth: 480`, `useRootNavigator: true`), Inbox, Web Hub, SFTP Files
  and other browser/terminal sheets go through `showTunnAdaptiveSheet`. The
  Quick Switcher is a horizontally centered, top-anchored `showDialog`
  (`Alignment.topCenter`, `insetPadding: EdgeInsets.fromLTRB(32, 72, 32, 48)`,
  `maxWidth: 520, maxHeight: 460`),
  while the Tab selector and New tab sheet branch on
  `isAdaptiveSheetWide(context)` between a centered `Dialog`
  (`terminalTabSelectorWideDialogKey`, max `460×540`) and a mobile bottom sheet.
  Dialogs keep native `ListView` scrolling and avoid the keyboard inset. Wide
  dialog chrome uses 44×44 touch targets: the tab list Close and the New tab /
  Choose folder Back and Close buttons are 44×44 (plus 44×44 Home/New folder in
  Choose folder), and wide primary submit buttons are 44dp tall. The workspace
  nav cluster and iPad terminal header controls are also 44×44. Separately keyed
  sidebar toggles avoid duplicate `wide-sidebar-toggle` keys while the overlay
  is open (`wide-sidebar-overlay-toggle`).
- The sidebar overflow menu carries `Network` with the shared live subtitle
  (`Direct` / exit node / `VPN · …` / `System VPN`) above `Send feedback` and
  `Disconnect`, matching the Room/Inbox menus.
- Quick Switcher is reachable from `Cmd+K`, the sidebar brand-row search button
  (`wide-sidebar-quick-switch`), and the empty-workspace `Switch node` button.
  It lists online and sleeping nodes plus sleeping-node agents, with the shared
  `sleeps · wakes on connect` subtitle (and `· <node>:<location>` for agents),
  so sleeping targets can be woken from search. Rows use a 44dp minimum height
  on iOS, and an empty room shows `No reachable nodes in this room.`.
- In-app `blocked`/`error` alert banners remain active over the wide workspace
  and embedded terminal. Alerts for the `(node, tab)` currently being viewed in
  the embedded terminal are auto-dismissed/suppressed just like on phone, while
  alerts for other tabs/nodes still appear above the workspace and embedded
  terminal. Opening the Inbox right drawer globally suppresses and dismisses
  alerts while it is in front (without retroactive firing); auto-read of the
  viewed tab is also paused while the drawer is open.
- Opening an **online or sleeping** node's Inbox reminder closes the right
  drawer before waking/opening its terminal; offline node reminders keep the
  drawer open and show a `<node> is offline` SnackBar. Leaving a room
  (`_teardownRoomWorkspace` / `_disconnect`) resets transient overlay state,
  cancels queued new-tab/layout timers, and on the tablet shell pops modal
  routes back to the root before returning to onboarding (compact phones keep
  the master teardown path).
- Crossing between iPad and compact widths (Split View / Stage Manager)
  reconciles after a 250ms debounce: the active session moves losslessly
  between the embedded pane and a pushed `TerminalPage` route without closing
  it. A `tunnel://inbox` deep link on a wide layout opens the Inbox right drawer
  directly instead of selecting the hidden Inbox tab.

## Sidebar tree and tab management

On iPad the sidebar is the **single tab-management surface**. There is no
separate tab bar, no All tabs entry anywhere (neither in the header nor in the
keyboard bar), and no inline leaf `×`. Leaf rows close via swipe-left or
long-press; while the sidebar is hidden the header carries the current-tab chip
and, when the session has tabs, a 44×44 `+ New tab` button.

### Tree geometry

- The tree lists a node's live/cached tabs and room-reported agents in one
  compact hierarchy, with no left gutter and no vertical guide rail.
- The sidebar tree has **10dp outer horizontal padding**; coordinates below are
  sidebar-global unless marked card-local. A sidebar-global `x = 50` reading
  spine equals card-local `x = 40` (`50 − 10`).
- The `ROOM` section header is a text-only label (`11.5sp`, `w700`, muted)
  padded `fromLTRB(18, 12, 18, 6)`.
- The room block is **transparent** (the light card belongs only to expanded
  node groups): the root icon is `Icons.groups_rounded` (20dp) in a 24×24 slot at
  `x = 18..42`; the room name (`15.5sp w700`) and the online subtitle share the
  reading spine at `x = 50`. Room actions (`web`, `refresh`, `more`) are
  44×44dp and sit on the room-name row, right-aligned to `x = W−10`.
- Node rows are 48dp tall, with an 8dp leading inset, a 24dp icon well
  (7dp radius, 15dp computer icon + 9dp online/offline dot) and 8dp before the
  name/subtitle (title starts at card-local 40dp / sidebar-global 50dp).
  Trailing actions are ordered `[web] [+] [chevron]`: the inline globe
  (`wide-node-web-<node>`, 44×44dp), the inline `+`
  (`wide-node-new-tab-<node>`, 44×44dp, shown on online nodes when a muxer is
  available and omitted on a connected plain shell without a muxer), and the
  disclosure chevron (`wide-node-toggle-<node>`, 44×48dp).
- **Childless nodes reserve the same trailing disclosure slot** as an empty
  box, so `+`, globe buttons and attention badges line up vertically across
  every node row even when one node has no leaves.
- Each **expanded node** wraps its node row and leaves in one soft, borderless
  group card (`wide-node-group-<node>`, 10dp radius, foreground tint at 3.2%
  light / 3.8% dark, 8dp between groups). Collapsed or childless nodes draw no
  card. Inside an expanded card a quiet 1dp divider separates the node row from
  its leaves (`x: 8..W−8`).
- Leaf pills are inset **8dp horizontally** inside the expanded node card, with
  radius 8dp; the last leaf also sits 8dp above the card bottom. After the
  divider the first leaf has 3dp top spacing (`2dp` spacer + `1dp` pill gap),
  and adjacent leaves are 2dp apart. The 15dp leaf icon occupies card-local
  `17..32dp`, its label starts at card-local `x = 40` (sidebar-global `x = 50`),
  and the relative time ends at the 9dp inner right inset, 17dp from the card
  edge.
- The active leaf is marked by a tinted pill (no leading accent bar); a
  collapsed active node takes the active highlight over from its hidden leaf.
- Labels use shared disambiguation (`terminal_tab_labels.dart`): `cwdLabel`, then
  `workspaceLabel`, then path basename, then `#N`; generic `Pi` labels are
  qualified once (`Pi · coding`, not `Pi · coding · coding`).

### Leaf tail metadata and close actions

- All leaf rows share the same right edge: relative time (11px tabular
  figures, min 24dp, right-aligned) is flush right; when present, the status
  dot sits immediately left of the time (`timeStatusGap = 6dp`). No row shows
  an inline `×`.
- Close actions apply to **all live leaves, active or inactive**:
  - swipe left (`Dismissible`, `endToStart`, 40% threshold) to reveal the red
    `× Close` background; the sliding content is clipped to the pill radius so
    it cannot spill into the tree gutter;
  - long-press opens a 48dp red `Close tab` menu item
    (`wide-leaf-menu-close-*`);
  - a `Close tab` semantics custom action mirrors the same operation for
    assistive tech.
- Pending, cached and room-only leaves are not closable and have no
  `Dismissible`, long-press menu or close action.
- Working, blocked or last-tab closes ask for confirmation
  (`wide-close-tab-dialog`); failed closes restore the row and show a toast.
  Closing never dismisses an overlay sidebar.
- The active leaf scrolls itself into view (`ensureVisible`) when mounted or
  when the active tab changes.
- The inline `+` appears on online muxer-capable nodes: on the active
  connected session it opens the new-tab flow (`onNewTab`); on another node it
  focuses (and connects) that node first and queues the new-tab flow
  (`onNewTabForNode`, cancelled on focus loss/session close/30s). Offline nodes
  and connected plain shells without a muxer get no `+`.
- Blocked-agent counts remain visible even when a node is expanded. Status
  dots use one language (`agent_status_dot.dart`): blocked/error solid, working
  ring, done pale solid, idle hidden.

### Node row interactions (no hover-only actions)

- **Row body** (icon, name, subtitle): tap opens or focuses that node's
  terminal; sleeping nodes stay interactive (amber dot, `sleeps · wakes on
  connect`) so tapping wakes them, while offline rows are dimmed and
  non-interactive. Status uses the three-state room model (online / sleeping /
  offline).
- **Globe button** (`wide-node-web-<node>`): online rows only; opens
  `BrowserPortSheet` with common ports (`3000`, `5173`, `8000`, `8080`) and a
  custom-port field, then opens `http://<node>.tunn:<port>` in the in-app
  browser as a new browser tab. It does not modify any server port or create an
  SSH terminal tab.
- **Disclosure chevron**: expands/collapses that node's leaf list; childless
  nodes keep the slot reserved but non-interactive.

## Terminal header and badges

- The iPad header shows a compact current-tab chip (`TerminalCurrentTabChip`)
  only while the sidebar is not inline (collapsed or floating) and the session
  has tabs. It shows the harness/terminal icon, shared tab label, status dot
  and tab count (the count badge appears only when there is more than one tab
  and switches to the blocked colour when another tab is blocked); tapping it
  reveals the sidebar focused on that tab. It never closes a tab and never opens
  All tabs; it has a 44dp minimum tap height.
- The header also provides a 44×44 `+ New tab` action on iPad when the session
  has a muxer or tabs (`hasTabs`; plain shells get no `+`). The header keeps
  horizontal swipe to switch to the previous/next tab.
- Route (`Direct · 1ms` / `Resuming`) and current-tab badges share one
  `TerminalHeaderBadge` visual system: 28dp pill, 8dp radius, 12px/w600 labels
  with tabular figures, 10dp title gap and 8dp badge gap. Tappable badges center
  the 28dp pill inside a 44dp touch target.
- The header keyboard icon is an iPad-only temporary show/hide override for the
  shortcut keyboard bar; it does not write the Appearance preference, and
  changing `Show virtual keyboard bar` in Appearance clears the temporary
  override. Phones and iPad Slide Over always show the keyboard bar and have no
  keyboard-bar toggle button (the Input line/compose control remains). On iPad
  the header's Back/New tab/Input line/keyboard-bar/Files/Close pane controls
  all use 44×44 touch targets (40×40 on phone).

## Terminal and input on iPad

- Terminal sessions are always embedded in the tablet shell (`tabletOverlay`
  and `tabletDocked`); rotation keeps the embedded session alive and re-claims
  the muxer PTY size leadership (e.g. `hc`, via `notifyFocus(force: true)`).
  Only the compact phone shell pushes `TerminalPage` as a route.
- Wide embedded terminals force Fit Width on; the header Fit-width toggle is
  hidden on wide embedded iPad. Once sessions exist, `TerminalPage` owns the
  effective auto-resize value. Shrinking from the embedded workspace into compact
  Split View / Slide Over re-syncs the compact theme Fit Width preference
  (`AppShell._reconcileTerminalPresentation`), and growing back re-forces it on.
- `showTerminalNewTabFlow` is shared by the three iPad new-tab entry points
  (sidebar `+`, header `+` and `Cmd+T`): it checks control-channel degradation
  / snapshot tabs and opens the recovery sheet first, otherwise opens the New
  tab sheet. The phone terminal path does not use it: the keyboard bar `[N]`
  opens the tab selector via `_openTabSelector` → `showTerminalTabSelector`
  after its own degradation check. Both the iPad header `+`
  (`_openNewTabSheet`) and the phone `_openTabSelector` bump
  `_tapResolutionGeneration` to invalidate pending tap hits and restore Direct
  focus (`_focusTerminalIfDirect`) after the sheet closes.
- Wide iPad embedded terminals keep a **12dp horizontal gutter**
  (`EdgeInsets.fromLTRB(12, 6, 12, 4)`), matching the header's 12dp title/meta
  leading inset and the input bar's 12dp left padding. Compact phone routes
  stay edge-to-edge (`0, 6, 0, 4`).
- The shell Scaffold uses `resizeToAvoidBottomInset: false`; the embedded
  `TerminalPage` owns the soft-keyboard inset (keyboard bar, dismiss control,
  locked PTY rows) so the keyboard does not strip view insets from the body.
- The upload entry lives only on the iPad/wide embedded Input line
  (`TerminalPaneInput.showComposeUpload`, wired from `TerminalPage.embedded`)
  as a trailing menu (`terminal_compose_upload_button`) with two items:
  **Photo / Screenshot** (`terminal_compose_upload_photo`, reusing the upload-tap
  handler: recent-screenshot markup when armed, otherwise the photo picker) and
  **Choose File** (`terminal_compose_upload_file`). Compact phone Input line has
  no upload menu and keeps its original Material/padding chrome.
- The shortcut keyboard bar (`Show virtual keyboard bar` in Appearance):
  - **iPad tablet default is OFF** (`terminalShowKeyboardBar = false`), unless
    the user explicitly enables it. Compact phones and iPad Slide Over
    (`!isTablet`) **always keep the bar** regardless of the preference, matching
    master: Esc/Tab/Ctrl/Alt/arrows, the herdr `[N]` tab selector, and the
    upload key remain available. Only iPad tablet windows expose the
    keyboard-bar show/hide controls (header icon + Appearance switch).
  - Defaults are not written by unrelated preference saves;
    `terminalShowKeyboardBarExplicit` is false until a choice is saved. Window
    resizes (Split View / Stage Manager) re-evaluate the iPad form factor
    without turning the bar on; entering compact Slide Over restores the bar.
  - Preference storage uses `tunn.terminal_show_keyboard_bar.v2`; explicit v2
    choices persist and are honored on iPad tablet windows. Legacy `v1=false` is
    preserved; old auto-saved legacy `v1=true` maps to the OFF iPad default.
    Legacy `v1` values count as explicit storage and are migrated to `v2` (with
    the legacy key deleted) on the next save; an explicit `v2` value always wins
    over `v1`.
  - While the active tab is blocked, the blocked keypad still surfaces even
    when the bar preference is OFF; compact layouts have no toggle and always
    keep the blocked keypad reachable, while the iPad header icon can hide it
    temporarily per prompt.
  - The iPad keyboard bar omits the herdr `[N]` tab selector but keeps the
    literal `Tab` key.

## Verification and tooling

Primary widget/integration coverage:

- `flutter/test/app/ipad_tablet_shell_test.dart` — layout classes, rotation,
  overlay/docked sidebar, split-view reconciliation, hardware shortcuts,
  keyboard-bar toggles (hidden `[N]`, kept literal `Tab`, header temporary
  override), iPad-only upload entry, 12dp iPad pane gutter vs edge-to-edge
  compact route.
- `flutter/test/app/ipad_touch_and_keyboard_test.dart` — touch targets
  (including wide-dialog close >=44dp and Inbox drawer), soft keyboard inset
  (Input line/Raw modes, CJK input), touch flows, orientation state.
- `flutter/test/app/ipad_sidebar_tab_management_test.dart` — sidebar tree
  geometry (room block, reading spine, reserved chevron slot), tail time and
  dot alignment, all-live-leaf swipe and long-press close, per-node `+`, inline
  globe targets, disambiguation.
- `flutter/test/app/app_shell_in_app_alerts_test.dart` — wide workspace and
  embedded-terminal alerts, viewed-tab suppression, Inbox drawer suppression.
- `flutter/test/app/app_shell_room_teardown_test.dart` — teardown/disconnect
  and re-enroll transient state cleanup.
- `flutter/test/app/app_shell_network_sheet_test.dart` — Network menu entry and
  live status sync.
- `flutter/test/features/browser/network_sheet_test.dart` — Network sheet
  summary, host-rewrite sub-view, adaptive wide dialog.
- `flutter/test/core/theme_sheet_test.dart` — Appearance sheet controls,
  keyboard row editor, and compact phones hiding the iPad-only switches.
- `flutter/test/features/terminal/terminal_tab_labels_test.dart` — shared tab
  label disambiguation.
- `flutter/test/features/terminal/terminal_files_panel_test.dart` — files panel
  presentation, including the 720dp right-drawer breakpoint on non-iPad wide
  viewports.
- `flutter/test/features/terminal/terminal_status_test.dart` — phone header
  geometry regression (40px row / 59px total header).
- `flutter/test/features/terminal/terminal_page_test.dart` — compact phone
  always keeps the keyboard bar (Esc/Tab/Ctrl/Alt, `[N]`, upload) even with the
  iPad preference OFF, keeps the Input line/compose control, and has no
  keyboard-bar toggle button.
- `flutter/test/core/adaptive_modal_sheet_test.dart` — iPad floating dialog and
  right drawer vs compact bottom sheet.
- `flutter/test/core/theme_controller_window_size_test.dart` — keyboard-bar
  default stays off across iPad/phone window sizes and explicit choices
  persist.
- `flutter/test/core/theme_preferences_repository_test.dart` — preference
  defaults, keyboard-row migration and persistence, plus keyboard-bar
  `v1→v2` migration and OFF default.
- `flutter/test/features/room/onboarding_wide_test.dart` — iPad landscape
  two-column, iPad portrait single-column, and iPhone landscape keeping the
  master full-width single column and phone copy.

Run the target suite from `flutter/`:

```sh
flutter test --no-pub \
  test/app/ipad_tablet_shell_test.dart \
  test/app/ipad_touch_and_keyboard_test.dart \
  test/app/ipad_sidebar_tab_management_test.dart \
  test/app/app_shell_in_app_alerts_test.dart \
  test/app/app_shell_room_teardown_test.dart \
  test/app/app_shell_network_sheet_test.dart \
  test/app/shell_navigation_coordinator_test.dart \
  test/core/adaptive_modal_sheet_test.dart \
  test/core/theme_controller_window_size_test.dart \
  test/core/theme_preferences_repository_test.dart \
  test/core/theme_sheet_test.dart \
  test/features/browser/network_sheet_test.dart \
  test/features/browser/browser_page_test.dart \
  test/features/room/onboarding_wide_test.dart \
  test/features/terminal/terminal_tab_labels_test.dart \
  test/features/terminal/terminal_files_panel_test.dart \
  test/features/terminal/terminal_status_test.dart \
  test/features/terminal/terminal_narrow_layout_test.dart \
  test/features/terminal/terminal_tab_selector_test.dart \
  test/features/terminal/terminal_page_test.dart \
  test/features/terminal/terminal_resize_toggle_test.dart \
  test/app_test.dart
```

`flutter analyze --no-pub` is kept at 0 errors / 0 warnings.

## Not included / deferred

- Always-overlay portrait sidebar (sidebar as a drawer even with no terminal
  visible) was discussed but is not implemented; current `tabletOverlay`
  behavior is inline while idle, slide-over when a terminal is visible.
- Tab rename/reorder (protocol work), searchable All-tabs panel, workspace
  grouping, sidebar width persistence and a blocked-only filter are deferred.
- iPad embedded `WKWebView` dev preview, separate zoom controls and a right-click
  close menu are deferred follow-ups.

## Key source map

| Area | File |
| --- | --- |
| Shell layout classes / tablet form factor | `flutter/lib/core/presentation/shell_layout_class.dart` |
| Shell state, overlay sidebar, layout routing, deep links | `flutter/lib/app/app_shell.dart`, `app_shell_pages.dart`, `app_shell_routes.dart` |
| Wide-screen alerts and Inbox drawer | `flutter/lib/app/app_shell_alerts.dart`, `app_shell_inbox.dart` |
| Tablet hardware shortcuts | `flutter/lib/app/tablet_keyboard_shortcuts.dart` |
| Tree sidebar + tab management | `flutter/lib/app/wide_workspace_sidebar.dart` |
| Quick Switcher | `flutter/lib/app/wide_quick_switcher.dart` |
| Empty workspace state | `flutter/lib/app/wide_empty_workspace.dart` |
| Slide-over sidebar + edge swipe | `flutter/lib/app/tablet_sidebar_overlay.dart` |
| Sidebar toggle + Inbox cluster | `flutter/lib/app/workspace_nav_cluster.dart` |
| Header, route/tab badges, current-tab chip | `flutter/lib/features/terminal/presentation/widgets/terminal_header.dart`, `terminal_header_badge.dart`, `terminal_current_tab_chip.dart` |
| Shared tab labels | `flutter/lib/features/terminal/domain/terminal_tab_labels.dart` |
| Node globe / port picker / in-app browser URL | `flutter/lib/features/browser/presentation/browser_home_widgets.dart`, `flutter/lib/app/app_shell_routes.dart` |
| Terminal embedded / Fit Width / keyboard bar | `flutter/lib/features/terminal/presentation/terminal_page.dart`, `widgets/terminal_pane.dart`, `widgets/terminal_pane_params.dart` |
| Wide terminal gutter | `flutter/lib/features/terminal/presentation/widgets/terminal_surface.dart` |
| Wide tab selector / new-tab dialog | `flutter/lib/features/terminal/presentation/widgets/terminal_tab_selector.dart` |
| Terminal preference sync / Fit Width ownership | `flutter/lib/main.dart` |
| Shared new-tab flow + recovery pre-check | `flutter/lib/features/terminal/presentation/terminal_new_tab_flow.dart` |
| Wide Input line upload entry / phone chrome | `flutter/lib/features/terminal/presentation/widgets/terminal_compose_input_bar.dart` |
| Wide dialog chrome (44dp Back/Close) | `flutter/lib/features/terminal/presentation/widgets/terminal_new_tab_view.dart`, `terminal_folder_browser_view.dart`, `terminal_tab_list_items.dart` |
| Onboarding breakpoint guard | `flutter/lib/features/room/presentation/onboarding_page.dart` |
| Keyboard-bar defaults, reactive window size + explicit/v1→v2 migration | `flutter/lib/core/theme/theme_preferences_repository.dart`, `theme_controller.dart`, `flutter/lib/app/app_shell.dart` |
| Appearance switch and adaptive modals | `flutter/lib/core/presentation/theme_sheet.dart`, `keyboard_bar_editor.dart`, `adaptive_modal_sheet.dart`, `flutter/lib/features/browser/presentation/widgets/network_sheet.dart` |

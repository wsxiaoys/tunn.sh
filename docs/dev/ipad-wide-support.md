# iPad / wide-screen support — Flutter client additions

Status: **implemented on the Flutter client** (last updated 2026-12-28).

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
full-width column, original Appearance controls, the 720dp files-panel drawer
breakpoint, and routing `showTunnAdaptiveSheet` to the original
`showModalBottomSheet` flags. Tab titles resolve through the same
`resolveTerminalTabDisplay` / `resolveAgentRowDisplay` rule on phone and iPad;
labels are not prefixed or ordinal-decorated on iPad. The terminal shortcut
keyboard bar is always visible on iPad with no show/hide header icon or
Appearance switch; compact phones/Android keep master behavior. Fit Width is
not forced on iPad: it follows the saved preference and the header Fit Width
toggle. The `RoomWatchCoordinator` is unchanged from master.

## Shell and navigation

- The workspace uses the collapsible tree sidebar (`WideWorkspaceSidebar`) as
  the single navigation surface.
- Sidebar widths: docked **320dp** default, resizable in `[260, 400]`;
  double-tapping the resize handle resets it to **320dp**. The portrait/slide-over
  sidebar is capped at `min(340dp, 85% of window width)`.
- The 56dp `WideSidebarRail` is the collapsed navigation surface: whenever a
  terminal is visible in `tabletOverlay` (portrait) or the sidebar is collapsed
  in `tabletDocked`, it shows the sidebar toggle, Inbox badge, node initial
  tiles with status/attention badges, Quick Switcher, Appearance and a
  light/dark toggle. A 1dp hairline separates it from the terminal; the portrait
  overlay slides over it without shifting the rail or terminal. The header's
  `WorkspaceNavCluster` is hidden while the rail is present.
- Inbox remains an entry above Appearance in the expanded sidebar footer.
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
  and right drawers of **400dp** (Inbox), **420dp** (Web) and **440dp**
  (SFTP Files). The wide shell opens master's `RoomWebHubView` in the Web
  drawer from the sidebar room action. Appearance (`520×680`, surface key
  `appearance-wide-dialog`), Network (`maxWidth: 480`, `useRootNavigator: true`), Inbox, Web, SFTP Files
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
  (`wide-sidebar-quick-switch`), the slim rail search button, and the
  empty-workspace `Switch node` button. The header Search button is temporarily
  removed; the header Close-pane button is also temporarily removed.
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
  Trailing actions are ordered `[+] [chevron]`: the inline `+`
  (`wide-node-new-tab-<node>`, 44×44dp, shown on online nodes when a muxer is
  available and omitted on a connected plain shell without a muxer), and the
  disclosure chevron (`wide-node-toggle-<node>`, 44×48dp). The node Web-UI
  action lives in the iPad terminal header instead of the sidebar row.
- **Childless nodes reserve the same trailing disclosure slot** as an empty
  box, so `+` buttons and attention badges line up vertically across every node
  row even when one node has no leaves.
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
- The `NODES` header carries an `All / Active / Attention` filter strip
  (`wide-sidebar-node-filter`, 44dp tap height, selected semantics). `Active`
  keeps online nodes; `Attention` keeps nodes with blocked/error attention.
  An empty result shows `wide-sidebar-filter-empty`.
- Leaf titles use the same `resolveTerminalTabDisplay` /
  `resolveAgentRowDisplay` rule as iOS phone (and the header chip), with no
  iPad-only prefix, qualifier or `#N` ordinal. Leaves are two lines tall
  (48dp + 2dp gap): line 1 is the title plus status/time, line 2 is the muted
  cwd/location. Blocked/error rows show generic `Blocked` / `Error` pills with
  the precise agent message in the tooltip; working rows show optional `NN%`
  plus a ring dot; done uses a soft dot. Leaf scrollers cap at 250dp (275dp for
  the active touch node).

### Leaf tail metadata and close actions

- All leaf rows share the same right edge: line 1 ends with the status
  pill/dot and relative time (11px tabular figures, min 24dp, right-aligned);
  line 2 keeps the muted location. No row shows an inline `×`.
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
- **Node Web-UI button** (`terminal_header_node_web`): the header globe action
  replaces the old sidebar row globe; shown for an online active node on iPad.
  It opens `BrowserPortSheet` with common ports (`3000`, `5173`, `8000`, `8080`)
  and a custom-port field, then opens `http://<node>.tunn:<port>` in the in-app
  browser as a new browser tab. It does not modify any server port or create an
  SSH terminal tab.
- **Disclosure chevron**: expands/collapses that node's leaf list; childless
  nodes keep the slot reserved but non-interactive.

## Terminal header and badges

- The iPad header stays two rows (48dp title row + meta row). Whenever the
  session has tabs it shows the `node / tab` breadcrumb: node title, `/`,
  `TerminalCurrentTabChip`, and the route pill. The breadcrumb and full route
  label (including latency, e.g. `Direct · 8ms` / `Peer relay · 24ms`;
  `Resuming` when the link is down) are never hidden or latency-truncated to
  fit; the node title and tab chip ellipsize instead. The chip shows the
  canonical `resolveTerminalTabDisplay` title (same as the sidebar and phone),
  harness/terminal icon, status dot and blocked tint — no visible tab count or
  sequence badge. When squeezed it drops the dot first, then the icon, before
  the label; tapping it reveals the sidebar focused on that tab. It never
  closes a tab and never opens All tabs; it has a 44dp minimum tap height.
- The header carries the `+ New tab` action on iPad when the session has a
  muxer or tabs (`hasTabs`; plain shells get no `+`), preserves horizontal swipe
  to switch tabs, and shows the node Web-UI globe
  (`terminal_header_node_web`) after Files for an online active node. The
  previous header Search/Quick-Switcher and Close-pane buttons are
  temporarily removed; Quick Switcher remains on the sidebar/rail search and
  `Cmd+K`.
- iPad spacing gives the title cluster room: 8dp trailing padding, at least
  12dp between the route pill and the next cluster, 8dp after the attention
  pill, and 4dp between action buttons. Below a 640dp title-row width,
  Fit Width / Input line / Files move into a 44dp More menu
  (`terminal_header_overflow`); 744dp portrait and wider keep every action
  visible. Phones keep the original spacing and actions.
- Route (`Direct · 8ms` / `Resuming`) and current-tab badges share one
  `TerminalHeaderBadge` visual system: 28dp pill, 8dp radius, 12px/w600 labels
  with tabular figures, 10dp title gap and 8dp badge gap. Tappable badges center
  the 28dp pill inside a 44dp touch target. The blocked-agent attention pill
  counts blocked jump targets (not errors) and jumps to the next blocked
  agent/tab; sidebar Attention still includes blocked and error rows.
- On iPad the header's Back/New tab/Fit width/Input line/Files/Web controls all
  use 44×44 touch targets (40×40 on phone). The Fit Width toggle is shown
  (not just forced on), and there is no keyboard-bar toggle.

## Terminal and input on iPad

- Terminal sessions are always embedded in the tablet shell (`tabletOverlay`
  and `tabletDocked`); rotation keeps the embedded session alive and re-claims
  the muxer PTY size leadership (e.g. `hc`, via `notifyFocus(force: true)`).
  Only the compact phone shell pushes `TerminalPage` as a route.
- Fit Width is not forced on for iPad: the embedded terminal uses the saved
  `terminalAutoResize` preference and the header Fit-width toggle is available.
  `TerminalPage` still owns the effective auto-resize value for the embedded
  session; compact Split View / Slide Over keeps the same preference instead of
  being overridden.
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
- The iPad Input line no longer carries a trailing upload menu
  (`showComposeUpload` is not wired on iPad); upload stays on the shortcut
  keyboard bar's upload keycap (recent-screenshot markup when armed, otherwise
  the picker), matching the compact chrome.
- The shortcut keyboard bar is **always visible on iPad**; there is no
  show/hide toggle in the header or Appearance (the Appearance keyboard-rows
  editor remains). Compact phones and iPad Slide Over keep master behavior:
  Esc/Tab/Ctrl/Alt/arrows, the herdr `[N]` tab selector, and the upload key
  remain available. While the active tab is blocked, the blocked keypad
  surfaces as before. The iPad keyboard bar omits the herdr `[N]` tab selector
  but keeps the literal `Tab` key. Legacy `terminalShowKeyboardBar` storage and
  migration remain for compatibility, but the UI no longer exposes a toggle.

## Verification and tooling

Primary widget/integration coverage:

- `flutter/test/app/ipad_tablet_shell_test.dart` — layout classes, rotation,
  overlay/docked sidebar + slim rail, split-view reconciliation, hardware
  shortcuts, header breadcrumb/route latency/attention/More menu, tablet Web
  drawer, 12dp iPad pane gutter vs edge-to-edge compact route.
- `flutter/test/app/ipad_touch_and_keyboard_test.dart` — touch targets
  (including wide-dialog close >=44dp and Inbox drawer), soft keyboard inset
  (Input line/Raw modes, CJK input), touch flows, orientation state.
- `flutter/test/app/ipad_sidebar_tab_management_test.dart` — sidebar tree
  geometry (room block, reading spine, reserved chevron slot), filter strip,
  two-line leaf pills (generic Blocked/Error, folder line 2), tail alignment,
  all-live-leaf swipe and long-press close, per-node `+`, canonical tab titles
  aligned with phone/header.
- `flutter/test/app/app_shell_in_app_alerts_test.dart` — wide workspace and
  embedded-terminal alerts, viewed-tab suppression, Inbox drawer suppression.
- `flutter/test/app/app_shell_room_teardown_test.dart` — teardown/disconnect
  and re-enroll transient state cleanup.
- `flutter/test/app/app_shell_network_sheet_test.dart` — Network menu entry and
  live status sync.
- `flutter/test/features/browser/network_sheet_test.dart` — Network sheet
  summary, host-rewrite sub-view, adaptive wide dialog.
- `flutter/test/core/theme_sheet_test.dart` — Appearance sheet controls and
  keyboard row editor (the keyboard-bar switch is removed).
- `flutter/test/features/terminal/terminal_tab_display_test.dart` — canonical
  tab-title resolution shared by phone, sidebar, header chip and tab selector.
- `flutter/test/features/terminal/terminal_files_panel_test.dart` — files panel
  presentation, including the 720dp right-drawer breakpoint on non-iPad wide
  viewports.
- `flutter/test/features/terminal/terminal_status_test.dart` — phone header
  geometry regression (40px row / 59px total header).
- `flutter/test/features/terminal/terminal_page_test.dart` — compact phone
  keyboard bar (Esc/Tab/Ctrl/Alt, `[N]`, upload), Input line/compose control,
  and no keyboard-bar toggle button on any layout.
- `flutter/test/core/adaptive_modal_sheet_test.dart` — iPad floating dialog and
  right drawer vs compact bottom sheet.
- `flutter/test/core/theme_controller_window_size_test.dart` — terminal
  window-size preference behavior across iPad/phone sizes.
- `flutter/test/core/theme_preferences_repository_test.dart` — preference
  defaults, keyboard-row migration and persistence, and legacy keyboard-bar
  preference migration.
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
  test/features/terminal/terminal_tab_display_test.dart \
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
- Tab rename/reorder (protocol work), a searchable All-tabs panel, sidebar
  width persistence, and re-adding the temporarily removed header Search /
  Close-pane buttons are deferred/open.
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
| Canonical tab display title | `flutter/lib/features/terminal/domain/terminal_tab_display.dart`, `flutter/lib/core/domain/agent_display.dart` |
| Node Web action / port picker / in-app browser URL | `flutter/lib/features/terminal/presentation/widgets/terminal_header.dart`, `flutter/lib/features/browser/presentation/browser_home_widgets.dart`, `flutter/lib/app/app_shell_routes.dart` |
| Wide Web hub drawer | `flutter/lib/app/app_shell_routes.dart` (`RoomWebHubView`) |
| Terminal embedded / Fit Width / keyboard bar | `flutter/lib/features/terminal/presentation/terminal_page.dart`, `widgets/terminal_pane.dart`, `widgets/terminal_pane_params.dart` |
| Wide terminal gutter | `flutter/lib/features/terminal/presentation/widgets/terminal_surface.dart` |
| Wide tab selector / new-tab dialog | `flutter/lib/features/terminal/presentation/widgets/terminal_tab_selector.dart` |
| Terminal preference sync / Fit Width ownership | `flutter/lib/main.dart` |
| Shared new-tab flow + recovery pre-check | `flutter/lib/features/terminal/presentation/terminal_new_tab_flow.dart` |
| Input line / keyboard-bar upload chrome | `flutter/lib/features/terminal/presentation/widgets/terminal_compose_input_bar.dart` |
| Wide dialog chrome (44dp Back/Close) | `flutter/lib/features/terminal/presentation/widgets/terminal_new_tab_view.dart`, `terminal_folder_browser_view.dart`, `terminal_tab_list_items.dart` |
| Onboarding breakpoint guard | `flutter/lib/features/room/presentation/onboarding_page.dart` |
| Keyboard-bar defaults, reactive window size + explicit/v1→v2 migration | `flutter/lib/core/theme/theme_preferences_repository.dart`, `theme_controller.dart`, `flutter/lib/app/app_shell.dart` |
| Appearance switch and adaptive modals | `flutter/lib/core/presentation/theme_sheet.dart`, `keyboard_bar_editor.dart`, `adaptive_modal_sheet.dart`, `flutter/lib/features/browser/presentation/widgets/network_sheet.dart` |

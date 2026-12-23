import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/wide_workspace_sidebar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';

import '../support/core_doubles.dart';
import '../support/push_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  const sampleRoom = RoomInfo(
    room: 'dev-room',
    self: 'jue',
    nodes: [
      RoomNode(
        name: 'mac-studio',
        status: NodeStatus.online,
        platform: 'darwin/arm64',
        agents: [
          RoomAgent(
            tab: 't-1',
            title: 'fix-layout',
            app: 'claude',
            cwdLabel: 'tunn.sh',
            status: AgentStatus(state: AgentState.working),
          ),
          RoomAgent(
            tab: 't-2',
            title: 'approve-deploy',
            app: 'codex',
            cwdLabel: 'infra',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Run terraform apply?',
            ),
          ),
        ],
      ),
      RoomNode(
        name: 'linux-box',
        status: NodeStatus.online,
        platform: 'linux/amd64',
      ),
    ],
  );

  const ipadLandscape = Size(1194, 834);
  const ipadPortrait = Size(834, 1194);

  void useIosPlatform() {
    debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
    addTearDown(() => debugDefaultTargetPlatformOverride = null);
  }

  TestWidgetsFlutterBinding.ensureInitialized();

  Future<ThemeController> ipadThemeController({
    bool showKeyboardBar = true,
  }) async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.tunn,
          terminalInputLineMode: true,
          terminalShowKeyboardBar: showKeyboardBar,
        ),
      ),
    );
    await controller.load();
    return controller;
  }

  ({ControllableAuxSession auxSession, TerminalWorkspaceController workspace})
  makeWorkspace() {
    final auxSession = ControllableAuxSession(
      state: const TermState(
        muxer: 'herdr',
        cwd: '/home/dev/app',
        tabs: [
          TerminalTab(id: 't-1', title: 'shell', active: true),
          TerminalTab(id: 't-2', title: 'claude', app: 'claude'),
        ],
      ),
    );
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(auxSession),
    );
    return (auxSession: auxSession, workspace: workspace);
  }

  group('resolveShellLayoutClass', () {
    test(
      'resolves iPad tablet portrait/landscape classes and keeps other platforms compact',
      () {
        expect(
          resolveShellLayoutClass(const Size(1194, 834), TargetPlatform.iOS),
          ShellLayoutClass.tabletDocked,
        );
        expect(
          resolveShellLayoutClass(const Size(1024, 768), TargetPlatform.iOS),
          ShellLayoutClass.tabletDocked,
        );
        expect(
          resolveShellLayoutClass(const Size(834, 1194), TargetPlatform.iOS),
          ShellLayoutClass.tabletOverlay,
        );
        expect(
          resolveShellLayoutClass(const Size(600, 480), TargetPlatform.iOS),
          ShellLayoutClass.tabletOverlay,
        );
        expect(
          resolveShellLayoutClass(const Size(599, 800), TargetPlatform.iOS),
          ShellLayoutClass.compact,
        );
        // Large iPhone in landscape is compact because height < 480.
        expect(
          resolveShellLayoutClass(const Size(932, 430), TargetPlatform.iOS),
          ShellLayoutClass.compact,
        );
        // The tablet shell is iOS-only; other platforms stay compact.
        expect(
          resolveShellLayoutClass(const Size(1280, 800), TargetPlatform.macOS),
          ShellLayoutClass.compact,
        );
        expect(
          resolveShellLayoutClass(
            const Size(1280, 800),
            TargetPlatform.android,
          ),
          ShellLayoutClass.compact,
        );
      },
    );
  });

  testWidgets(
    'iPad portrait without a terminal keeps the sidebar persistent; opening a terminal auto-collapses it into a touch sidebar overlay without resizing the PTY',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      expect(
        find.byKey(const ValueKey('shell-layout-tabletOverlay')),
        findsOneWidget,
      );
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );

      // Touch density: leaf rows are at least 44dp tall.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);

      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      final terminalState = tester.state(find.byType(TerminalPage));
      final session = ws.workspace.activeSession!;
      final ptyCols = session.terminal.cols;
      final ptyRows = session.terminal.rows;
      expect(
        tester.getSize(find.byType(TerminalPage)).width,
        ipadPortrait.width,
      );

      // Opening the overlay does not resize the terminal or PTY.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      // The overlay toggle has its own key so the terminal header's nav
      // cluster does not expose a duplicate `wide-sidebar-toggle` key.
      expect(find.byKey(const ValueKey('wide-sidebar-toggle')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('wide-sidebar-overlay-toggle')),
        findsOneWidget,
      );
      expect(tester.state(find.byType(TerminalPage)), same(terminalState));
      expect(
        tester.getSize(find.byType(TerminalPage)).width,
        ipadPortrait.width,
      );
      expect(session.terminal.cols, ptyCols);
      expect(session.terminal.rows, ptyRows);
      expect(session.autoResize, isTrue);

      // Leaf rows in touch mode are >= 44dp and selecting one closes the overlay.
      final leafFinder = find.byKey(
        const ValueKey('wide-agent-row-mac-studio-t-2'),
      );
      expect(leafFinder, findsOneWidget);
      expect(tester.getSize(leafFinder).height, greaterThanOrEqualTo(44.0));
      await tester.tap(leafFinder);
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );
      expect(find.byType(TerminalPage), findsOneWidget);

      // Scrim tap closes the overlay; Esc also closes it.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 15);
      await tester.tap(find.byKey(const ValueKey('tablet-sidebar-scrim')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );

      // Left-edge swipe also opens the overlay in tabletOverlay.
      await tester.dragFrom(const Offset(4, 600), const Offset(40, 0));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad portrait -> landscape rotation keeps embedded Fit Width, never releases size control, and pushes the new grid to the remote PTY',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      // Mirror TunnApp's initial preference sync: it seeds a false default
      // before any terminal exists, then TerminalPage forces Fit Width on.
      ws.workspace.setAutoResize(false);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      final session = ws.workspace.activeSession!;
      final portraitCols = session.terminal.cols;
      final portraitRows = session.terminal.rows;
      expect(session.autoResize, isTrue);
      expect(ws.auxSession.releaseSizeCount, 0);

      // A late theme notification must not flip an embedded iPad terminal out
      // of Fit Width (and release hc size ownership).
      await themeController.setThemeMode(ThemeMode.dark);
      await settleAppShell(tester, frames: 10);
      expect(session.autoResize, isTrue);
      expect(ws.auxSession.releaseSizeCount, 0);

      final focusBeforeRotate = ws.auxSession.focusCalls;
      tester.view.physicalSize = ipadLandscape;
      await settleAppShell(tester, frames: 50);

      expect(
        find.byKey(const ValueKey('shell-layout-tabletDocked')),
        findsOneWidget,
      );
      expect(session.autoResize, isTrue);
      expect(ws.auxSession.releaseSizeCount, 0);
      expect(ws.auxSession.focusCalls, greaterThan(focusBeforeRotate));
      expect(session.terminal.cols, greaterThan(portraitCols));
      expect(session.terminal.rows, lessThan(portraitRows));
      final lastResize = ws.auxSession.resizes.last;
      expect(lastResize.$1, session.terminal.cols);
      expect(lastResize.$2, session.terminal.rows);
      expect(lastResize.$3, greaterThan(0));
      expect(lastResize.$4, greaterThan(0));
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad keyboard bar: hides the herdr [N] selector but keeps Tab, exposes Input line Upload menu, and the Header keyboard icon toggles the bar temporarily',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      // The herdr tab selector keycap is redundant on iPad, but the literal
      // Tab key stays available for shell completion / TUI focus.
      expect(find.byKey(const Key('terminalTabCountButton')), findsNothing);
      expect(find.byKey(keyboardBarTabKey), findsOneWidget);

      // Upload lives in the Input line trailing actions with photo/file menu.
      await tester.tap(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
      );
      await settleAppShell(tester, frames: 10);
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_photo')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_file')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      // Header keyboard icon temporarily hides/shows the bar without changing
      // the persisted Appearance preference.
      final toggle = find.byKey(
        const Key('terminal_header_keyboard_bar_toggle'),
      );
      expect(toggle, findsOneWidget);
      await tester.tap(toggle);
      await settleAppShell(tester, frames: 10);
      expect(find.byType(TerminalKeyboardBar), findsNothing);
      expect(themeController.terminalShowKeyboardBar, isTrue);

      // Upload remains reachable from Input line with the bar hidden.
      await tester.tap(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
      );
      await settleAppShell(tester, frames: 10);
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_file')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      await tester.tap(toggle);
      await settleAppShell(tester, frames: 10);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad blocked keypad surfaces with the keyboard-bar preference OFF, hides per prompt, and returns for the next blocked tab',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const plainRoom = RoomInfo(
        room: 'dev-room',
        self: 'jue',
        nodes: [
          RoomNode(
            name: 'mac-studio',
            status: NodeStatus.online,
            platform: 'darwin/arm64',
          ),
        ],
      );
      final roomController = await readyRoomController(info: plainRoom);
      addTearDown(roomController.dispose);
      final aux = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [
            TerminalTab(id: 't-1', title: 'shell', active: true),
            TerminalTab(
              id: 't-2',
              title: 'claude',
              status: AgentStatus(state: AgentState.blocked),
            ),
            TerminalTab(
              id: 't-3',
              title: 'codex',
              status: AgentStatus(state: AgentState.blocked),
            ),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(aux),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController(showKeyboardBar: false);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(aux),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      // Normal tab with the preference OFF has no keyboard bar. Toggling the
      // header icon ON then OFF normalizes back to the default (no override).
      expect(find.byType(TerminalKeyboardBar), findsNothing);
      final headerToggle = find.byKey(
        const Key('terminal_header_keyboard_bar_toggle'),
      );
      expect(headerToggle, findsOneWidget);
      await tester.tap(headerToggle);
      await settleAppShell(tester, frames: 10);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      await tester.tap(headerToggle);
      await settleAppShell(tester, frames: 10);
      expect(find.byType(TerminalKeyboardBar), findsNothing);

      // Switching to a blocked tab still surfaces the blocked keypad.
      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-2')),
      );
      await settleAppShell(tester, frames: 20);
      expect(workspace.activeSession?.effectiveActiveTabId, 't-2');
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      // The header icon hides the blocked keypad for this prompt only.
      await tester.tap(headerToggle);
      await settleAppShell(tester, frames: 10);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalKeyboardBar), findsNothing);

      // Another blocked tab (new scope) surfaces its own blocked keypad.
      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-3')),
      );
      await settleAppShell(tester, frames: 20);
      expect(workspace.activeSession?.effectiveActiveTabId, 't-3');
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      // Unblocking and returning to an earlier blocked tab also restores it.
      await tester.tap(
        find.byKey(const ValueKey('wide-tab-row-mac-studio-t-1')),
      );
      await settleAppShell(tester, frames: 20);
      expect(find.byType(TerminalKeyboardBar), findsNothing);
      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-2')),
      );
      await settleAppShell(tester, frames: 20);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad hardware shortcuts: Cmd+K opens the touch Quick Switcher near the top, and Cmd+\\ toggles the sidebar overlay',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      // No macOS glyph tooltips on iPad.
      final toggle = tester.widget<IconButton>(
        find.descendant(
          of: find.byKey(const ValueKey('wide-sidebar-toggle')),
          matching: find.byType(IconButton),
        ),
      );
      expect(toggle.tooltip ?? '', isNot(contains('⌘')));

      // Cmd+K opens the Quick Switcher.
      await tester.sendKeyDownEvent(LogicalKeyboardKey.metaLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.keyK);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.metaLeft);
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('wide-quick-switcher-dialog')),
        findsOneWidget,
      );

      final row = find.byKey(const ValueKey('quick-switch-node:mac-studio'));
      expect(row, findsOneWidget);
      expect(tester.getSize(row).height, greaterThanOrEqualTo(44.0));
      expect(tester.getTopLeft(row).dy, lessThan(ipadPortrait.height / 3));

      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('wide-quick-switcher-dialog')),
        findsNothing,
      );

      // Cmd+\ toggles the sidebar overlay open and closed.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );
      await tester.sendKeyDownEvent(LogicalKeyboardKey.metaLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.backslash);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.metaLeft);
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      await tester.sendKeyDownEvent(LogicalKeyboardKey.metaLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.backslash);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.metaLeft);
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad portrait modals and Inbox use floating dialog/right drawer instead of bottom sheets and drop duplicate Room app-bar actions',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      // Appearance opens as a centered adaptive dialog on portrait iPad.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-appearance')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsNothing,
      );

      // Open terminal, then Inbox from the header nav cluster: right drawer.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      await tester.tap(find.byKey(const ValueKey('workspace-inbox-button')));
      await settleAppShell(tester, frames: 25);
      final drawerFinder = find.byKey(const ValueKey('wide-inbox-drawer'));
      expect(drawerFinder, findsOneWidget);
      expect(tester.getSize(drawerFinder).width, 400.0);
      // The drawer inbox removes duplicate room-level app-bar actions.
      expect(find.byKey(const ValueKey('inbox-appbar-web-hub')), findsNothing);
      expect(
        find.byKey(const ValueKey('wide-inbox-drawer-close')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(const ValueKey('wide-inbox-drawer-close')));
      await settleAppShell(tester, frames: 20);
      expect(drawerFinder, findsNothing);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPhone landscape (932x430) stays compact: bottom nav, RoomPage, and pushed TerminalPage route',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = const Size(932, 430);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      expect(
        find.byKey(const ValueKey('shell-layout-compact')),
        findsOneWidget,
      );
      expect(find.byType(ShellBottomNavBar), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settleAppShell(tester, frames: 15);
      expect(find.byKey(const ValueKey('room-header')), findsOneWidget);

      await tester.tap(find.text('mac-studio').first);
      await settleAppShell(tester, frames: 25);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsNothing,
      );
      final compactTerminalRoute = ModalRoute.of(
        tester.element(find.byType(TerminalPage)),
      );
      expect(compactTerminalRoute, isNotNull);
      expect(compactTerminalRoute!.isFirst, isFalse);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad Slide Over compact (500x800) keeps the keyboard bar with the iPad preference OFF and has no header toggle',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = const Size(500, 800);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController(showKeyboardBar: false);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      expect(
        find.byKey(const ValueKey('shell-layout-compact')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
      await settleAppShell(tester, frames: 15);
      await tester.tap(find.text('mac-studio').first);
      await settleAppShell(tester, frames: 25);

      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      expect(themeController.terminalShowKeyboardBar, isFalse);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(
        find.byKey(const Key('terminal_header_keyboard_bar_toggle')),
        findsNothing,
      );
      expect(find.byKey(const Key('terminalTabCountButton')), findsOneWidget);
      expect(find.byKey(keyboardBarTabKey), findsOneWidget);

      final barScrollable = find
          .descendant(
            of: find.byType(TerminalKeyboardBar),
            matching: find.byType(Scrollable),
          )
          .first;
      await tester.scrollUntilVisible(
        find.byIcon(Icons.image_rounded),
        80,
        scrollable: barScrollable,
      );
      expect(find.byIcon(Icons.image_rounded), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'Split View resize 1194->500->1194 reconciles the embedded terminal into a pushed route and back without losing the session',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(
        ModalRoute.of(tester.element(find.byType(TerminalPage)))?.isFirst,
        isTrue,
      );
      final session = ws.workspace.activeSession!;

      // Shrink to iPhone-width Split View: compact shell + pushed terminal route.
      tester.view.physicalSize = const Size(500, 800);
      await settleAppShell(tester, frames: 35);
      expect(tester.takeException(), isNull);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      expect(ws.workspace.activeSession, same(session));
      // Compact phone-style Input line keeps its original interaction: no
      // upload menu. The embedded iPad Input line gets it back on grow.
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
        findsNothing,
      );
      // Leaving the embedded workspace hands Fit Width back to the compact
      // theme preference instead of leaving it forced on.
      expect(ws.workspace.activeSession!.autoResize, isFalse);

      // Grow back to tablet landscape: route is removed and terminal is embedded again.
      tester.view.physicalSize = ipadLandscape;
      await settleAppShell(tester, frames: 35);
      expect(tester.takeException(), isNull);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
        findsOneWidget,
      );
      expect(
        ModalRoute.of(tester.element(find.byType(TerminalPage)))?.isFirst,
        isTrue,
      );
      expect(ws.workspace.activeSession, same(session));
      expect(ws.workspace.activeSession!.autoResize, isTrue);
    },
  );

  testWidgets(
    'Split View resize wide -> compact while a floating dialog is open reconciles once the dialog closes',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      final session = ws.workspace.activeSession!;

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-appearance')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsOneWidget,
      );

      // Shrink into compact Split View while the appearance dialog is open.
      tester.view.physicalSize = const Size(500, 800);
      await settleAppShell(tester, frames: 45);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsOneWidget,
      );
      expect(find.byType(TerminalPage), findsNothing);
      expect(tester.takeException(), isNull);

      // Dismissing the dialog lets the deferred compact terminal route appear.
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 30);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(
        ModalRoute.of(tester.element(find.byType(TerminalPage)))?.isFirst,
        isFalse,
      );
      expect(ws.workspace.activeSession, same(session));
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'Cmd+T on a plain shell (no muxer, no tabs) does not open the new-tab dialog',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadPortrait;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final plainSession = ControllableAuxSession(
        state: const TermState(muxer: '', tabs: []),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(plainSession),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(plainSession),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(workspace.activeSession?.hasMuxer, isFalse);
      expect(workspace.activeSession?.tabs, isEmpty);

      await tester.sendKeyDownEvent(LogicalKeyboardKey.metaLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.keyT);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.metaLeft);
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(terminalTabSelectorWideDialogKey), findsNothing);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'wide iPad terminals keep a 12dp horizontal gutter against the sidebar divider and screen edge; compact phone routes stay edge-to-edge',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);

      // Landscape docked tablet: embedded terminal gets the 12dp pane gutter.
      var vtView = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vtView.padding, const EdgeInsets.fromLTRB(12, 6, 12, 4));

      // Portrait slide-over tablet: still embedded, same gutter.
      tester.view.physicalSize = ipadPortrait;
      await settleAppShell(tester, frames: 35);
      vtView = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vtView.padding, const EdgeInsets.fromLTRB(12, 6, 12, 4));

      // Split View at phone width falls back to the compact pushed route,
      // which keeps its edge-to-edge terminal padding.
      tester.view.physicalSize = const Size(500, 800);
      await settleAppShell(tester, frames: 35);
      vtView = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vtView.padding, const EdgeInsets.fromLTRB(0, 6, 0, 4));
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'tunnel://inbox deep link on wide iPad opens the Inbox right drawer in one tap instead of switching a hidden tab',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();
      final pushService = FakePushService();
      addTearDown(pushService.dispose);
      final liveActivityController = LiveActivityController(
        pushService: pushService,
        relayClient: NoopPushRelayClient(),
        roomController: roomController,
        preferences: KvLiveActivityPreferences(MemoryKvStore()),
      );
      addTearDown(liveActivityController.dispose);

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
        deps: AppShellDeps(liveActivityController: liveActivityController),
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);

      pushService.deepLinkController.add(tunnInboxDeepLink);
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);
      expect(find.byType(TerminalPage), findsOneWidget);

      // A second deep link while the drawer is already open must not pop it.
      pushService.deepLinkController.add(tunnInboxDeepLink);
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad sidebar overflow menu exposes Network with live subtitle and opens the adaptive dialog',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-more-menu')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('wide-sidebar-menu-network')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('wide-sidebar-network-subtitle')),
        findsOneWidget,
      );
      expect(find.text('Direct'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-menu-network')));
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('browser-exit-sheet')), findsOneWidget);
      expect(find.byKey(kAdaptiveDialogSurfaceKey), findsOneWidget);
      expect(find.byType(BottomSheet), findsNothing);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad Inbox drawer tapping a sleeping-node reminder closes the drawer and opens its terminal',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const sleepingRoom = RoomInfo(
        room: 'dev-room',
        self: 'jue',
        nodes: [
          RoomNode(
            name: 'sleep-box',
            status: NodeStatus.sleeping,
            platform: 'linux/amd64',
          ),
        ],
      );
      final inboxRepo = KvInboxRepository(MemoryKvStore());
      await inboxRepo.save('dev-room', [
        InboxEntry(
          id: 'entry-sleep',
          nodeName: 'sleep-box',
          tab: 't-1',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'sleeping task',
          msg: 'wake me',
          since: '2026-12-06T09:01:00Z',
          receivedAt: DateTime.utc(2026, 12, 6, 9, 1),
        ),
      ]);

      final roomController = await readyRoomController(info: sleepingRoom);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
        deps: AppShellDeps(inboxRepository: inboxRepo),
      );

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-inbox-entry')));
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);

      final item = find.byKey(const ValueKey('inbox-item:sleep-box:t-1'));
      expect(item, findsOneWidget);
      await tester.tap(item);
      await settleAppShell(tester, frames: 25);

      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad Quick Switcher includes sleeping nodes with the wake subtitle',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const room = RoomInfo(
        room: 'dev-room',
        self: 'jue',
        nodes: [
          RoomNode(name: 'awake-box', status: NodeStatus.online),
          RoomNode(name: 'sleep-box', status: NodeStatus.sleeping),
        ],
      );
      final roomController = await readyRoomController(info: room);
      addTearDown(roomController.dispose);
      final ws = makeWorkspace();
      addTearDown(ws.workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(ws.auxSession),
        workspaceController: ws.workspace,
        themeController: themeController,
      );

      await tester.sendKeyDownEvent(LogicalKeyboardKey.metaLeft);
      await tester.sendKeyEvent(LogicalKeyboardKey.keyK);
      await tester.sendKeyUpEvent(LogicalKeyboardKey.metaLeft);
      await settleAppShell(tester, frames: 20);

      final switcher = find.byKey(const ValueKey('wide-quick-switcher-dialog'));
      expect(switcher, findsOneWidget);
      expect(
        find.descendant(of: switcher, matching: find.text('sleep-box')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: switcher,
          matching: find.text('sleeps · wakes on connect'),
        ),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);
      expect(tester.takeException(), isNull);
    },
  );
}

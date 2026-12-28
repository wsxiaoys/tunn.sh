import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/wide_workspace_sidebar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/shell_layout_class.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';

import '../support/core_doubles.dart';
import '../support/push_doubles.dart';
import '../support/room_doubles.dart';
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
    bool autoResize = false,
  }) async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.tunn,
          terminalInputLineMode: true,
          terminalAutoResize: autoResize,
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
      // The slim rail takes the leading 56dp; the terminal gets the rest.
      expect(
        find.byKey(const ValueKey('wide-sidebar-rail-pane')),
        findsOneWidget,
      );
      expect(
        tester.getSize(find.byType(TerminalPage)).width,
        ipadPortrait.width - WideSidebarRail.width,
      );

      // Opening the overlay does not resize the terminal or PTY.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      // The overlay toggle has its own key so the rail behind it does not
      // expose a duplicate `wide-sidebar-toggle` key.
      expect(find.byKey(const ValueKey('wide-sidebar-toggle')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('wide-sidebar-overlay-toggle')),
        findsOneWidget,
      );
      expect(tester.state(find.byType(TerminalPage)), same(terminalState));
      expect(
        tester.getSize(find.byType(TerminalPage)).width,
        ipadPortrait.width - WideSidebarRail.width,
      );
      expect(session.terminal.cols, ptyCols);
      expect(session.terminal.rows, ptyRows);
      // iPad exposes the same Fit Width toggle as phones instead of forcing
      // auto-resize on, so the default preference stays OFF.
      expect(session.autoResize, isFalse);
      expect(
        find.byKey(const Key('terminal_header_resize_toggle')),
        findsOneWidget,
      );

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
      final themeController = await ipadThemeController(autoResize: true);

      // Mirror TunnApp's initial preference sync before any terminal exists.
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

      // A late theme notification must keep the explicit Fit Width preference
      // and not release hc size ownership.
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
    'iPad keyboard bar is always visible: hides the herdr [N] selector but keeps Tab, has no header toggle, and keeps the Input line upload menu off the iPad',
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
      // No header keyboard-bar toggle and no Input line upload menu on iPad.
      expect(
        find.byKey(const Key('terminal_header_keyboard_bar_toggle')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
        findsNothing,
      );
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad blocked keypad surfaces beside the always-visible keyboard bar for every blocked tab',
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

      // The keyboard bar stays visible regardless of the stored preference;
      // the blocked keypad only appears while a blocked tab is active.
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(
        find.byKey(const Key('terminal_header_keyboard_bar_toggle')),
        findsNothing,
      );

      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-2')),
      );
      await settleAppShell(tester, frames: 20);
      expect(workspace.activeSession?.effectiveActiveTabId, 't-2');
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-3')),
      );
      await settleAppShell(tester, frames: 20);
      expect(workspace.activeSession?.effectiveActiveTabId, 't-3');
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      await tester.tap(
        find.byKey(const ValueKey('wide-tab-row-mac-studio-t-1')),
      );
      await settleAppShell(tester, frames: 20);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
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

      // Open terminal, then Inbox from the slim rail: right drawer.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('workspace-inbox-button')),
        findsNothing,
      );
      await tester.tap(find.byKey(const ValueKey('wide-rail-inbox')));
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
      // Neither the compact Input line nor the embedded iPad one carries the
      // upload menu.
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
        findsNothing,
      );
      // Fit Width follows the theme preference (OFF by default) on both.
      expect(ws.workspace.activeSession!.autoResize, isFalse);

      // Grow back to tablet landscape: route is removed and terminal is embedded again.
      tester.view.physicalSize = ipadLandscape;
      await settleAppShell(tester, frames: 35);
      expect(tester.takeException(), isNull);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(
        find.byKey(const ValueKey('terminal_compose_upload_button')),
        findsNothing,
      );
      expect(
        ModalRoute.of(tester.element(find.byType(TerminalPage)))?.isFirst,
        isTrue,
      );
      expect(ws.workspace.activeSession, same(session));
      expect(ws.workspace.activeSession!.autoResize, isFalse);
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
        liveActivityController: liveActivityController,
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
    'iPad sidebar Web action opens the room Web hub in a right drawer that closes from its header',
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

      await tester.tap(find.byKey(const ValueKey('wide-sidebar-web-hub')));
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('wide-web-hub-drawer')), findsOneWidget);
      expect(find.byKey(kAdaptiveRightDrawerSurfaceKey), findsOneWidget);
      expect(find.byKey(const ValueKey('room-web-hub-view')), findsOneWidget);
      expect(find.byType(BottomSheet), findsNothing);

      await tester.tap(find.byKey(const ValueKey('wide-web-hub-drawer-close')));
      await settleAppShell(tester, frames: 25);
      expect(find.byKey(const ValueKey('wide-web-hub-drawer')), findsNothing);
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
        inboxRepository: inboxRepo,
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
    'iPad header attention pill jumps to the next blocked tab; the header has no search or close-pane action and the sidebar search opens the Quick Switcher',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final aux = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [
            TerminalTab(id: 't-1', title: 'shell', active: true),
            TerminalTab(
              id: 't-2',
              title: 'approve-deploy',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Run terraform apply?',
              ),
            ),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(aux),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(aux),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      final attention = find.byKey(const Key('terminal_header_attention'));
      expect(attention, findsOneWidget);
      expect(
        find.descendant(of: attention, matching: find.text('1 attention')),
        findsOneWidget,
      );
      await tester.tap(attention);
      await settleAppShell(tester, frames: 20);
      expect(workspace.activeSession?.effectiveActiveTabId, 't-2');

      expect(
        find.byKey(const Key('terminal_header_quick_switch')),
        findsNothing,
      );
      expect(find.byKey(const Key('terminal_header_close_pane')), findsNothing);
      expect(
        find.descendant(
          of: find.byType(TerminalHeader),
          matching: find.byIcon(Icons.search_rounded),
        ),
        findsNothing,
      );
      final search = find.byKey(const ValueKey('wide-sidebar-quick-switch'));
      expect(search, findsOneWidget);
      await tester.tap(search);
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('wide-quick-switcher-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad portrait header keeps two rows without overflow at 600, 744 and 834 beside the rail: the `node / tab` breadcrumb and the full route latency always show, 744 and 834 keep every action on the title row, and the 600 header folds Fit width, Input line and Files into an overflow menu',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = const Size(600, 900);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 8),
          link: TunnelLink.up,
        ),
      );
      addTearDown(route.dispose);
      final aux = ControllableAuxSession(
        route: route,
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [
            TerminalTab(id: 't-1', title: 'shell', active: true),
            TerminalTab(
              id: 't-2',
              title: 'approve-deploy',
              app: 'codex',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
            ),
          ],
        ),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(aux),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(aux),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      expect(find.byType(TerminalPage), findsOneWidget);
      final header = find.byType(TerminalHeader);
      final attention = find.byKey(const Key('terminal_header_attention'));
      final tabChip = find.byKey(const Key('terminal_header_tab_chip'));
      final title = find.byKey(const Key('terminal_header_title'));
      final overflow = find.byKey(const Key('terminal_header_overflow'));
      final routeBadge = find.descendant(
        of: header,
        matching: find.byType(TunnelRouteChip),
      );

      for (final (size, label) in const [
        (Size(600, 900), 'Direct · 8ms'),
        (Size(744, 1133), 'Direct · 8ms'),
        (Size(834, 1194), 'Direct · 8ms'),
        (Size(600, 900), 'Peer relay · 24ms'),
        (Size(834, 1194), 'Peer relay · 24ms'),
      ]) {
        route.value = label.startsWith('Direct')
            ? const TunnelRoute(
                kind: TunnelRouteKind.direct,
                rtt: Duration(milliseconds: 8),
                link: TunnelLink.up,
              )
            : const TunnelRoute(
                kind: TunnelRouteKind.peerRelay,
                rtt: Duration(milliseconds: 24),
                link: TunnelLink.up,
              );
        tester.view.physicalSize = size;
        await settleAppShell(tester, frames: 20);
        final reason = '$size $label';
        expect(tester.takeException(), isNull, reason: reason);
        expect(
          find.byKey(const ValueKey('wide-sidebar-rail-pane')),
          findsOneWidget,
          reason: reason,
        );
        expect(
          tester.getSize(header).width,
          size.width - WideSidebarRail.width,
          reason: reason,
        );
        // Two rows: the 48dp title row and the 18dp meta row.
        expect(tester.getSize(header).height, lessThanOrEqualTo(67.0));
        // The breadcrumb and the full route label (with its latency) are
        // never dropped to make room.
        expect(tabChip, findsOneWidget, reason: reason);
        expect(tester.widget<Text>(title).data, 'mac-studio');
        // The tab chip names the tab without a count badge.
        expect(
          find.byKey(const Key('terminal_header_tab_chip_count')),
          findsNothing,
          reason: reason,
        );
        expect(
          find.byKey(const Key('terminal_header_tab_chip_label')),
          findsOneWidget,
          reason: reason,
        );
        expect(
          find.descendant(of: routeBadge, matching: find.text(label)),
          findsOneWidget,
          reason: reason,
        );
        expect(attention, findsOneWidget, reason: reason);
        expect(tester.getSize(attention).width, greaterThanOrEqualTo(44.0));
        expect(
          find.byKey(const Key('terminal_header_node_web')),
          findsOneWidget,
        );
        expect(
          find.byKey(const Key('terminal_header_new_tab')),
          findsOneWidget,
        );
        // Search and close pane are not header actions.
        expect(
          find.byKey(const Key('terminal_header_quick_switch')),
          findsNothing,
        );
        expect(
          find.byKey(const Key('terminal_header_close_pane')),
          findsNothing,
        );
        // The route badge sits after the tab chip and before the actions.
        expect(
          tester.getRect(routeBadge).left,
          greaterThanOrEqualTo(tester.getRect(tabChip).right),
          reason: reason,
        );
        // The title cluster, attention pill and actions keep clear gaps, and
        // the last action stays off the window edge.
        expect(
          tester.getRect(attention).left,
          greaterThanOrEqualTo(tester.getRect(routeBadge).right + 12),
          reason: reason,
        );
        expect(
          tester.getRect(find.byKey(const Key('terminal_header_new_tab'))).left,
          greaterThanOrEqualTo(tester.getRect(attention).right + 8),
          reason: reason,
        );
        expect(
          tester.getRect(header).right -
              tester
                  .getRect(find.byKey(const Key('terminal_header_node_web')))
                  .right,
          greaterThanOrEqualTo(8.0),
          reason: reason,
        );
        if (size.width == 834) {
          expect(
            find.descendant(of: attention, matching: find.text('1 attention')),
            findsOneWidget,
          );
        } else {
          // Narrower portrait windows show the count-only attention pill.
          expect(
            find.descendant(of: attention, matching: find.text('1')),
            findsOneWidget,
          );
        }
        if (size.width != 600) {
          // 744 and 834 portrait keep every action on the title row.
          expect(overflow, findsNothing, reason: reason);
          expect(
            find.byKey(const Key('terminal_header_resize_toggle')),
            findsOneWidget,
          );
          expect(find.byTooltip('Files'), findsOneWidget);
        } else {
          // 600 portrait folds the secondary actions into the overflow menu.
          expect(overflow, findsOneWidget, reason: reason);
          expect(tester.getSize(overflow), const Size(44, 44));
          expect(
            find.byKey(const Key('terminal_header_resize_toggle')),
            findsNothing,
          );
          expect(find.byTooltip('Files'), findsNothing);
        }
      }

      // The 600 overflow menu exposes Fit width (with its state), Input line
      // and Files; picking Fit width toggles the preference.
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 8),
        link: TunnelLink.up,
      );
      tester.view.physicalSize = const Size(600, 900);
      await settleAppShell(tester, frames: 20);
      final session = workspace.activeSession!;
      expect(session.autoResize, isFalse);
      await tester.tap(overflow);
      await settleAppShell(tester, frames: 20);
      expect(find.text('Fit width: OFF (pan)'), findsOneWidget);
      expect(find.text('Hide input line'), findsOneWidget);
      expect(find.text('Files'), findsOneWidget);
      await tester.tap(
        find.byKey(const Key('terminal_header_overflow_fit_width')),
      );
      await settleAppShell(tester, frames: 20);
      expect(session.autoResize, isTrue);
      expect(tester.takeException(), isNull);

      // Docked landscape, sidebar expanded or collapsed to the rail, keeps
      // every action visible beside the breadcrumb and the route latency.
      tester.view.physicalSize = ipadLandscape;
      await settleAppShell(tester, frames: 20);
      expect(tester.takeException(), isNull);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(tabChip, findsOneWidget);
      expect(overflow, findsNothing);
      expect(
        find.descendant(of: routeBadge, matching: find.text('Direct · 8ms')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 20);
      expect(tester.takeException(), isNull);
      expect(
        find.byKey(const ValueKey('wide-sidebar-rail-pane')),
        findsOneWidget,
      );
      expect(tabChip, findsOneWidget);
      expect(overflow, findsNothing);
      expect(
        find.descendant(of: routeBadge, matching: find.text('Direct · 8ms')),
        findsOneWidget,
      );
    },
  );
  testWidgets(
    'collapsed docked iPad sidebar becomes a 56dp rail with a trailing hairline, node tiles, attention badge, inbox, quick switch, appearance and theme toggle',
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
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 12);

      final rail = find.byKey(const ValueKey('wide-sidebar-rail-pane'));
      expect(rail, findsOneWidget);
      expect(tester.getSize(rail).width, 56.0);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      // A 1px trailing hairline separates the rail from the terminal.
      final railDivider = tester.widget<Container>(
        find.byKey(const ValueKey('wide-rail-divider')),
      );
      final railBorder =
          (railDivider.decoration! as BoxDecoration).border! as Border;
      expect(railBorder.right.width, 1.0);
      expect(
        railBorder.right.color,
        AppPalette.tunn.hairlineFor(Brightness.light),
      );
      // Node tiles show two-letter initials, status, and attention count.
      expect(
        find.byKey(const ValueKey('wide-rail-node-mac-studio')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('wide-rail-node-linux-box')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: rail, matching: find.text('MA')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('wide-rail-node-attention-mac-studio')),
        findsOneWidget,
      );

      // Tapping a node tile opens its terminal.
      await tester.tap(find.byKey(const ValueKey('wide-rail-node-linux-box')));
      await settleAppShell(tester, frames: 20);
      expect(ws.workspace.activeSession?.host.name, 'linux-box');
      expect(find.byType(TerminalPage), findsOneWidget);

      // Rail inbox opens the right drawer.
      await tester.tap(find.byKey(const ValueKey('wide-rail-inbox')));
      await settleAppShell(tester, frames: 20);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('wide-inbox-drawer-close')));
      await settleAppShell(tester, frames: 20);

      // Rail search opens the Quick Switcher.
      await tester.tap(find.byKey(const ValueKey('wide-rail-quick-switch')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('wide-quick-switcher-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      // Rail appearance opens the wide Appearance dialog.
      await tester.tap(find.byKey(const ValueKey('wide-rail-appearance')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      // The quick theme toggle writes the opposite ThemeMode.
      await tester.tap(find.byKey(const ValueKey('wide-rail-theme-toggle')));
      await settleAppShell(tester, frames: 10);
      expect(themeController.themeMode, ThemeMode.dark);

      // Tapping the rail toggle expands the full sidebar again.
      await tester.tap(
        find.descendant(
          of: rail,
          matching: find.byKey(const ValueKey('wide-sidebar-toggle')),
        ),
      );
      await settleAppShell(tester, frames: 12);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(rail, findsNothing);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad terminal header carries the active node web action (not the sidebar node rows), opens its port chooser, and drops it when the node goes offline',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final client = FakeRoomClient(info: sampleRoom);
      final roomController = await readyRoomController(client: client);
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

      // Sidebar node rows carry no web action.
      for (final name in const ['mac-studio', 'linux-box']) {
        expect(find.byKey(ValueKey('wide-node-web-$name')), findsNothing);
        expect(
          find.descendant(
            of: find.byKey(ValueKey('wide-node-row-$name')),
            matching: find.byIcon(Icons.public_rounded),
          ),
          findsNothing,
        );
      }

      final web = find.byKey(const Key('terminal_header_node_web'));
      expect(
        find.descendant(of: find.byType(TerminalHeader), matching: web),
        findsOneWidget,
      );
      expect(
        tester
            .widget<IconButton>(
              find.descendant(of: web, matching: find.byType(IconButton)),
            )
            .tooltip,
        'Open web service on mac-studio',
      );

      // The header action runs the real node web flow: the port chooser.
      await tester.tap(web);
      await settleAppShell(tester, frames: 20);
      expect(find.byType(BrowserPortSheet), findsOneWidget);
      expect(
        tester
            .widget<BrowserPortSheet>(find.byType(BrowserPortSheet))
            .node
            .name,
        'mac-studio',
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 20);
      expect(find.byType(BrowserPortSheet), findsNothing);

      // The slim rail (docked collapsed) keeps the header web action.
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 12);
      expect(
        find.byKey(const ValueKey('wide-sidebar-rail-pane')),
        findsOneWidget,
      );
      expect(web, findsOneWidget);

      // The active node going offline removes the header web action.
      client.info = const RoomInfo(
        room: 'dev-room',
        self: 'jue',
        nodes: [
          RoomNode(
            name: 'mac-studio',
            status: NodeStatus.offline,
            platform: 'darwin/arm64',
          ),
          RoomNode(
            name: 'linux-box',
            status: NodeStatus.online,
            platform: 'linux/amd64',
          ),
        ],
      );
      await roomController.refresh();
      await settleAppShell(tester, frames: 20);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(web, findsNothing);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'iPad portrait overlay keeps a stable slim rail: its toggle opens the overlay over it, its node tiles switch nodes, and Inbox, Quick Switch, Appearance and the theme toggle work',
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
      // No terminal yet: the portrait sidebar is inline and there is no rail.
      final rail = find.byKey(const ValueKey('wide-sidebar-rail-pane'));
      expect(rail, findsNothing);
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 20);

      expect(
        find.byKey(const ValueKey('shell-layout-tabletOverlay')),
        findsOneWidget,
      );
      expect(rail, findsOneWidget);
      expect(tester.getSize(rail).width, WideSidebarRail.width);
      // The rail supplies the sidebar toggle and Inbox: no header nav cluster.
      expect(
        find.byKey(const ValueKey('workspace-inbox-button')),
        findsNothing,
      );
      expect(
        find.descendant(
          of: find.byType(TerminalHeader),
          matching: find.byKey(const ValueKey('wide-sidebar-toggle')),
        ),
        findsNothing,
      );
      expect(find.byKey(const Key('terminal_header_node_web')), findsOneWidget);
      expect(
        tester
            .renderObject<RenderParagraph>(
              find.byKey(const Key('terminal_header_title')),
            )
            .didExceedMaxLines,
        isFalse,
      );

      // The rail toggle opens the overlay over the rail without moving it or
      // the terminal; the scrim closes it again.
      final railRect = tester.getRect(rail);
      final terminalRect = tester.getRect(find.byType(TerminalPage));
      await tester.tap(
        find.descendant(
          of: rail,
          matching: find.byKey(const ValueKey('wide-sidebar-toggle')),
        ),
      );
      await settleAppShell(tester, frames: 15);
      final overlay = find.byKey(const ValueKey('tablet-sidebar-overlay'));
      expect(overlay, findsOneWidget);
      expect(tester.getRect(rail), railRect);
      expect(tester.getRect(find.byType(TerminalPage)), terminalRect);
      expect(tester.getRect(overlay).left, 0);
      await tester.tap(find.byKey(const ValueKey('tablet-sidebar-scrim')));
      await settleAppShell(tester, frames: 15);
      expect(overlay, findsNothing);

      // Rail node tiles switch the active node.
      await tester.tap(find.byKey(const ValueKey('wide-rail-node-linux-box')));
      await settleAppShell(tester, frames: 20);
      expect(ws.workspace.activeSession?.host.name, 'linux-box');
      expect(rail, findsOneWidget);
      expect(overlay, findsNothing);

      // Rail Inbox opens the right drawer.
      await tester.tap(find.byKey(const ValueKey('wide-rail-inbox')));
      await settleAppShell(tester, frames: 20);
      expect(find.byKey(const ValueKey('wide-inbox-drawer')), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('wide-inbox-drawer-close')));
      await settleAppShell(tester, frames: 20);

      // Rail search opens the Quick Switcher.
      await tester.tap(find.byKey(const ValueKey('wide-rail-quick-switch')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('wide-quick-switcher-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      // Rail appearance opens the wide Appearance dialog.
      await tester.tap(find.byKey(const ValueKey('wide-rail-appearance')));
      await settleAppShell(tester, frames: 20);
      expect(
        find.byKey(const ValueKey('appearance-wide-dialog')),
        findsOneWidget,
      );
      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await settleAppShell(tester, frames: 10);

      // The quick theme toggle writes the opposite ThemeMode.
      await tester.tap(find.byKey(const ValueKey('wide-rail-theme-toggle')));
      await settleAppShell(tester, frames: 10);
      expect(themeController.themeMode, ThemeMode.dark);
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

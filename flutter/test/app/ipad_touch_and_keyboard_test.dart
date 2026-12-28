import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/shell_bottom_nav_bar.dart';
import 'package:tunn_app/app/wide_workspace_sidebar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_pane.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';

import '../support/core_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  const sampleRoom = RoomInfo(
    room: 'dev-room',
    self: 'jue',
    nodes: [
      RoomNode(
        name: 'offline-pi',
        status: NodeStatus.offline,
        platform: 'linux/arm64',
      ),
      RoomNode(
        name: 'mac-studio',
        status: NodeStatus.online,
        platform: 'darwin/arm64',
        note: 'desk',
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
        note: 'build host',
      ),
    ],
  );

  const ipadLandscape = Size(1194, 834);
  const ipadPortrait = Size(834, 1194);
  const softKeyboardHeight = 320.0;

  /// An iPad (`TargetPlatform.iOS`) theme controller. Input line and the
  /// virtual keyboard bar are explicitly enabled as a test fixture; the iPad
  /// tablet product default for the virtual keyboard bar is OFF (compact
  /// phones and iPad Slide Over always keep it).
  Future<ThemeController> ipadThemeController({
    bool inputLineMode = true,
    bool showKeyboardBar = true,
  }) async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.tunn,
          terminalInputLineMode: inputLineMode,
          terminalShowKeyboardBar: showKeyboardBar,
        ),
      ),
    );
    await controller.load();
    return controller;
  }

  List<String> sentStrings(ControllableAuxSession session) => [
    for (final chunk in session.sent) utf8.decode(chunk, allowMalformed: true),
  ];

  void useIosPlatform() {
    debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
    addTearDown(() => debugDefaultTargetPlatformOverride = null);
  }

  testWidgets(
    'iPad orientation switch 1194x834 <-> 834x1194 keeps the terminal embedded and stateful while the sidebar switches docked <-> overlay',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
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
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(auxSession),
        workspaceController: workspace,
        themeController: themeController,
      );

      // Landscape: 2-column wide layout (sidebar + inline workspace), no
      // mobile bottom nav bar.
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(find.byType(ShellBottomNavBar), findsNothing);

      // Open mac-studio inline and focus its second tab.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(find.byType(ShellBottomNavBar), findsNothing);

      final session = workspace.activeSession!;
      expect(session.host.name, 'mac-studio');
      // iPad has no wide tab bar: the docked sidebar's leaf switches tabs,
      // while the header keeps its `node / tab` breadcrumb chip.
      expect(find.byKey(const Key('terminal_header_tab_chip')), findsOneWidget);
      await tester.tap(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-2')),
      );
      await settleAppShell(tester, frames: 15);
      expect(session.effectiveActiveTabId, 't-2');
      expect(auxSession.selectedTabs, contains('t-2'));

      final terminalState = tester.state(find.byType(TerminalPage));

      // Rotate to portrait (tabletOverlay): the sidebar becomes an overlay and
      // closes while the terminal stays embedded beside the 56dp slim rail,
      // which carries the sidebar toggle and Inbox instead of the header;
      // no bottom nav.
      tester.view.physicalSize = ipadPortrait;
      await settleAppShell(tester, frames: 25);

      expect(tester.takeException(), isNull);
      expect(find.byType(ShellBottomNavBar), findsNothing);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(tester.state(find.byType(TerminalPage)), same(terminalState));
      final rail = find.byKey(const ValueKey('wide-sidebar-rail-pane'));
      expect(rail, findsOneWidget);
      expect(tester.getSize(rail).width, WideSidebarRail.width);
      expect(
        tester.getSize(find.byType(TerminalPage)).width,
        ipadPortrait.width - WideSidebarRail.width,
      );
      expect(
        find.descendant(
          of: rail,
          matching: find.byKey(const ValueKey('wide-sidebar-toggle')),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: rail,
          matching: find.byKey(const ValueKey('wide-rail-inbox')),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byType(TerminalHeader),
          matching: find.byKey(const ValueKey('wide-sidebar-toggle')),
        ),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('workspace-inbox-button')),
        findsNothing,
      );
      // The active session, tab, and room survive the layout swap.
      expect(workspace.activeSession, same(session));
      expect(workspace.activeSession!.host.name, 'mac-studio');
      expect(workspace.activeSession!.effectiveActiveTabId, 't-2');
      expect(roomController.room?.room, 'dev-room');

      // With the sidebar floating, the header names the current tab.
      expect(find.byKey(const Key('terminal_header_tab_chip')), findsOneWidget);

      // Tap the rail toggle to open the sidebar overlay; it slides over the
      // rail, which stays put, so the terminal does not reflow.
      final railRect = tester.getRect(rail);
      final terminalRect = tester.getRect(find.byType(TerminalPage));
      await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('tablet-sidebar-overlay')),
        findsOneWidget,
      );
      expect(tester.state(find.byType(TerminalPage)), same(terminalState));
      expect(tester.getRect(rail), railRect);
      expect(tester.getRect(find.byType(TerminalPage)), terminalRect);

      // Rotate back to landscape (tabletDocked): the sidebar returns inline and
      // the embedded terminal keeps the same State object.
      tester.view.physicalSize = ipadLandscape;
      await settleAppShell(tester, frames: 25);

      expect(tester.takeException(), isNull);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(find.byType(ShellBottomNavBar), findsNothing);
      expect(find.byType(TerminalPage), findsOneWidget);
      expect(tester.state(find.byType(TerminalPage)), same(terminalState));
      expect(workspace.activeSession, same(session));
      expect(workspace.activeSession!.effectiveActiveTabId, 't-2');
      expect(find.byKey(const Key('terminal_header_tab_chip')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-2')),
        findsOneWidget,
      );
    },
  );

  testWidgets(
    'pure touch flow on wide iPad: Inbox drawer open/close, sidebar collapse/expand with unread badge, tab close + new tab, and touch-enabled TerminalSurface',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final auxSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [
            TerminalTab(
              id: 't-1',
              title: 'fix-layout',
              app: 'claude',
              active: true,
              status: AgentStatus(state: AgentState.working),
            ),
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
        FakeTerminalRepository.immediate(auxSession),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(auxSession),
        workspaceController: workspace,
        themeController: themeController,
      );

      // 1. Inbox Right Drawer opens on touch and dismisses via its close button.
      final inboxEntry = find.byKey(const ValueKey('wide-sidebar-inbox-entry'));
      final drawerFinder = find.byKey(const ValueKey('wide-inbox-drawer'));
      await tester.tap(inboxEntry);
      await settleAppShell(tester, frames: 20);
      expect(drawerFinder, findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('wide-inbox-drawer-close')));
      await settleAppShell(tester, frames: 20);
      expect(drawerFinder, findsNothing);

      // Re-open and dismiss by tapping the scrim outside the drawer.
      await tester.tap(inboxEntry);
      await settleAppShell(tester, frames: 20);
      expect(drawerFinder, findsOneWidget);
      await tester.tapAt(const Offset(120, 400));
      await settleAppShell(tester, frames: 20);
      expect(drawerFinder, findsNothing);
      expect(tester.takeException(), isNull);

      // 2. Open the terminal inline so the collapsed sidebar toggle lands in
      // TerminalHeader.
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);
      expect(find.byType(TerminalPage), findsOneWidget);

      final toggleFinder = find.byKey(const ValueKey('wide-sidebar-toggle'));
      expect(
        find.descendant(
          of: find.byType(WideWorkspaceSidebar),
          matching: toggleFinder,
        ),
        findsOneWidget,
      );

      await tester.tap(toggleFinder);
      await settleAppShell(tester, frames: 12);
      expect(find.byType(WideWorkspaceSidebar), findsNothing);
      // Docked collapse leaves a 56dp slim rail holding the toggle, Inbox
      // badge and one-tap node tiles; the header gains the current-tab chip
      // instead of a duplicate nav cluster.
      final rail = find.byKey(const ValueKey('wide-sidebar-rail-pane'));
      expect(rail, findsOneWidget);
      expect(tester.getSize(rail).width, 56.0);
      expect(find.descendant(of: rail, matching: toggleFinder), findsOneWidget);
      expect(find.byKey(const Key('terminal_header_tab_chip')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('wide-rail-inbox-badge')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('workspace-inbox-button')),
        findsNothing,
      );

      await tester.tap(find.descendant(of: rail, matching: toggleFinder));
      await settleAppShell(tester, frames: 12);
      expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
      expect(rail, findsNothing);
      expect(
        find.byKey(const ValueKey('workspace-inbox-button')),
        findsNothing,
      );

      // 3. iPad manages tabs from the sidebar: no wide tab bar (and no All
      // tabs entry); the blocked inactive leaf swipes left to close after
      // a confirmation, and the header `+` opens the new-tab dialog.
      expect(find.byKey(const Key('terminalTabCountButton')), findsNothing);
      final blockedLeaf = find.byKey(
        const ValueKey('wide-agent-row-mac-studio-t-2'),
      );
      expect(blockedLeaf, findsOneWidget);
      await tester.drag(blockedLeaf, const Offset(-260, 0));
      await settleAppShell(tester, frames: 15);
      expect(
        find.byKey(const ValueKey('wide-close-tab-dialog')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(const ValueKey('wide-close-tab-confirm')));
      await settleAppShell(tester, frames: 30);
      expect(
        auxSession.tabCalls.any(
          (call) => call.$1 == TerminalTabAction.close && call.$2 == 't-2',
        ),
        isTrue,
      );
      expect(blockedLeaf, findsNothing);
      expect(
        find.byKey(const ValueKey('wide-agent-row-mac-studio-t-1')),
        findsOneWidget,
      );

      // Tapping the header + opens the wide new-tab dialog; its close button
      // dismisses.
      final newTabButton = find.byKey(const Key('terminal_header_new_tab'));
      expect(tester.getSize(newTabButton).width, greaterThanOrEqualTo(44.0));
      expect(tester.getSize(newTabButton).height, greaterThanOrEqualTo(44.0));
      await tester.tap(newTabButton);
      await settleAppShell(tester, frames: 20);
      expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
      final dialogClose = find.byKey(
        const ValueKey('terminalTabSelectorCloseDialog'),
      );
      expect(tester.getSize(dialogClose).width, greaterThanOrEqualTo(44.0));
      expect(tester.getSize(dialogClose).height, greaterThanOrEqualTo(44.0));
      await tester.tap(dialogClose);
      await settleAppShell(tester, frames: 20);
      expect(find.byKey(terminalNewTabViewKey), findsNothing);

      // 4. iPad keeps touch selection handles, the floating selection toolbar,
      // and the soft-keyboard bridge, and honors the keyboard bar preference.
      expect(find.byType(TerminalSurface), findsOneWidget);
      final vtView = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vtView.hardwareKeyboardOnly, isFalse);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'wide iPad soft keyboard in Input-line mode shrinks TerminalPane cleanly, keeps the shortcut strip and input line above the keyboard, and submits CJK text',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final auxSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [TerminalTab(id: 't-1', title: 'shell', active: true)],
        ),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(auxSession),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController();

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(auxSession),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);

      expect(find.byType(TerminalComposeInputBar), findsOneWidget);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(find.byType(TextField), findsOneWidget);

      final paneWithKeyboardDown = tester.getSize(find.byType(TerminalPane));
      final rowsWithKeyboardDown = workspace.activeSession!.terminal.rows;
      expect(
        tester
            .widget<VtTerminalView>(find.byType(VtTerminalView))
            .keyboardInset,
        0.0,
      );

      // Simulate the iPadOS soft keyboard rising.
      tester.view.viewInsets = const FakeViewPadding(
        bottom: softKeyboardHeight,
      );
      await settleAppShell(tester, frames: 15);

      expect(tester.takeException(), isNull);
      final paneWithKeyboardUp = tester.getSize(find.byType(TerminalPane));
      expect(
        paneWithKeyboardDown.height - paneWithKeyboardUp.height,
        closeTo(softKeyboardHeight, 1.0),
      );
      // The keyboard inset reaches the terminal so the remote PTY row count is
      // not shrunk by the keyboard.
      expect(
        tester
            .widget<VtTerminalView>(find.byType(VtTerminalView))
            .keyboardInset,
        softKeyboardHeight,
      );
      expect(workspace.activeSession!.terminal.rows, rowsWithKeyboardDown);

      // The compose bar sits above the keyboard; the shortcut strip stays below
      // it within the resized pane.
      final keyboardTop = ipadLandscape.height - softKeyboardHeight;
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(
        tester.getBottomLeft(find.byType(TerminalComposeInputBar)).dy,
        lessThanOrEqualTo(keyboardTop + 0.5),
      );

      // Typing through the simulated soft keyboard into the compose field and
      // submitting sends the UTF-8 text then Enter.
      await tester.tap(find.byType(TextField));
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);
      tester.testTextInput.enterText('你好 world');
      await tester.pump();
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller?.text,
        '你好 world',
      );

      await tester.tap(find.byTooltip('Send'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 200));
      expect(sentStrings(auxSession), ['你好 world', '\r']);
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'wide iPad soft keyboard in Raw Terminal mode (Input line OFF) delivers ASCII and CJK bytes without overflow or duplicates',
    (tester) async {
      useIosPlatform();
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final roomController = await readyRoomController(info: sampleRoom);
      addTearDown(roomController.dispose);
      final auxSession = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          cwd: '/home/dev/app',
          tabs: [TerminalTab(id: 't-1', title: 'shell', active: true)],
        ),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(auxSession),
      );
      addTearDown(workspace.dispose);
      final themeController = await ipadThemeController(
        inputLineMode: false,
        showKeyboardBar: true,
      );

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: FakeTerminalRepository.immediate(auxSession),
        workspaceController: workspace,
        themeController: themeController,
      );
      await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
      await settleAppShell(tester, frames: 15);

      expect(find.byType(TerminalComposeInputBar), findsNothing);
      expect(find.byType(TextField), findsNothing);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(
        tester.widget<VtTerminalView>(find.byType(VtTerminalView)).readOnly,
        isFalse,
      );

      // Simulate the iPadOS soft keyboard rising.
      tester.view.viewInsets = const FakeViewPadding(
        bottom: softKeyboardHeight,
      );
      await settleAppShell(tester, frames: 15);
      expect(tester.takeException(), isNull);

      expect(
        tester
            .widget<VtTerminalView>(find.byType(VtTerminalView))
            .keyboardInset,
        softKeyboardHeight,
      );

      // Focus the raw terminal so the VtTextInput soft-keyboard bridge is up.
      await tester.tap(find.byType(TerminalSurface));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      tester.testTextInput.enterText('ls -la');
      await tester.pump();
      expect(sentStrings(auxSession), ['ls -la']);

      tester.testTextInput.enterText('测试');
      await tester.pump();
      expect(sentStrings(auxSession), ['ls -la', '测试']);
      expect(tester.takeException(), isNull);
    },
  );
}

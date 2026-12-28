import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/rendering.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/wide_workspace_sidebar.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/domain/terminal_tab_display.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header_badge.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../support/core_doubles.dart';
import '../support/terminal_doubles.dart';
import 'app_shell_test_support.dart';

void main() {
  const plainRoom = RoomInfo(
    room: 'dev-room',
    self: 'jue',
    nodes: [
      RoomNode(
        name: 'mac-studio',
        status: NodeStatus.online,
        platform: 'darwin/arm64',
      ),
      RoomNode(
        name: 'linux-box',
        status: NodeStatus.online,
        platform: 'linux/amd64',
        agents: [
          RoomAgent(
            tab: 'a-1',
            title: 'build',
            app: 'claude',
            status: AgentStatus(state: AgentState.working),
          ),
        ],
      ),
    ],
  );

  const ipadLandscape = Size(1194, 834);
  const ipadPortrait = Size(834, 1194);

  void useIosPlatform() {
    debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
    addTearDown(() => debugDefaultTargetPlatformOverride = null);
  }

  Future<ThemeController> ipadThemeController() async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        const ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.tunn,
        ),
      ),
    );
    await controller.load();
    return controller;
  }

  ControllableAuxSession plainTabsAux() => ControllableAuxSession(
    state: const TermState(
      muxer: 'herdr',
      cwd: '/home/dev/app',
      tabs: [
        TerminalTab(id: 't-1', title: 'shell', active: true),
        TerminalTab(id: 't-2', title: 'logs'),
      ],
    ),
  );

  Future<TerminalWorkspaceController> mountIpadShell(
    WidgetTester tester, {
    required Size size,
    required ControllableAuxSession auxSession,
    RoomInfo room = plainRoom,
  }) async {
    useIosPlatform();
    tester.view.physicalSize = size;
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);
    final roomController = await readyRoomController(info: room);
    addTearDown(roomController.dispose);
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(auxSession),
    );
    addTearDown(workspace.dispose);
    await mountAppShell(
      tester,
      roomController: roomController,
      terminalRepository: FakeTerminalRepository.immediate(auxSession),
      workspaceController: workspace,
      themeController: await ipadThemeController(),
    );
    await tester.tap(find.byKey(const ValueKey('wide-node-row-mac-studio')));
    await settleAppShell(tester, frames: 15);
    expect(find.byType(TerminalPage), findsOneWidget);
    return workspace;
  }

  Future<TerminalSessionController> connectedSession(
    ControllableAuxSession aux, {
    String node = 'mac-studio',
  }) async {
    final session = TerminalSessionController(
      host: RoomTarget(
        id: 'tunn.room.node.$node',
        name: node,
        host: node,
        port: 22,
        username: 'jue',
      ),
      repository: FakeTerminalRepository.immediate(aux),
    );
    addTearDown(session.dispose);
    await session.connect();
    return session;
  }

  Future<void> pumpTouchSidebar(
    WidgetTester tester, {
    required RoomController roomController,
    required TerminalSessionController session,
    VoidCallback? onNewTab,
    VoidCallback? onDismissRequested,
    VoidCallback? onOpenRoomInfo,
    VoidCallback? onOpenWebHub,
    int activeWebTabCount = 0,
    ValueChanged<RoomNode>? onNewTabForNode,
    double height = 800,
    double width = 320,
    Brightness brightness = Brightness.light,
    double bottomPadding = 0,
  }) async {
    tester.view.physicalSize = Size(800, height);
    tester.view.devicePixelRatio = 1.0;
    tester.view.padding = FakeViewPadding(bottom: bottomPadding);
    addTearDown(tester.view.reset);
    await tester.pumpWidget(
      MaterialApp(
        theme: ThemeData(brightness: brightness),
        home: Scaffold(
          body: Align(
            alignment: Alignment.centerLeft,
            child: SizedBox(
              width: width,
              child: WideWorkspaceSidebar(
                controller: roomController,
                hasOpenWork: () => false,
                palette: AppPalette.tunn,
                inboxCount: 0,
                onOpenInbox: () {},
                onOpenTerminal: (_, _) {},
                onOpenAppearance: () {},
                onOpenRoomInfo: onOpenRoomInfo ?? () {},
                onOpenWebHub: onOpenWebHub,
                activeWebTabCount: activeWebTabCount,
                onDisconnect: () {},
                activeSession: session,
                onNewTab: onNewTab,
                onDismissRequested: onDismissRequested,
                onNewTabForNode: onNewTabForNode,
              ),
            ),
          ),
        ),
      ),
    );
    await tester.pump();
  }

  bool closed(ControllableAuxSession aux, String id) => aux.tabCalls.any(
    (call) => call.$1 == TerminalTabAction.close && call.$2 == id,
  );

  group('iPad header and shell', () {
    testWidgets(
      'docked iPad has no phone tab bar or All tabs entry; the header keeps its current-tab breadcrumb chip with the sidebar docked or hidden and the chip re-docks it on the active leaf',
      (tester) async {
        final aux = plainTabsAux();
        await mountIpadShell(tester, size: ipadLandscape, auxSession: aux);

        expect(find.byKey(const Key('terminalTabCountButton')), findsNothing);
        // Wider touch sidebar docks at 320dp by default.
        expect(
          tester.getSize(find.byKey(const ValueKey('wide-sidebar-pane'))).width,
          320.0,
        );
        // The docked expanded sidebar keeps the header's `node / tab`
        // breadcrumb.
        expect(
          find.byKey(const Key('terminal_header_tab_chip')),
          findsOneWidget,
        );
        expect(
          find.byKey(const Key('terminal_header_new_tab')),
          findsOneWidget,
        );

        // Hide the sidebar: the chip still names the current tab.
        await tester.tap(find.byKey(const ValueKey('wide-sidebar-toggle')));
        await settleAppShell(tester, frames: 12);
        expect(find.byType(WideWorkspaceSidebar), findsNothing);
        final chip = find.byKey(const Key('terminal_header_tab_chip'));
        expect(chip, findsOneWidget);
        expect(
          find.descendant(of: chip, matching: find.text('shell')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: chip,
            matching: find.byKey(const Key('terminal_header_tab_chip_count')),
          ),
          findsNothing,
        );
        expect(tester.getSize(chip).height, greaterThanOrEqualTo(44.0));
        // The chip never offers an inline close.
        expect(
          find.descendant(of: chip, matching: find.byIcon(Icons.close_rounded)),
          findsNothing,
        );

        // Tapping the chip docks the sidebar again with the active leaf
        // selected, and never opens the All tabs panel.
        await tester.tap(chip);
        await settleAppShell(tester, frames: 15);
        expect(find.byType(WideWorkspaceSidebar), findsOneWidget);
        expect(find.byKey(terminalTabSelectorKey), findsNothing);
        expect(
          find.byKey(const Key('terminal_header_tab_chip')),
          findsOneWidget,
        );
        final semantics = tester.ensureSemantics();
        expect(
          tester.getSemantics(
            find.byKey(const ValueKey('wide-tab-row-mac-studio-t-1')),
          ),
          containsSemantics(isSelected: true),
        );
        semantics.dispose();
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'portrait iPad: the chip floats a 340dp overlay sidebar, tapping the active leaf returns to the terminal, swipe-closing keeps the overlay open, and the New tab row closes it before opening the new-tab dialog',
      (tester) async {
        final aux = plainTabsAux();
        final workspace = await mountIpadShell(
          tester,
          size: ipadPortrait,
          auxSession: aux,
        );
        final session = workspace.activeSession!;
        final overlay = find.byKey(const ValueKey('tablet-sidebar-overlay'));
        final chip = find.byKey(const Key('terminal_header_tab_chip'));
        expect(chip, findsOneWidget);

        await tester.tap(chip);
        await settleAppShell(tester, frames: 15);
        expect(overlay, findsOneWidget);
        expect(tester.getSize(overlay).width, 340.0);

        // Tapping the current tab's leaf closes the overlay without a switch.
        final selectsBefore = aux.selectedTabs.length;
        await tester.tap(
          find.byKey(const ValueKey('wide-tab-row-mac-studio-t-1')),
        );
        await settleAppShell(tester, frames: 15);
        expect(overlay, findsNothing);
        expect(aux.selectedTabs.length, selectsBefore);
        expect(session.effectiveActiveTabId, 't-1');

        // A plain idle inactive leaf swipes away with no confirmation, and
        // the overlay stays open.
        await tester.tap(chip);
        await settleAppShell(tester, frames: 15);
        await tester.drag(
          find.byKey(const ValueKey('wide-tab-row-mac-studio-t-2')),
          const Offset(-240, 0),
        );
        await settleAppShell(tester, frames: 30);
        expect(
          find.byKey(const ValueKey('wide-close-tab-dialog')),
          findsNothing,
        );
        expect(closed(aux, 't-2'), isTrue);
        expect(
          find.byKey(const ValueKey('wide-tab-row-mac-studio-t-2')),
          findsNothing,
        );
        expect(overlay, findsOneWidget);

        // The active node's inline `+` closes the overlay, then opens the
        // new-tab dialog.
        final newTabButton = find.byKey(
          const ValueKey('wide-node-new-tab-mac-studio'),
        );
        expect(newTabButton, findsOneWidget);
        expect(tester.getSize(newTabButton).height, greaterThanOrEqualTo(44.0));
        await tester.tap(newTabButton);
        await settleAppShell(tester);
        expect(overlay, findsNothing);
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'the chip ellipsizes a long tab name instead of overflowing a 600dp portrait header, keeping a readable label and no count badge',
      (tester) async {
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title:
                    'an-extremely-long-agent-tab-title-that-cannot-fit-anywhere',
                app: 'claude',
                active: true,
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
              TerminalTab(id: 't-2', title: 'logs'),
            ],
          ),
        );
        await mountIpadShell(
          tester,
          size: const Size(600, 900),
          auxSession: aux,
        );
        final chip = find.byKey(const Key('terminal_header_tab_chip'));
        expect(chip, findsOneWidget);
        expect(
          find.descendant(
            of: chip,
            matching: find.byKey(const Key('terminal_header_tab_chip_status')),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: chip,
            matching: find.byKey(const Key('terminal_header_tab_chip_count')),
          ),
          findsNothing,
        );
        // The label keeps a readable width instead of collapsing to an
        // ellipsis beside the icon and dot.
        expect(
          tester
              .getSize(find.byKey(const Key('terminal_header_tab_chip_label')))
              .width,
          greaterThanOrEqualTo(48.0),
        );
        expect(
          tester.getRect(chip).right,
          lessThanOrEqualTo(
            tester
                .getRect(find.byKey(const Key('terminal_header_new_tab')))
                .left,
          ),
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'iPad header + is a 44x44 New tab action that opens the new-tab flow',
      (tester) async {
        await mountIpadShell(
          tester,
          size: ipadLandscape,
          auxSession: plainTabsAux(),
        );
        final plus = find.byKey(const Key('terminal_header_new_tab'));
        expect(
          find.descendant(of: find.byType(TerminalHeader), matching: plus),
          findsOneWidget,
        );
        expect(tester.getSize(plus), const Size(44, 44));
        expect(find.byTooltip('New tab'), findsOneWidget);
        await tester.tap(plus);
        await settleAppShell(tester);
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
      },
    );

    testWidgets(
      'the route badge and current-tab badge draw same-height pills centered on the title row with even spacing, and the tab chip keeps a 44dp tap target',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.direct,
            rtt: Duration(milliseconds: 1),
            link: TunnelLink.up,
          ),
        );
        addTearDown(route.dispose);
        final aux = ControllableAuxSession(
          route: route,
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title: 'coding',
                app: 'pi',
                active: true,
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(id: 't-2', title: 'logs'),
            ],
          ),
        );
        final session = await connectedSession(aux, node: 'device-1776');
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: ListenableBuilder(
                listenable: session,
                builder: (context, _) => TerminalHeader(
                  session: session,
                  palette: AppPalette.tunn,
                  brightness: Brightness.light,
                  onBack: () {},
                  showBackButton: false,
                  onRevealTabInSidebar: () {},
                  onNewTab: () {},
                ),
              ),
            ),
          ),
        );
        await tester.pump();

        final routeChip = find.byType(TunnelRouteChip);
        final tabChip = find.byKey(const Key('terminal_header_tab_chip'));
        expect(
          find.descendant(of: routeChip, matching: find.text('Direct · 1ms')),
          findsOneWidget,
        );
        // A healthy route badge is not tappable.
        expect(
          find.descendant(of: routeChip, matching: find.byType(InkWell)),
          findsNothing,
        );
        expect(
          find.descendant(
            of: tabChip,
            matching: find.byKey(const Key('terminal_header_tab_chip_status')),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: tabChip,
            matching: find.byKey(const Key('terminal_header_tab_chip_count')),
          ),
          findsNothing,
        );

        final routePill = tester.getRect(
          find.descendant(
            of: routeChip,
            matching: find.byType(TerminalHeaderBadge),
          ),
        );
        final tabPill = tester.getRect(
          find.descendant(
            of: tabChip,
            matching: find.byType(TerminalHeaderBadge),
          ),
        );
        final title = tester.getRect(find.text('device-1776'));
        final slash = tester.getRect(
          find.descendant(
            of: find.byType(TerminalHeader),
            matching: find.text('/'),
          ),
        );
        expect(routePill.height, TerminalHeaderBadge.height);
        expect(tabPill.height, TerminalHeaderBadge.height);
        expect(tabPill.center.dy, closeTo(routePill.center.dy, 0.01));
        expect(routePill.center.dy, closeTo(title.center.dy, 0.5));
        // iPad breadcrumb: node / current tab [route pill].
        expect(slash.left - title.right, closeTo(7, 0.5));
        expect(
          tabPill.left - slash.right,
          closeTo(TerminalHeaderBadge.gap, 0.5),
        );
        expect(
          routePill.left - tabPill.right,
          closeTo(TerminalHeaderBadge.gap, 0.5),
        );
        expect(tester.getSize(tabChip).height, greaterThanOrEqualTo(44.0));
        expect(
          tester
              .getSize(
                find.descendant(
                  of: find.byType(TerminalHeader),
                  matching: find.byType(TerminalMetaRow),
                ),
              )
              .height,
          18.0,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'the iPad header node web action shows only with a callback on iPad, names the node in its tooltip and opens the web flow',
      (tester) async {
        final aux = plainTabsAux();
        final session = await connectedSession(aux);
        useIosPlatform();
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        Future<void> pumpHeader(Size size, VoidCallback? onOpenNodeWeb) async {
          tester.view.physicalSize = size;
          await tester.pumpWidget(
            MaterialApp(
              home: Scaffold(
                body: TerminalHeader(
                  session: session,
                  palette: AppPalette.tunn,
                  brightness: Brightness.light,
                  onBack: () {},
                  showBackButton: false,
                  onOpenNodeWeb: onOpenNodeWeb,
                ),
              ),
            ),
          );
          await tester.pump();
        }

        final web = find.byKey(const Key('terminal_header_node_web'));
        var opened = 0;
        await pumpHeader(ipadLandscape, () => opened++);
        expect(web, findsOneWidget);
        expect(
          tester
              .widget<IconButton>(
                find.descendant(of: web, matching: find.byType(IconButton)),
              )
              .tooltip,
          'Open web service on mac-studio',
        );
        expect(tester.getSize(web).width, greaterThanOrEqualTo(44.0));
        expect(tester.getSize(web).height, greaterThanOrEqualTo(44.0));
        await tester.tap(web);
        await tester.pump();
        expect(opened, 1);

        // No callback (the node is offline): no button.
        await pumpHeader(ipadLandscape, null);
        expect(web, findsNothing);

        // Phones keep the node web action on the Room page, not the header.
        await pumpHeader(const Size(390, 844), () => opened++);
        expect(web, findsNothing);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'the iPad header always shows the `node / tab` breadcrumb and the full route latency from 1366 landscape down to 600 portrait, ellipsizing a long node name and tab label, with no search, close-pane or count badge, and folding secondary actions into an overflow menu only below a 640dp title row (600 portrait)',
      (tester) async {
        final route = ValueNotifier<TunnelRoute?>(null);
        addTearDown(route.dispose);
        final aux = ControllableAuxSession(
          route: route,
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title: 'refactor-the-terminal-header-breadcrumb-layout',
                app: 'claude',
                active: true,
                status: AgentStatus(state: AgentState.working),
              ),
              TerminalTab(id: 't-2', title: 'logs'),
            ],
          ),
        );
        final session = await connectedSession(aux, node: 'mbp');
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final tabChip = find.byKey(const Key('terminal_header_tab_chip'));
        final title = find.byKey(const Key('terminal_header_title'));
        final routeChip = find.byType(TunnelRouteChip);
        final overflow = find.byKey(const Key('terminal_header_overflow'));
        const direct = TunnelRoute(
          kind: TunnelRouteKind.direct,
          rtt: Duration(milliseconds: 8),
          link: TunnelLink.up,
        );
        const peerRelay = TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 24),
          link: TunnelLink.up,
        );
        // Header widths: 1194 landscape beside the expanded 320dp sidebar
        // (874) and the 56dp rail (1138), 1366 landscape beside the rail
        // (1310), then 834 / 820 / 768 / 744 / 600 portrait beside the rail.
        for (final width in const [
          1310.0,
          1138.0,
          874.0,
          778.0,
          764.0,
          712.0,
          688.0,
          544.0,
        ]) {
          for (final attentionCount in const [0, 1]) {
            for (final (tunnelRoute, label) in const [
              (direct, 'Direct · 8ms'),
              (peerRelay, 'Peer relay · 24ms'),
            ]) {
              route.value = tunnelRoute;
              await tester.pumpWidget(
                MaterialApp(
                  home: Scaffold(
                    body: Align(
                      alignment: Alignment.topLeft,
                      child: SizedBox(
                        width: width,
                        child: ListenableBuilder(
                          listenable: session,
                          builder: (context, _) => TerminalHeader(
                            session: session,
                            palette: AppPalette.tunn,
                            brightness: Brightness.light,
                            onBack: () {},
                            showBackButton: false,
                            onRevealTabInSidebar: () {},
                            onNewTab: () {},
                            onToggleAutoResize: () {},
                            onToggleKeyboardCompose: () {},
                            onOpenFiles: () {},
                            onOpenNodeWeb: () {},
                            attentionCount: attentionCount,
                            onTapAttention: () {},
                          ),
                        ),
                      ),
                    ),
                  ),
                ),
              );
              await tester.pump();
              final reason = 'width $width, attention $attentionCount, $label';
              expect(tester.takeException(), isNull, reason: reason);
              // The breadcrumb and the full route label are never dropped.
              expect(tabChip, findsOneWidget, reason: reason);
              expect(title, findsOneWidget, reason: reason);
              final routeText = find.descendant(
                of: routeChip,
                matching: find.text(label),
              );
              expect(routeText, findsOneWidget, reason: reason);
              // The route label keeps its natural width (never clipped).
              final routeParagraph = tester.renderObject<RenderParagraph>(
                routeText,
              );
              expect(
                routeParagraph.size.width,
                greaterThanOrEqualTo(
                  routeParagraph.getMaxIntrinsicWidth(double.infinity) - 0.01,
                ),
                reason: reason,
              );
              expect(
                tester.getSize(tabChip).width,
                lessThanOrEqualTo(200.0),
                reason: reason,
              );
              // New tab and web stay on the title row at every width; the
              // 600 portrait header folds the rest into the menu. Search and
              // close pane are not header actions.
              for (final key in const [
                'terminal_header_new_tab',
                'terminal_header_node_web',
              ]) {
                expect(find.byKey(Key(key)), findsOneWidget, reason: reason);
                expect(
                  tester.getSize(find.byKey(Key(key))),
                  const Size(44, 44),
                );
              }
              for (final key in const [
                'terminal_header_quick_switch',
                'terminal_header_close_pane',
                'terminal_header_tab_chip_count',
              ]) {
                expect(find.byKey(Key(key)), findsNothing, reason: reason);
              }
              if (width < 600) {
                expect(overflow, findsOneWidget, reason: reason);
                expect(tester.getSize(overflow), const Size(44, 44));
                expect(
                  find.byKey(const Key('terminal_header_resize_toggle')),
                  findsNothing,
                );
                expect(find.byTooltip('Files'), findsNothing);
                expect(find.byTooltip('Input line'), findsNothing);
              } else {
                expect(overflow, findsNothing, reason: reason);
                expect(
                  find.byKey(const Key('terminal_header_resize_toggle')),
                  findsOneWidget,
                );
                expect(find.byTooltip('Files'), findsOneWidget);
                expect(find.byTooltip('Input line'), findsOneWidget);
              }
              // Title, tab chip, route badge and the trailing actions never
              // overlap.
              expect(
                tester.getRect(tabChip).left,
                greaterThanOrEqualTo(tester.getRect(title).right),
                reason: reason,
              );
              expect(
                tester.getRect(routeChip).left,
                greaterThanOrEqualTo(tester.getRect(tabChip).right),
                reason: reason,
              );
              final firstAction = attentionCount > 0
                  ? find.byKey(const Key('terminal_header_attention'))
                  : find.byKey(const Key('terminal_header_new_tab'));
              expect(
                tester.getRect(firstAction).left,
                greaterThanOrEqualTo(tester.getRect(routeChip).right),
                reason: reason,
              );
              if (width >= 1138) {
                // Roomy headers keep the long tab label readable, ellipsized
                // at the chip cap beside its status dot.
                expect(
                  tester
                      .renderObject<RenderParagraph>(
                        find.byKey(const Key('terminal_header_tab_chip_label')),
                      )
                      .didExceedMaxLines,
                  isTrue,
                  reason: reason,
                );
                expect(
                  find.byKey(const Key('terminal_header_tab_chip_status')),
                  findsOneWidget,
                  reason: reason,
                );
                expect(
                  tester.renderObject<RenderParagraph>(title).didExceedMaxLines,
                  isFalse,
                  reason: reason,
                );
              }
            }
          }
        }

        // The narrow overflow menu keeps Fit width, Input line and Files
        // reachable, labelled with their current state.
        var fitWidthToggles = 0;
        var inputLineToggles = 0;
        var filesOpened = 0;
        route.value = direct;
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Align(
                alignment: Alignment.topLeft,
                child: SizedBox(
                  width: 544,
                  child: TerminalHeader(
                    session: session,
                    palette: AppPalette.tunn,
                    brightness: Brightness.light,
                    onBack: () {},
                    showBackButton: false,
                    onRevealTabInSidebar: () {},
                    onNewTab: () {},
                    autoResize: true,
                    onToggleAutoResize: () => fitWidthToggles++,
                    inputLineActive: true,
                    onToggleKeyboardCompose: () => inputLineToggles++,
                    onOpenFiles: () => filesOpened++,
                    onOpenNodeWeb: () {},
                    attentionCount: 1,
                    onTapAttention: () {},
                  ),
                ),
              ),
            ),
          ),
        );
        await tester.pump();
        for (final (itemKey, itemLabel) in const [
          ('terminal_header_overflow_fit_width', 'Fit width: ON'),
          ('terminal_header_overflow_input_line', 'Hide input line'),
          ('terminal_header_overflow_files', 'Files'),
        ]) {
          await tester.tap(overflow);
          await tester.pumpAndSettle();
          final item = find.byKey(Key(itemKey));
          expect(item, findsOneWidget);
          expect(
            find.descendant(of: item, matching: find.text(itemLabel)),
            findsOneWidget,
          );
          expect(tester.getSize(item).height, greaterThanOrEqualTo(44.0));
          await tester.tap(item);
          await tester.pumpAndSettle();
        }
        expect(fitWidthToggles, 1);
        expect(inputLineToggles, 1);
        expect(filesOpened, 1);
        expect(tester.takeException(), isNull);
      },
    );
    testWidgets(
      'a Resuming route badge keeps the shared pill height inside a 44dp tap target',
      (tester) async {
        var taps = 0;
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Center(
                child: SizedBox(
                  height: 48,
                  child: Row(
                    mainAxisSize: MainAxisSize.min,
                    children: [
                      TunnelRouteChip(
                        route: const TunnelRoute(
                          kind: TunnelRouteKind.direct,
                          rtt: Duration(milliseconds: 1),
                          link: TunnelLink.down,
                        ),
                        palette: AppPalette.tunn,
                        brightness: Brightness.dark,
                        onTap: () => taps++,
                      ),
                    ],
                  ),
                ),
              ),
            ),
          ),
        );
        final chip = find.byType(TunnelRouteChip);
        expect(
          find.descendant(of: chip, matching: find.text('Resuming')),
          findsOneWidget,
        );
        expect(
          tester
              .getSize(
                find.descendant(of: chip, matching: find.byType(InkWell)),
              )
              .height,
          greaterThanOrEqualTo(44.0),
        );
        expect(
          tester
              .getSize(
                find.descendant(
                  of: chip,
                  matching: find.byType(TerminalHeaderBadge),
                ),
              )
              .height,
          TerminalHeaderBadge.height,
        );
        await tester.tap(chip);
        expect(taps, 1);
      },
    );

    testWidgets(
      'cached leaves of a previously focused node are neither closable nor swipeable',
      (tester) async {
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin',
            ),
            RoomNode(
              name: 'linux-box',
              status: NodeStatus.online,
              platform: 'linux',
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final macAux = plainTabsAux();
        final linuxAux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'n-1', title: 'build', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.mapped({
          'mac-studio': macAux,
          'linux-box': linuxAux,
        }, byName: true);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: repo,
          workspaceController: workspace,
          themeController: await ipadThemeController(),
        );
        await tester.tap(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
        );
        await settleAppShell(tester, frames: 15);
        await tester.tap(find.byKey(const ValueKey('wide-node-row-linux-box')));
        await settleAppShell(tester, frames: 15);
        expect(workspace.activeSession?.host.name, 'linux-box');

        final cachedLeaf = find.byKey(
          const ValueKey('wide-tab-row-mac-studio-t-2'),
        );
        expect(cachedLeaf, findsOneWidget);
        expect(
          find.descendant(of: cachedLeaf, matching: find.byType(Dismissible)),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-leaf-close-mac-studio-t-1')),
          findsNothing,
        );
        // Every online node offers its inline `+`, focused or not.
        expect(
          find.byKey(const ValueKey('wide-node-new-tab-mac-studio')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-new-tab-linux-box')),
          findsOneWidget,
        );
        await tester.drag(cachedLeaf, const Offset(-240, 0));
        await settleAppShell(tester, frames: 20);
        expect(closed(macAux, 't-2'), isFalse);
        expect(cachedLeaf, findsOneWidget);
      },
    );

    testWidgets(
      'a non-active node `+` focuses that node and opens the new-tab flow on its own session',
      (tester) async {
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin',
            ),
            RoomNode(
              name: 'linux-box',
              status: NodeStatus.online,
              platform: 'linux',
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final macAux = plainTabsAux();
        final linuxAux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'n-1', title: 'build', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.mapped({
          'mac-studio': macAux,
          'linux-box': linuxAux,
        }, byName: true);
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: repo,
          workspaceController: workspace,
          themeController: await ipadThemeController(),
        );
        await tester.tap(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
        );
        await settleAppShell(tester, frames: 15);
        expect(workspace.activeSession?.host.name, 'mac-studio');

        // Before any terminal of linux-box is open, its row already offers
        // the `+`; tapping it must not add a tab to the mac-studio session.
        final linuxPlus = find.byKey(
          const ValueKey('wide-node-new-tab-linux-box'),
        );
        expect(linuxPlus, findsOneWidget);
        await tester.tap(linuxPlus);
        await settleAppShell(tester, frames: 30);

        expect(workspace.activeSession?.host.name, 'linux-box');
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        expect(
          tester
              .widget<TerminalTabSelectorSheet>(
                find.byType(TerminalTabSelectorSheet),
              )
              .session
              .host
              .name,
          'linux-box',
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'a node `+` tapped while its session is still connecting waits, then opens the new-tab flow once connected',
      (tester) async {
        useIosPlatform();
        tester.view.physicalSize = ipadLandscape;
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final linuxConnect = Completer<SshTerminalSession>();
        final repo = FakeTerminalRepository.callback(
          (host, _, _) => host.name == 'linux-box'
              ? linuxConnect.future
              : Future<SshTerminalSession>.value(plainTabsAux()),
        );
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        await mountAppShell(
          tester,
          roomController: roomController,
          terminalRepository: repo,
          workspaceController: workspace,
          themeController: await ipadThemeController(),
        );

        await tester.tap(
          find.byKey(const ValueKey('wide-node-new-tab-linux-box')),
        );
        await settleAppShell(tester, frames: 15);
        final session = workspace.activeSession;
        expect(session?.host.name, 'linux-box');
        expect(session!.isConnected, isFalse);
        expect(find.byKey(terminalNewTabViewKey), findsNothing);

        linuxConnect.complete(
          ControllableAuxSession(
            state: const TermState(
              muxer: 'herdr',
              tabs: [TerminalTab(id: 'n-1', title: 'build', active: true)],
            ),
          ),
        );
        await settleAppShell(tester, frames: 30);
        expect(session.isConnected, isTrue);
        expect(find.byKey(terminalNewTabViewKey), findsOneWidget);
        expect(
          tester
              .widget<TerminalTabSelectorSheet>(
                find.byType(TerminalTabSelectorSheet),
              )
              .session,
          same(session),
        );
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('touch WideWorkspaceSidebar tab management', () {
    ControllableAuxSession mixedAux() => ControllableAuxSession(
      state: const TermState(
        muxer: 'herdr',
        cwd: '/home/dev/app',
        tabs: [
          TerminalTab(
            id: 't-1',
            title: 'fix',
            app: 'claude',
            active: true,
            status: AgentStatus(state: AgentState.working),
          ),
          TerminalTab(id: 't-2', title: 'zsh'),
          TerminalTab(
            id: 't-3',
            title: 'deploy',
            app: 'codex',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
            ),
          ),
          TerminalTab(
            id: 't-4',
            title: 'tests',
            app: 'claude',
            status: AgentStatus(state: AgentState.done),
          ),
          TerminalTab(
            id: 't-5',
            title: 'notes',
            app: 'claude',
            status: AgentStatus(state: AgentState.idle),
          ),
        ],
      ),
    );

    testWidgets(
      'every live leaf is closable by swipe with no inline close button; closing a working active tab asks first and Cancel keeps it',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = mixedAux();
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );

        for (final id in ['t-1', 't-2', 't-3', 't-4', 't-5']) {
          expect(
            find.byKey(ValueKey('wide-leaf-close-mac-studio-$id')),
            findsNothing,
          );
          expect(
            find.byKey(ValueKey('wide-leaf-dismiss-mac-studio-$id')),
            findsOneWidget,
          );
        }
        // Touch leaves are >= 44dp tall.
        expect(
          tester
              .getSize(
                find.byKey(const ValueKey('wide-tab-row-mac-studio-t-2')),
              )
              .height,
          greaterThanOrEqualTo(44.0),
        );

        final activeLeaf = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-1'),
        );
        await tester.drag(activeLeaf, const Offset(-240, 0));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-close-tab-dialog')),
          findsOneWidget,
        );
        expect(find.text('Close tab?'), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('wide-close-tab-cancel')));
        await tester.pumpAndSettle();
        expect(closed(aux, 't-1'), isFalse);
        expect(activeLeaf, findsOneWidget);

        // Long press offers the same close action without relying on swipe.
        await tester.longPress(activeLeaf);
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('wide-leaf-menu-close-mac-studio-t-1')),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-close-tab-dialog')),
          findsOneWidget,
        );
        await tester.tap(find.byKey(const ValueKey('wide-close-tab-confirm')));
        await tester.pumpAndSettle();
        expect(closed(aux, 't-1'), isTrue);
        expect(activeLeaf, findsNothing);
      },
    );

    testWidgets(
      'inactive live leaves swipe left to close: an idle shell closes at once, a blocked agent asks first, and a failed close bounces back with a toast',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = mixedAux();
        final session = await connectedSession(aux);
        var dismissCount = 0;
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onDismissRequested: () => dismissCount++,
        );

        final shellLeaf = find.byKey(
          const ValueKey('wide-tab-row-mac-studio-t-2'),
        );
        await tester.drag(shellLeaf, const Offset(-240, 0));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-close-tab-dialog')),
          findsNothing,
        );
        expect(closed(aux, 't-2'), isTrue);
        expect(shellLeaf, findsNothing);
        // Swipe-closing never dismisses an overlay sidebar.
        expect(dismissCount, 0);

        final blockedLeaf = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-3'),
        );
        await tester.drag(blockedLeaf, const Offset(-240, 0));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-close-tab-dialog')),
          findsOneWidget,
        );
        expect(find.textContaining('waiting for your input'), findsOneWidget);
        await tester.tap(find.byKey(const ValueKey('wide-close-tab-cancel')));
        await tester.pumpAndSettle();
        expect(closed(aux, 't-3'), isFalse);
        expect(blockedLeaf, findsOneWidget);

        // A refused close rolls the optimistic removal back and toasts.
        aux.failTabActions = true;
        final doneLeaf = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-4'),
        );
        await tester.drag(doneLeaf, const Offset(-240, 0));
        await tester.pumpAndSettle();
        expect(closed(aux, 't-4'), isTrue);
        expect(doneLeaf, findsOneWidget);
        expect(find.textContaining('Could not close'), findsWidgets);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets('closing the last tab asks for confirmation', (tester) async {
      final roomController = await readyRoomController(info: plainRoom);
      addTearDown(roomController.dispose);
      final aux = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 'only', title: 'shell', active: true)],
        ),
      );
      final session = await connectedSession(aux);
      await pumpTouchSidebar(
        tester,
        roomController: roomController,
        session: session,
      );
      await tester.drag(
        find.byKey(const ValueKey('wide-tab-row-mac-studio-only')),
        const Offset(-240, 0),
      );
      await tester.pumpAndSettle();
      expect(find.text('Close last tab?'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('wide-close-tab-confirm')));
      await tester.pumpAndSettle();
      expect(closed(aux, 'only'), isTrue);
    });

    testWidgets(
      'pending placeholders and room-only agents of other nodes cannot be closed or swiped',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = plainTabsAux()..holdTabActions = true;
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        // A new tab whose reply has not landed yet is a pending placeholder.
        final newTab = session.newTab();
        await tester.pump();
        final pending = session.tabs.firstWhere(
          (tab) => TerminalSessionController.isPendingTabId(tab.id),
        );
        final pendingLeaf = find.byKey(
          ValueKey('wide-tab-row-mac-studio-${pending.id}'),
        );
        expect(pendingLeaf, findsOneWidget);
        expect(
          find.descendant(of: pendingLeaf, matching: find.byType(Dismissible)),
          findsNothing,
        );
        expect(
          find.descendant(
            of: pendingLeaf,
            matching: find.byIcon(Icons.close_rounded),
          ),
          findsNothing,
        );

        final roomAgentLeaf = find.byKey(
          const ValueKey('wide-agent-row-linux-box-a-1'),
        );
        expect(roomAgentLeaf, findsOneWidget);
        expect(
          find.descendant(
            of: roomAgentLeaf,
            matching: find.byType(Dismissible),
          ),
          findsNothing,
        );
        await tester.drag(roomAgentLeaf, const Offset(-240, 0));
        await tester.pumpAndSettle();
        expect(roomAgentLeaf, findsOneWidget);
        expect(
          aux.tabCalls.where((c) => c.$1 == TerminalTabAction.close),
          isEmpty,
        );

        aux.releaseAllTabActions();
        await newTab;
      },
    );

    testWidgets(
      'the active node row carries a 44x44 inline + instead of a separate New tab row, calls onNewTab and dismisses an overlay first',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: TermState(
            muxer: 'herdr',
            tabs: [
              for (var i = 0; i < 10; i++)
                TerminalTab(id: 'b-$i', title: 'shell $i', active: i == 0),
            ],
          ),
        );
        final session = await connectedSession(aux);
        final calls = <String>[];
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onNewTab: () => calls.add('new'),
          onDismissRequested: () => calls.add('dismiss'),
        );

        final scroller = find.byKey(
          const ValueKey('wide-node-tabs-scroll-mac-studio'),
        );
        // The touch active node's list gets about 5.5 50dp rows, a little
        // more room than the 250dp default.
        expect(tester.getSize(scroller).height, closeTo(275.0, 0.5));
        final nodeRow = find.byKey(const ValueKey('wide-node-row-mac-studio'));
        final plus = find.byKey(const ValueKey('wide-node-new-tab-mac-studio'));
        expect(plus, findsOneWidget);
        expect(find.descendant(of: nodeRow, matching: plus), findsOneWidget);
        expect(find.descendant(of: scroller, matching: plus), findsNothing);
        expect(find.text('New tab'), findsNothing);
        final plusSize = tester.getSize(plus);
        expect(plusSize.width, greaterThanOrEqualTo(44.0));
        expect(plusSize.height, greaterThanOrEqualTo(44.0));
        final rowTop = tester.getTopLeft(plus).dy;
        await tester.drag(
          find.descendant(
            of: scroller,
            matching: find.byType(SingleChildScrollView),
          ),
          const Offset(0, -200),
        );
        await tester.pumpAndSettle();
        expect(tester.getTopLeft(plus).dy, rowTop);
        expect(find.bySemanticsLabel('New tab on mac-studio'), findsOneWidget);

        await tester.tap(plus);
        await tester.pump();
        expect(calls, ['dismiss', 'new']);

        // Collapsing the active node keeps the `+` on the node row instead of
        // inserting/removing a separate row in the tree.
        await tester.tap(
          find.byKey(const ValueKey('wide-node-toggle-mac-studio')),
        );
        await tester.pumpAndSettle();
        expect(find.descendant(of: nodeRow, matching: plus), findsOneWidget);
      },
    );

    testWidgets(
      'the active leaf scrolls itself into view when the sidebar mounts and when the active tab changes',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: TermState(
            muxer: 'herdr',
            tabs: [
              for (var i = 0; i < 12; i++)
                TerminalTab(id: 'b-$i', title: 'shell $i', active: i == 11),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        await tester.pumpAndSettle();
        final scroller = find.byKey(
          const ValueKey('wide-node-tabs-scroll-mac-studio'),
        );
        final scrollerRect = tester.getRect(scroller);
        Rect leafRect(String id) =>
            tester.getRect(find.byKey(ValueKey('wide-tab-row-mac-studio-$id')));

        final last = leafRect('b-11');
        expect(last.top, greaterThanOrEqualTo(scrollerRect.top - 0.5));
        expect(last.bottom, lessThanOrEqualTo(scrollerRect.bottom + 0.5));

        // Switching to the first tab (e.g. from a shortcut) reveals it.
        await session.selectTab('b-0');
        await tester.pumpAndSettle();
        final first = leafRect('b-0');
        expect(first.top, greaterThanOrEqualTo(scrollerRect.top - 0.5));
        expect(first.bottom, lessThanOrEqualTo(scrollerRect.bottom + 0.5));
      },
    );

    testWidgets(
      'status dots share one language: blocked solid, working ring, done soft solid, idle none; a touch node summarizes blocked agents even while expanded',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final session = await connectedSession(mixedAux());
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        AgentStatusDot dot(String id) => tester.widget<AgentStatusDot>(
          find.byKey(ValueKey('wide-leaf-status-mac-studio-$id')),
        );
        const palette = AppPalette.tunn;
        const brightness = Brightness.light;

        expect(dot('t-1').outlined, isTrue);
        expect(
          dot('t-1').color,
          agentStatusDotColor(AgentState.working, palette, brightness),
        );
        // Blocked agents draw the labelled blocked pill instead of a bare dot.
        final blockedPill = tester.widget<TunnStatusPill>(
          find.byKey(const ValueKey('wide-leaf-status-mac-studio-t-3')),
        );
        expect(blockedPill.label, 'Blocked');
        expect(
          blockedPill.color,
          agentStatusColor(AgentState.blocked, palette, brightness),
        );
        expect(dot('t-4').outlined, isFalse);
        expect(
          dot('t-4').color,
          agentStatusDotColor(AgentState.done, palette, brightness),
        );
        expect(
          find.byKey(const ValueKey('wide-leaf-status-mac-studio-t-5')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-leaf-status-mac-studio-t-2')),
          findsNothing,
        );

        // Expanded node still carries the blocked count.
        final attention = find.byKey(
          const ValueKey('wide-node-attention-mac-studio'),
        );
        expect(attention, findsOneWidget);
        expect(
          find.descendant(of: attention, matching: find.text('1')),
          findsOneWidget,
        );
        // Touch chevron and web targets are >= 44dp.
        final toggle = find.byKey(
          const ValueKey('wide-node-toggle-mac-studio'),
        );
        expect(tester.getSize(toggle).width, greaterThanOrEqualTo(44.0));
        expect(tester.getSize(toggle).height, greaterThanOrEqualTo(44.0));
      },
    );

    testWidgets(
      'a generic `Pi` tab with a status message reads the phone tab title in the sidebar, the header chip and the tablet and phone tab selectors, with no `Pi ·` prefix or `#N` ordinal',
      (tester) async {
        useIosPlatform();
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin/arm64',
              agents: [
                RoomAgent(
                  tab: 'p-4',
                  title: 'Pi',
                  app: 'pi',
                  cwd: '~/coding/tunn',
                  cwdLabel: 'tunn',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 'z-1', title: 'zsh', cwdLabel: 'api'),
              TerminalTab(id: 'z-2', title: 'zsh', cwdLabel: 'web'),
              TerminalTab(
                id: 'p-3',
                title: 'Pi',
                app: 'pi',
                cwd: '~/coding/web',
                cwdLabel: 'web',
                status: AgentStatus(state: AgentState.done),
              ),
              TerminalTab(
                id: 'p-4',
                title: 'Pi',
                app: 'pi',
                cwd: '~/coding/tunn',
                cwdLabel: 'tunn',
                active: true,
                status: AgentStatus(
                  state: AgentState.working,
                  msg: 'pi title 扩展安装',
                ),
              ),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        void expectLeaf(String key, String text) => expect(
          find.descendant(
            of: find.byKey(ValueKey(key)),
            matching: find.text(text),
          ),
          findsOneWidget,
        );
        expectLeaf('wide-agent-row-mac-studio-p-4', 'pi title 扩展安装');
        // No message: the generic title falls back to the folder.
        expectLeaf('wide-agent-row-mac-studio-p-3', 'web');
        // Same-named shell tabs keep their own title and location line.
        expectLeaf('wide-tab-row-mac-studio-z-1', 'zsh');
        expectLeaf('wide-tab-row-mac-studio-z-1', 'api');
        expectLeaf('wide-tab-row-mac-studio-z-2', 'zsh');
        expect(find.textContaining('Pi ·'), findsNothing);
        expect(find.textContaining('#'), findsNothing);
        expect(find.textContaining(' · api'), findsNothing);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: ListenableBuilder(
                listenable: session,
                builder: (context, _) => TerminalHeader(
                  session: session,
                  palette: AppPalette.tunn,
                  brightness: Brightness.light,
                  onBack: () {},
                  showBackButton: false,
                  onRevealTabInSidebar: () {},
                ),
              ),
            ),
          ),
        );
        expect(
          tester
              .widget<Text>(
                find.byKey(const Key('terminal_header_tab_chip_label')),
              )
              .data,
          'pi title 扩展安装',
        );
        expect(find.textContaining('Pi #'), findsNothing);

        Future<void> expectTabSelectorRows(Size window) async {
          tester.view.physicalSize = window;
          await tester.pumpWidget(
            MaterialApp(
              // A fresh navigator per window, so the previous sheet is gone.
              key: ValueKey(window),
              home: Scaffold(
                body: Builder(
                  builder: (context) => TextButton(
                    onPressed: () => showTerminalTabSelector(
                      context: context,
                      session: session,
                      palette: AppPalette.tunn,
                      brightness: Brightness.light,
                    ),
                    child: const Text('Tabs'),
                  ),
                ),
              ),
            ),
          );
          await tester.tap(find.text('Tabs'));
          await tester.pumpAndSettle();
          for (final (id, text) in [
            ('p-4', 'pi title 扩展安装'),
            ('p-3', 'web'),
            ('z-1', 'zsh'),
            ('z-2', 'zsh'),
          ]) {
            expect(
              find.descendant(
                of: find.byKey(terminalTabRowKey(id)),
                matching: find.text(text),
              ),
              findsOneWidget,
              reason: '$id on $window',
            );
          }
          expect(find.textContaining('Pi ·'), findsNothing);
          expect(find.textContaining('#'), findsNothing);
          expect(find.textContaining('zsh · '), findsNothing);
        }

        // iPad (tablet window) and iPhone (compact window) alike.
        await expectTabSelectorRows(const Size(1194, 834));
        await expectTabSelectorRows(const Size(390, 844));
      },
    );

    testWidgets(
      'a live tab with no status of its own reads its own fields in the sidebar like the header chip, never the room agent status, message or age',
      (tester) async {
        useIosPlatform();
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin/arm64',
              agents: [
                RoomAgent(
                  tab: 'p-4',
                  title: 'Pi',
                  app: 'pi',
                  cwd: '~/coding/tunn',
                  cwdLabel: 'tunn',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                    msg: 'room agent message',
                    since: '2020-01-01T00:00:00Z',
                  ),
                ),
              ],
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-4',
                title: 'Pi',
                app: 'pi',
                cwd: '~/coding/tunn',
                cwdLabel: 'tunn',
                active: true,
              ),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        final expectedTitle = resolveTerminalTabDisplay(
          session.tabs.single,
        ).primaryText;
        expect(expectedTitle, 'tunn');
        final leaf = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-p-4'),
        );
        expect(
          find.descendant(of: leaf, matching: find.text(expectedTitle)),
          findsOneWidget,
        );
        expect(find.textContaining('room agent message'), findsNothing);
        expect(
          find.byKey(const ValueKey('wide-leaf-status-mac-studio-p-4')),
          findsNothing,
        );
        expect(find.textContaining('Blocked'), findsNothing);

        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: ListenableBuilder(
                listenable: session,
                builder: (context, _) => TerminalHeader(
                  session: session,
                  palette: AppPalette.tunn,
                  brightness: Brightness.light,
                  onBack: () {},
                  showBackButton: false,
                  onRevealTabInSidebar: () {},
                ),
              ),
            ),
          ),
        );
        expect(
          tester
              .widget<Text>(
                find.byKey(const Key('terminal_header_tab_chip_label')),
              )
              .data,
          expectedTitle,
        );
      },
    );

    testWidgets(
      'leaves span the expanded node group card symmetrically with aligned icons, reading spine, tail metadata and no inline close button',
      (tester) async {
        const longTitle =
            'an-extremely-long-shell-tab-title-that-wants-the-full-sidebar';
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title: 'fix',
                app: 'claude',
                active: true,
                status: AgentStatus(state: AgentState.idle),
              ),
              TerminalTab(id: 't-2', title: longTitle),
            ],
          ),
        );
        final session = await connectedSession(aux);

        Rect pillOf(Finder row) => tester.getRect(
          find.descendant(of: row, matching: find.byType(InkWell)).first,
        );
        const nodeGroup = ValueKey('wide-node-group-mac-studio');

        for (final sidebarWidth in [300.0, 340.0]) {
          await pumpTouchSidebar(
            tester,
            roomController: roomController,
            session: session,
            width: sidebarWidth,
            onNewTab: () {},
          );
          final nodeRow = find.byKey(
            const ValueKey('wide-node-row-mac-studio'),
          );
          final nodeRect = tester.getRect(nodeRow);
          final nodeIcon = tester.getRect(
            find.descendant(
              of: nodeRow,
              matching: find.byIcon(Icons.computer_rounded),
            ),
          );
          final nodeLabel = tester.getRect(find.text('mac-studio'));
          final activeRow = find.byKey(
            const ValueKey('wide-agent-row-mac-studio-t-1'),
          );
          final longRow = find.byKey(
            const ValueKey('wide-tab-row-mac-studio-t-2'),
          );
          final plus = find.byKey(
            const ValueKey('wide-node-new-tab-mac-studio'),
          );

          // Expanded node wraps its header and leaves in one soft group card.
          expect(find.byKey(nodeGroup), findsOneWidget);
          final groupRect = tester.getRect(find.byKey(nodeGroup));
          expect(groupRect.left, closeTo(nodeRect.left, 0.5));
          expect(groupRect.right, closeTo(nodeRect.right, 0.5));

          // Touch node rows end in the inline + and the 44x48 disclosure
          // target; the node web action lives in the terminal header.
          final toggle = find.byKey(
            const ValueKey('wide-node-toggle-mac-studio'),
          );
          expect(tester.getSize(toggle).width, greaterThanOrEqualTo(44.0));
          expect(tester.getSize(toggle).height, greaterThanOrEqualTo(44.0));
          expect(tester.getRect(toggle).right, closeTo(nodeRect.right, 0.5));
          expect(
            find.byKey(const ValueKey('wide-node-web-mac-studio')),
            findsNothing,
          );
          expect(plus, findsOneWidget);
          expect(find.descendant(of: nodeRow, matching: plus), findsOneWidget);
          expect(tester.getSize(plus).width, greaterThanOrEqualTo(44.0));
          expect(tester.getSize(plus).height, greaterThanOrEqualTo(44.0));
          expect(
            tester.getRect(plus).right,
            closeTo(tester.getRect(toggle).left, 0.5),
          );
          expect(nodeLabel.left - nodeRect.left, closeTo(40.0, 0.5));

          // No separate New tab row.
          expect(find.text('New tab'), findsNothing);

          // Leaf pills sit inside the expanded group card with an 8dp inset
          // on both sides (the header hairline's 8..W-8 run and the node
          // icon well's leading edge), while bare 15dp icons sit at 17..32dp
          // (stepped inward from the node's icon well and right-aligned with
          // it).
          final hairline = tester.getRect(
            find.byKey(const ValueKey('wide-node-divider-mac-studio')),
          );
          for (final (row, leadingIcon) in [
            (activeRow, find.byType(AgentHarnessIcon)),
            (longRow, find.byIcon(Icons.terminal_rounded)),
          ]) {
            final pill = pillOf(row);
            expect(pill.left - nodeRect.left, closeTo(8.0, 0.5));
            expect(nodeRect.right - pill.right, closeTo(8.0, 0.5));
            expect(pill.left, closeTo(hairline.left, 0.5));
            expect(pill.right, closeTo(hairline.right, 0.5));
            expect(pill.height, greaterThanOrEqualTo(44.0));
            final swipeClip = tester.widget<ClipRRect>(
              find.descendant(of: row, matching: find.byType(ClipRRect)).first,
            );
            expect(swipeClip.borderRadius, BorderRadius.circular(8));
            final icon = tester.getRect(
              find.descendant(of: row, matching: leadingIcon).first,
            );
            expect(icon.left, greaterThan(nodeIcon.left));
            expect(icon.left - nodeRect.left, closeTo(17.0, 0.5));
            expect(icon.right - nodeRect.left, closeTo(32.0, 0.5));
          }
          // Child labels align on the node title's 40dp reading spine without
          // overhanging left of the node title, reclaiming full width.
          final label = tester.getRect(
            find.descendant(of: longRow, matching: find.byType(Text)),
          );
          expect(label.left, closeTo(nodeLabel.left, 0.5));
          expect(label.left - nodeRect.left, closeTo(40.0, 0.5));
          expect(label.width, greaterThanOrEqualTo(sidebarWidth - 80));

          // The last leaf pill sits 8dp above the group card's bottom edge,
          // matching its 8dp side insets.
          expect(groupRect.bottom - pillOf(longRow).bottom, closeTo(8.0, 0.5));

          // Live rows have no persistent close button; all are swipeable.
          expect(
            find.byKey(const ValueKey('wide-leaf-close-mac-studio-t-1')),
            findsNothing,
          );
          expect(
            find.byKey(const ValueKey('wide-leaf-close-mac-studio-t-2')),
            findsNothing,
          );
          expect(
            find.byKey(const ValueKey('wide-leaf-dismiss-mac-studio-t-1')),
            findsOneWidget,
          );
          expect(
            find.byKey(const ValueKey('wide-leaf-dismiss-mac-studio-t-2')),
            findsOneWidget,
          );
          expect(tester.takeException(), isNull);
        }

        // Collapsing the node removes the group card and leaves.
        await tester.tap(
          find.byKey(const ValueKey('wide-node-toggle-mac-studio')),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(nodeGroup), findsNothing);
        expect(
          find.byKey(const ValueKey('wide-agent-row-mac-studio-t-1')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-tab-row-mac-studio-t-2')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-node-new-tab-mac-studio')),
          findsOneWidget,
        );
        await tester.tap(
          find.byKey(const ValueKey('wide-node-toggle-mac-studio')),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(nodeGroup), findsOneWidget);
        expect(
          find.byKey(const ValueKey('wide-agent-row-mac-studio-t-1')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-new-tab-mac-studio')),
          findsOneWidget,
        );

        // The swipe-to-close row still reveals the Close background.
        await tester.drag(
          find.byKey(const ValueKey('wide-tab-row-mac-studio-t-2')),
          const Offset(-120, 0),
        );
        await tester.pump();
        expect(find.text('Close'), findsOneWidget);
        await tester.pumpAndSettle();
      },
    );

    testWidgets(
      'the footer dock runs to the bottom edge instead of floating above the home-indicator inset',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final session = await connectedSession(plainTabsAux());

        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          bottomPadding: 24,
        );

        final sidebarRect = tester.getRect(find.byType(WideWorkspaceSidebar));
        final dockRect = tester.getRect(
          find.byKey(const ValueKey('wide-sidebar-footer-dock')),
        );
        final appearanceRect = tester.getRect(
          find.byKey(const ValueKey('wide-sidebar-appearance')),
        );
        expect(dockRect.bottom, closeTo(sidebarRect.bottom, 0.5));
        expect(dockRect.bottom - appearanceRect.bottom, closeTo(8.0, 0.5));
      },
    );

    testWidgets(
      'the expanded node group card uses muted palette tones that adapt across light and dark themes',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final session = await connectedSession(plainTabsAux());
        final groupColors = <Brightness, Color>{};
        for (final brightness in Brightness.values) {
          await pumpTouchSidebar(
            tester,
            roomController: roomController,
            session: session,
            brightness: brightness,
          );
          // Let MaterialApp's theme change finish animating.
          await tester.pump(const Duration(milliseconds: 400));

          final groupDecoration =
              tester
                      .widget<DecoratedBox>(
                        find.byKey(
                          const ValueKey('wide-node-group-mac-studio'),
                        ),
                      )
                      .decoration
                  as BoxDecoration;
          final groupColor = groupDecoration.color!;
          final fg = AppPalette.tunn.foregroundFor(brightness);
          expect(groupColor.withValues(alpha: 1), fg.withValues(alpha: 1));
          expect(groupColor.a, inInclusiveRange(0.02, 0.06));
          groupColors[brightness] = groupColor;
        }
        expect(
          groupColors[Brightness.light],
          isNot(groupColors[Brightness.dark]),
        );
      },
    );

    testWidgets(
      'ROOM block stays transparent (unlike expanded node groups) and keeps >=44dp action targets without overflowing the 320dp default',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final session = await connectedSession(plainTabsAux());
        var roomInfoTaps = 0;

        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onOpenRoomInfo: () => roomInfoTaps++,
          onOpenWebHub: () {},
          activeWebTabCount: 2,
        );

        final roomSection = find.byKey(
          const ValueKey('wide-sidebar-room-section'),
        );
        final nodesSection = find.byKey(
          const ValueKey('wide-sidebar-nodes-section'),
        );
        final roomCard = find.byKey(const ValueKey('wide-sidebar-room-card'));
        final roomHeader = find.byKey(
          const ValueKey('wide-sidebar-room-header'),
        );
        final roomIcon = find.byKey(const ValueKey('wide-sidebar-room-icon'));
        final roomName = find.byKey(const ValueKey('wide-sidebar-room-name'));
        final roomSubtitle = find.byKey(
          const ValueKey('wide-sidebar-room-subtitle'),
        );

        // ROOM and NODES section titles are text-only (no leading icons).
        expect(
          find.descendant(of: roomSection, matching: find.byType(Icon)),
          findsNothing,
        );
        expect(
          find.descendant(of: nodesSection, matching: find.byType(Icon)),
          findsNothing,
        );

        // Room root uses the phone RoomPage's bare `groups` icon (no plate) in
        // the node icon-well column and shares the reading spine with node
        // titles; room name is larger than nodes and the two room rows stay
        // tightly coupled in touch density.
        expect(
          find.descendant(of: roomHeader, matching: roomIcon),
          findsOneWidget,
        );
        expect(
          find.descendant(of: roomIcon, matching: find.byType(TunnGlyph)),
          findsNothing,
        );
        final roomGlyph = find.descendant(
          of: roomIcon,
          matching: find.byIcon(Icons.groups_rounded),
        );
        expect(roomGlyph, findsOneWidget);
        expect(
          tester.widget<Icon>(roomGlyph).size,
          inInclusiveRange(18.0, 20.0),
        );
        expect(
          tester.widget<Icon>(roomGlyph).color,
          AppPalette.tunn.accentFor(Brightness.light),
        );
        expect(
          find.descendant(of: roomIcon, matching: find.byType(DecoratedBox)),
          findsNothing,
        );
        expect(tester.getSize(roomIcon), const Size(24, 24));
        final nodeRow = find.byKey(const ValueKey('wide-node-row-mac-studio'));
        final nodeTitleLeft = tester
            .getTopLeft(
              find.descendant(of: nodeRow, matching: find.text('mac-studio')),
            )
            .dx;
        expect(
          tester.getTopLeft(roomIcon).dx,
          closeTo(tester.getTopLeft(find.text('ROOM')).dx, 0.5),
        );
        expect(tester.getTopLeft(roomName).dx, closeTo(nodeTitleLeft, 0.5));
        expect(
          tester.widget<Text>(roomName).style!.fontSize,
          greaterThanOrEqualTo(15.0),
        );
        // The ROOM label breathes before the root line.
        final labelToIconGap =
            tester.getTopLeft(roomIcon).dy -
            tester.getBottomLeft(find.text('ROOM')).dy;
        expect(labelToIconGap, inInclusiveRange(11.0, 16.0));
        // Header line: icon + name vertically centred in a 36dp Room info
        // header, with the 44dp touch actions right-aligned on the same line
        // (outside the header InkWell) and their glyphs centred on it.
        final headerRect = tester.getRect(roomHeader);
        expect(headerRect.height, 36.0);
        expect(
          tester.getCenter(roomIcon).dy,
          closeTo(headerRect.center.dy, 0.5),
        );
        expect(
          tester.getCenter(roomName).dy,
          closeTo(headerRect.center.dy, 0.5),
        );
        // `dev-room` fits beside the three touch actions at 320dp.
        expect(tester.getSize(roomName).width, greaterThanOrEqualTo(120.0));
        expect(
          tester.renderObject<RenderParagraph>(roomName).didExceedMaxLines,
          isFalse,
        );
        final actionRects = <Rect>[];
        for (final key in const [
          'wide-sidebar-web-hub',
          'wide-sidebar-refresh',
          'wide-sidebar-more-menu',
        ]) {
          final action = find.byKey(ValueKey(key));
          expect(
            find.descendant(of: roomHeader, matching: action),
            findsNothing,
          );
          final rect = tester.getRect(action);
          actionRects.add(rect);
          expect(rect.top, closeTo(headerRect.top, 0.5));
          expect(rect.left, greaterThanOrEqualTo(headerRect.right - 0.5));
          final glyph = find.descendant(
            of: action,
            matching: find.byType(Icon),
          );
          expect(
            tester.getCenter(glyph.first).dy,
            closeTo(headerRect.center.dy, 0.5),
          );
        }
        expect(
          actionRects.last.right,
          closeTo(tester.getRect(roomCard).right, 0.5),
        );
        // Summary line: only the online summary, left-aligned with the room
        // name on the shared reading spine (x = 50) and tight under the
        // header line. Like the phone RoomPage, the summary text alone
        // carries the online count (no status dot under the room icon).
        expect(
          tester.getTopLeft(roomSubtitle).dx,
          closeTo(tester.getTopLeft(roomName).dx, 0.5),
        );
        expect(
          tester.getTopLeft(roomSubtitle).dy,
          greaterThanOrEqualTo(headerRect.bottom - 0.5),
        );
        final roomRowGap =
            tester.getTopLeft(roomSubtitle).dy -
            tester.getBottomLeft(roomIcon).dy;
        expect(roomRowGap, lessThanOrEqualTo(6.0));
        expect(
          tester.getTopLeft(roomSubtitle).dy -
              tester.getBottomLeft(roomName).dy,
          lessThanOrEqualTo(10.0),
        );
        expect(
          tester.getTopRight(roomSubtitle).dx,
          lessThanOrEqualTo(actionRects.first.left),
        );
        expect(
          find.byKey(const ValueKey('wide-sidebar-room-status-dot')),
          findsNothing,
        );

        // ROOM has no resting card tint; expanded node group keeps its tint.
        expect(tester.widget(roomCard), isA<Column>());
        expect(
          find.descendant(
            of: find.byType(WideWorkspaceSidebar),
            matching: find.ancestor(
              of: roomCard,
              matching: find.byType(DecoratedBox),
            ),
          ),
          findsNothing,
        );
        final groupDecoration =
            tester
                    .widget<DecoratedBox>(
                      find.byKey(const ValueKey('wide-node-group-mac-studio')),
                    )
                    .decoration
                as BoxDecoration;
        expect(groupDecoration.color, isNotNull);
        expect(groupDecoration.color!.a, greaterThan(0));

        // ROOM -> NODES uses spacing only (no divider).
        expect(
          find.byKey(const ValueKey('wide-sidebar-section-divider')),
          findsNothing,
        );
        final touchGap =
            tester.getTopLeft(find.text('NODES')).dy -
            tester.getBottomLeft(roomCard).dy;
        expect(touchGap, inInclusiveRange(16.0, 24.0));

        // Touch action buttons expand to >= 44x44 without overflowing 320dp.
        for (final key in const [
          'wide-sidebar-web-hub',
          'wide-sidebar-refresh',
          'wide-sidebar-more-menu',
        ]) {
          final size = tester.getSize(find.byKey(ValueKey(key)));
          expect(size.width, greaterThanOrEqualTo(44.0));
          expect(size.height, greaterThanOrEqualTo(44.0));
        }
        expect(tester.getSize(roomSubtitle).width, greaterThanOrEqualTo(120.0));
        final webHubButton = find.byKey(const ValueKey('wide-sidebar-web-hub'));
        final webHubBadge = find.byKey(
          const ValueKey('wide-sidebar-web-hub-badge'),
        );
        expect(webHubBadge, findsOneWidget);
        final globeRect = tester.getRect(
          find.descendant(
            of: webHubButton,
            matching: find.byIcon(Icons.public_rounded),
          ),
        );
        final badgeRect = tester.getRect(webHubBadge);
        final webHubRect = tester.getRect(webHubButton);
        // The count badge sits on the icon's top-right corner without covering
        // its center, and stays inside the 44dp touch target.
        expect(badgeRect.contains(globeRect.center), isFalse);
        expect(badgeRect.overlaps(globeRect), isTrue);
        expect(webHubRect.contains(badgeRect.topLeft), isTrue);
        expect(webHubRect.contains(badgeRect.bottomRight), isTrue);
        expect(badgeRect.height, closeTo(14.0, 0.5));

        // Tapping the room name row still opens Room info.
        await tester.tap(roomHeader);
        await tester.pump();
        expect(roomInfoTaps, 1);
        expect(tester.takeException(), isNull);

        // Hovering the room name line shows the header pill feedback.
        final mouse = await tester.createGesture(kind: PointerDeviceKind.mouse);
        await mouse.addPointer(location: Offset.zero);
        addTearDown(mouse.removePointer);
        await mouse.moveTo(tester.getCenter(roomName));
        await tester.pump();
        await tester.pumpAndSettle();
        final hoverColor = tester.widget<InkWell>(roomHeader).hoverColor!;
        expect(
          Material.of(tester.element(roomName)),
          paints..rrect(color: hoverColor),
        );
        await tester.tap(roomName);
        await tester.pump();
        expect(roomInfoTaps, 2);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'leaf tail time and status dots share fixed aligned columns on active and inactive rows',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final now = DateTime.now();
        String ago(Duration duration) =>
            now.subtract(duration).toIso8601String();
        final aux = ControllableAuxSession(
          state: TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title: 'fix',
                app: 'claude',
                active: true,
                status: AgentStatus(
                  state: AgentState.working,
                  since: ago(const Duration(hours: 2)),
                ),
              ),
              TerminalTab(
                id: 't-2',
                title: 'deploy',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.blocked,
                  since: ago(const Duration(hours: 1)),
                ),
              ),
              TerminalTab(
                id: 't-3',
                title: 'tests',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.done,
                  since: ago(const Duration(minutes: 5)),
                ),
              ),
              TerminalTab(id: 't-4', title: 'zsh'),
            ],
          ),
        );
        final session = await connectedSession(aux);

        for (final sidebarWidth in [300.0, 340.0]) {
          await pumpTouchSidebar(
            tester,
            roomController: roomController,
            session: session,
            width: sidebarWidth,
            onNewTab: () {},
          );
          final nodeRight = tester
              .getRect(find.byKey(const ValueKey('wide-node-row-mac-studio')))
              .right;
          final timeRects = [
            for (final id in ['t-1', 't-2', 't-3'])
              tester.getRect(
                find.byKey(ValueKey('wide-leaf-time-mac-studio-$id')),
              ),
          ];
          // Time is flush right at the pill's symmetric 9dp inner padding
          // (17dp from the node edge) on every row, with no empty status slot
          // pushing it away from the edge.
          for (final rect in timeRects) {
            expect(rect.right, closeTo(nodeRight - 17, 0.5));
          }
          expect(timeRects[0].right, closeTo(timeRects[1].right, 0.5));
          expect(timeRects[0].right, closeTo(timeRects[2].right, 0.5));

          final statusRects = [
            for (final id in ['t-1', 't-2', 't-3'])
              tester.getRect(
                find.byKey(ValueKey('wide-leaf-status-mac-studio-$id')),
              ),
          ];
          // Working/done dots and the blocked pill all end at the same gap
          // before the right-aligned time column.
          for (final rect in statusRects) {
            expect(timeRects[0].left - rect.right, closeTo(6.0, 0.5));
          }
          expect(statusRects[0].right, closeTo(statusRects[1].right, 0.5));
          expect(statusRects[0].right, closeTo(statusRects[2].right, 0.5));

          // The active row has no inline close button; a plain shell row has
          // no time/status slot and no dismissible-less close icon.
          expect(
            find.byKey(const ValueKey('wide-leaf-close-mac-studio-t-1')),
            findsNothing,
          );
          expect(
            find.byKey(const ValueKey('wide-leaf-time-mac-studio-t-4')),
            findsNothing,
          );
          expect(tester.takeException(), isNull);
        }
      },
    );

    testWidgets(
      'touch node rows carry no web button or reserved web slot: only the inline + beside the 44x48 disclosure target',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = plainTabsAux();
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onNewTab: () {},
        );

        final nodeRow = find.byKey(const ValueKey('wide-node-row-mac-studio'));
        expect(
          find.byKey(const ValueKey('wide-node-web-mac-studio')),
          findsNothing,
        );
        expect(
          find.descendant(
            of: nodeRow,
            matching: find.byIcon(Icons.public_rounded),
          ),
          findsNothing,
        );
        final toggle = find.byKey(
          const ValueKey('wide-node-toggle-mac-studio'),
        );
        final plus = find.byKey(const ValueKey('wide-node-new-tab-mac-studio'));
        expect(tester.getSize(toggle).width, greaterThanOrEqualTo(44.0));
        expect(tester.getSize(toggle).height, greaterThanOrEqualTo(44.0));
        expect(
          tester.getRect(toggle).right,
          closeTo(tester.getRect(nodeRow).right, 0.5),
        );
        expect(
          tester.getRect(plus).right,
          closeTo(tester.getRect(toggle).left, 0.5),
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'a childless node keeps an empty disclosure slot so node-row + buttons align',
      (tester) async {
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin',
            ),
            RoomNode(
              name: 'solobox',
              status: NodeStatus.online,
              platform: 'linux',
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final aux = plainTabsAux();
        final session = await connectedSession(aux);
        final newTabNodes = <String>[];
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onNewTab: () {},
          onNewTabForNode: (node) => newTabNodes.add(node.name),
        );

        final parentPlus = find.byKey(
          const ValueKey('wide-node-new-tab-mac-studio'),
        );
        final childlessPlus = find.byKey(
          const ValueKey('wide-node-new-tab-solobox'),
        );
        expect(parentPlus, findsOneWidget);
        expect(childlessPlus, findsOneWidget);
        expect(
          find.byKey(const ValueKey('wide-node-toggle-solobox')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-node-toggle-mac-studio')),
          findsOneWidget,
        );
        expect(
          tester.getRect(childlessPlus).right,
          closeTo(tester.getRect(parentPlus).right, 0.5),
        );
        for (final name in const ['mac-studio', 'solobox']) {
          expect(find.byKey(ValueKey('wide-node-web-$name')), findsNothing);
        }

        await tester.tap(childlessPlus);
        await tester.pump();
        expect(newTabNodes, ['solobox']);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'a collapsed active node takes over the active highlight from its hidden leaf',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = plainTabsAux();
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
          onNewTab: () {},
        );
        final nodeRow = find.byKey(const ValueKey('wide-node-row-mac-studio'));
        Color rowColor() => tester
            .widget<Material>(
              find
                  .descendant(of: nodeRow, matching: find.byType(Material))
                  .first,
            )
            .color!;
        expect(rowColor().a, 0);
        await tester.tap(
          find.byKey(const ValueKey('wide-node-toggle-mac-studio')),
        );
        await tester.pumpAndSettle();
        expect(rowColor().a, greaterThan(0));
        expect(
          find.byKey(const ValueKey('wide-agent-row-mac-studio-t-1')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'generic Pi tabs without a status message read their folder like the phone tab row, never `Pi · coding`',
      (tester) async {
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin',
              agents: [
                RoomAgent(
                  tab: 'p-1',
                  title: 'Pi',
                  app: 'pi',
                  cwd: '/Users/jueliang/coding',
                  cwdLabel: 'coding',
                  workspaceLabel: 'coding',
                  status: AgentStatus(state: AgentState.done),
                ),
                RoomAgent(
                  tab: 'p-2',
                  title: 'Pi',
                  app: 'pi',
                  cwd: '~',
                  cwdLabel: '~',
                  workspaceLabel: '~',
                  status: AgentStatus(state: AgentState.done),
                ),
              ],
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 'p-1',
                title: 'Pi',
                app: 'pi',
                cwd: '/Users/jueliang/coding',
                cwdLabel: 'coding',
                workspaceLabel: 'coding',
                active: true,
                status: AgentStatus(state: AgentState.done),
              ),
              TerminalTab(
                id: 'p-2',
                title: 'Pi',
                app: 'pi',
                cwd: '~',
                cwdLabel: '~',
                workspaceLabel: '~',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );

        expect(
          find.descendant(
            of: find.byKey(const ValueKey('wide-agent-row-mac-studio-p-1')),
            matching: find.text('coding'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('wide-agent-row-mac-studio-p-2')),
            matching: find.text('~'),
          ),
          findsOneWidget,
        );
        expect(find.textContaining('Pi ·'), findsNothing);
        expect(find.textContaining('coding · coding'), findsNothing);
        expect(find.textContaining('~ · ~'), findsNothing);
      },
    );
  });

  group('sidebar triage filter and rich leaf rows', () {
    testWidgets(
      'All / Active / Attention filters the node tree and leaves annotate status pills with their location',
      (tester) async {
        const room = RoomInfo(
          room: 'dev-room',
          self: 'jue',
          nodes: [
            RoomNode(
              name: 'mac-studio',
              status: NodeStatus.online,
              platform: 'darwin/arm64',
              agents: [
                RoomAgent(
                  tab: 't-3',
                  title: 'deploy',
                  app: 'codex',
                  cwdLabel: '~/builds/api',
                  status: AgentStatus(
                    state: AgentState.blocked,
                    kind: AgentBlockedKind.permission,
                  ),
                ),
              ],
            ),
            RoomNode(
              name: 'linux-box',
              status: NodeStatus.online,
              platform: 'linux/amd64',
              agents: [
                RoomAgent(
                  tab: 'l-1',
                  title: 'tests',
                  app: 'claude',
                  cwdLabel: '~/builds/runner',
                  status: AgentStatus(state: AgentState.working, progress: 64),
                ),
              ],
            ),
            RoomNode(
              name: 'gpu-box',
              status: NodeStatus.sleeping,
              platform: 'linux/amd64',
            ),
            RoomNode(
              name: 'dev-laptop',
              status: NodeStatus.offline,
              platform: 'darwin/arm64',
            ),
          ],
        );
        final roomController = await readyRoomController(info: room);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(
                id: 't-1',
                title: 'shell',
                cwdLabel: '~/tunn.sh',
                active: true,
              ),
              TerminalTab(
                id: 't-3',
                title: 'deploy',
                app: 'codex',
                cwdLabel: '~/builds/api',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );

        // Blocked leaf shows a labelled status pill and the location line.
        final blockedRow = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-3'),
        );
        expect(
          find.descendant(of: blockedRow, matching: find.text('Blocked')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blockedRow, matching: find.text('~/builds/api')),
          findsOneWidget,
        );
        // Working leaf shows its progress next to the ring dot.
        final workingRow = find.byKey(
          const ValueKey('wide-agent-row-linux-box-l-1'),
        );
        expect(
          find.descendant(of: workingRow, matching: find.text('64%')),
          findsOneWidget,
        );

        // Filter strip exists and defaults to All (every node visible).
        expect(
          find.byKey(const ValueKey('wide-sidebar-node-filter')),
          findsOneWidget,
        );
        for (final name in [
          'mac-studio',
          'linux-box',
          'gpu-box',
          'dev-laptop',
        ]) {
          expect(find.byKey(ValueKey('wide-node-row-$name')), findsOneWidget);
        }

        // Active keeps only online nodes.
        await tester.tap(
          find.byKey(const ValueKey('wide-sidebar-filter-active')),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-linux-box')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-gpu-box')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-dev-laptop')),
          findsNothing,
        );

        // Attention keeps only nodes with blocked / error agents.
        await tester.tap(
          find.byKey(const ValueKey('wide-sidebar-filter-attention')),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-linux-box')),
          findsNothing,
        );

        // Back to All restores every node.
        await tester.tap(find.byKey(const ValueKey('wide-sidebar-filter-all')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-node-row-dev-laptop')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-sidebar-filter-empty')),
          findsNothing,
        );
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'an Attention filter with no matching node surfaces the empty state, All restores the tree, and each 36dp segment is a selectable button',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final session = await connectedSession(plainTabsAux());
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        final semantics = tester.ensureSemantics();

        final strip = find.byKey(const ValueKey('wide-sidebar-node-filter'));
        expect(tester.getSize(strip).height, 44.0);
        final attention = find.byKey(
          const ValueKey('wide-sidebar-filter-attention'),
        );
        expect(tester.getSize(attention).height, 36.0);
        expect(
          tester.getSemantics(
            find.byKey(const ValueKey('wide-sidebar-filter-all')),
          ),
          containsSemantics(isButton: true, isSelected: true, label: 'All'),
        );
        expect(
          tester.getSemantics(attention),
          containsSemantics(
            isButton: true,
            isSelected: false,
            label: 'Attention',
          ),
        );

        // No blocked / error agent anywhere: Attention empties the tree.
        await tester.tap(attention);
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-sidebar-filter-empty')),
          findsOneWidget,
        );
        expect(find.text('No agents need attention.'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-linux-box')),
          findsNothing,
        );
        expect(
          tester.getSemantics(attention),
          containsSemantics(isButton: true, isSelected: true),
        );

        await tester.tap(find.byKey(const ValueKey('wide-sidebar-filter-all')));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('wide-sidebar-filter-empty')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-mac-studio')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('wide-node-row-linux-box')),
          findsOneWidget,
        );
        semantics.dispose();
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'blocked and error leaves keep the folder on line 2 beside a generic Blocked / Error pill whose tooltip carries the agent message',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final aux = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [
              TerminalTab(id: 't-1', title: 'shell', active: true),
              TerminalTab(
                id: 't-2',
                title: 'deploy',
                app: 'codex',
                cwdLabel: '~/infra',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                  msg: 'Apply the plan to prod?',
                ),
              ),
              TerminalTab(
                id: 't-3',
                title: 'migrate',
                app: 'claude',
                cwdLabel: '~/db',
                status: AgentStatus(state: AgentState.error, msg: 'exit 1'),
              ),
            ],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );

        String pillTooltip(String tabId) => tester
            .widget<Tooltip>(
              find.ancestor(
                of: find.byKey(ValueKey('wide-leaf-status-mac-studio-$tabId')),
                matching: find.byType(Tooltip),
              ),
            )
            .message!;

        final blockedRow = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-2'),
        );
        expect(
          find.descendant(of: blockedRow, matching: find.text('Blocked')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blockedRow, matching: find.text('~/infra')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: blockedRow,
            matching: find.text('Apply the plan to prod?'),
          ),
          findsNothing,
        );
        expect(pillTooltip('t-2'), 'Answer: Apply the plan to prod?');

        final errorRow = find.byKey(
          const ValueKey('wide-agent-row-mac-studio-t-3'),
        );
        expect(
          find.descendant(of: errorRow, matching: find.text('Error')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: errorRow, matching: find.text('~/db')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: errorRow, matching: find.text('exit 1')),
          findsNothing,
        );
        expect(pillTooltip('t-3'), 'Error: exit 1');
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'the active node row reads Resuming instead of its stale route while the link is down',
      (tester) async {
        final roomController = await readyRoomController(info: plainRoom);
        addTearDown(roomController.dispose);
        final route = ValueNotifier<TunnelRoute?>(
          const TunnelRoute(
            kind: TunnelRouteKind.peerRelay,
            rtt: Duration(milliseconds: 24),
            link: TunnelLink.up,
          ),
        );
        addTearDown(route.dispose);
        final aux = ControllableAuxSession(
          route: route,
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 't-1', title: 'shell', active: true)],
          ),
        );
        final session = await connectedSession(aux);
        await pumpTouchSidebar(
          tester,
          roomController: roomController,
          session: session,
        );
        final nodeRow = find.byKey(const ValueKey('wide-node-row-mac-studio'));
        expect(
          find.descendant(
            of: nodeRow,
            matching: find.text('Peer relay · 24ms'),
          ),
          findsOneWidget,
        );

        route.value = const TunnelRoute(
          kind: TunnelRouteKind.peerRelay,
          rtt: Duration(milliseconds: 24),
          link: TunnelLink.down,
        );
        await tester.pump();
        expect(
          find.descendant(of: nodeRow, matching: find.text('Resuming')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: nodeRow,
            matching: find.text('Peer relay · 24ms'),
          ),
          findsNothing,
        );
        expect(tester.takeException(), isNull);
      },
    );
  });

  testWidgets(
    'All tabs dialog keeps touch sizes on iPad (rows >= 48dp, close >= 44dp)',
    (tester) async {
      tester.view.physicalSize = ipadLandscape;
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final session = await connectedSession(plainTabsAux());

      Future<void> openSelector() async {
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: Builder(
                builder: (context) => TextButton(
                  onPressed: () => showTerminalTabSelector(
                    context: context,
                    session: session,
                    palette: AppPalette.tunn,
                    brightness: Brightness.light,
                  ),
                  child: const Text('Tabs'),
                ),
              ),
            ),
          ),
        );
        await tester.tap(find.text('Tabs'));
        await tester.pumpAndSettle();
        expect(find.byKey(terminalTabSelectorWideDialogKey), findsOneWidget);
      }

      debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      await openSelector();
      expect(
        tester.getSize(find.byKey(terminalTabRowKey('t-2'))).height,
        greaterThanOrEqualTo(48.0),
      );
      final touchClose = tester.getSize(find.byKey(terminalTabCloseKey('t-2')));
      expect(touchClose.width, greaterThanOrEqualTo(44.0));
      expect(touchClose.height, greaterThanOrEqualTo(44.0));
      final dialogClose = tester.getSize(
        find.byKey(const ValueKey('terminalTabSelectorCloseDialog')),
      );
      expect(dialogClose.width, greaterThanOrEqualTo(44.0));
      expect(dialogClose.height, greaterThanOrEqualTo(44.0));
      await tester.tap(
        find.byKey(const ValueKey('terminalTabSelectorCloseDialog')),
      );
      await tester.pumpAndSettle();
    },
  );
}

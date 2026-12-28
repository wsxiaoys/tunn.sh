import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';

void main() {
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  /// A room-wide Browser workspace with no proxy behind it: the room page only
  /// reads its tab state.
  BrowserWorkspaceController browserWorkspace() {
    final controller = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Widget wrap(
    RoomController controller, {
    OpenTerminalCallback? onTerminal,
    ValueChanged<RoomNode>? onOpenNodeWeb,
    CloseAgentTabCallback? onCloseAgentTab,
    int activeWebTabCount = 0,
    WidgetBuilder? webSectionBuilder,
    RoomSection? section,
    ValueChanged<RoomSection>? onSectionChanged,
    VoidCallback? onAppearance,
    VoidCallback? onSendFeedback,
    VoidCallback? onRoomInfo,
    VoidCallback? onDisconnect,
    BrowserWorkspaceController? browser,
    TerminalWorkspaceController? workspace,
    DateTime Function() clock = DateTime.now,
  }) {
    final ws =
        workspace ??
        TerminalWorkspaceController(FakeTerminalRepository.noNetwork());
    addTearDown(ws.dispose);
    final bws = browser ?? browserWorkspace();
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        hasOpenWork: () => ws.sessions.isNotEmpty || bws.tabCount > 0,
        palette: AppPalette.catppuccin,
        onOpenTerminal: onTerminal ?? (_, {String? initialTabId}) {},
        onOpenNodeWeb: onOpenNodeWeb,
        onCloseAgentTab: onCloseAgentTab,
        activeWebTabCount: activeWebTabCount,
        webSectionBuilder: webSectionBuilder,
        section: section,
        onSectionChanged: onSectionChanged,
        onOpenAppearance: onAppearance ?? () {},
        onSendFeedback: onSendFeedback,
        onOpenRoomInfo: onRoomInfo ?? () {},
        onDisconnect: onDisconnect ?? () {},
        clock: clock,
      ),
    );
  }

  testWidgets(
    'tapping an online node opens its terminal while an offline node is not tappable',
    (tester) async {
      RoomNode? opened;
      final controller = await readyController(const [
        RoomNode(name: 'laptop', status: NodeStatus.online),
        RoomNode(name: 'gpu', status: NodeStatus.offline),
      ]);

      await tester.pumpWidget(
        wrap(
          controller,
          onTerminal: (node, {String? initialTabId}) => opened = node,
        ),
      );
      await tester.pumpAndSettle();

      await tester.tap(find.text('gpu'));
      await tester.pump();
      expect(opened, isNull);

      await tester.tap(find.text('laptop'));
      await tester.pump();
      expect(opened?.name, 'laptop');
    },
  );

  testWidgets(
    'online, sleeping, and offline nodes render distinct states',
    (tester) async {
      final opened = <String>[];
      final controller = await readyController(const [
        RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          platform: 'darwin/arm64',
        ),
        RoomNode(
          name: 'sb-a1b2',
          status: NodeStatus.sleeping,
          note: 'on-demand sandbox',
        ),
        RoomNode(name: 'gpu', status: NodeStatus.offline),
      ]);

      await tester.pumpWidget(
        wrap(
          controller,
          onTerminal: (node, {String? initialTabId}) => opened.add(node.name),
          onOpenNodeWeb: (_) {},
        ),
      );
      await tester.pumpAndSettle();

      // Header counts only online nodes (sleeping node is not counted online).
      expect(find.text('3 nodes · 1 online'), findsOneWidget);

      final colorScheme = Theme.of(
        tester.element(find.byType(RoomPage)),
      ).colorScheme;

      Finder cardFor(String name) =>
          find.ancestor(of: find.text(name), matching: find.byType(Card));
      Container dotFor(String name) => tester.widget<Container>(
        find.descendant(
          of: cardFor(name),
          matching: find.byKey(const ValueKey('node-status-dot')),
        ),
      );
      Opacity opacityFor(String name) => tester.widget<Opacity>(
        find.ancestor(of: cardFor(name), matching: find.byType(Opacity)).first,
      );

      // (a) Online node: green dot, full opacity, web action + chevron,
      // tappable.
      expect(
        (dotFor('laptop').decoration! as BoxDecoration).color,
        const Color(0xFF22C55E),
      );
      expect(opacityFor('laptop').opacity, 1.0);
      expect(
        find.byKey(const ValueKey('room-node-web:laptop')),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: cardFor('laptop'),
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsOneWidget,
      );

      // (b) Sleeping node: amber dot, full opacity, sleeping subtitle + note,
      // chevron without web action, tappable.
      expect(
        (dotFor('sb-a1b2').decoration! as BoxDecoration).color,
        const Color(0xFFF59E0B),
      );
      expect(opacityFor('sb-a1b2').opacity, 1.0);
      expect(
        find.descendant(
          of: cardFor('sb-a1b2'),
          matching: find.text('sleeps · wakes on connect · on-demand sandbox'),
        ),
        findsOneWidget,
      );
      expect(find.byKey(const ValueKey('room-node-web:sb-a1b2')), findsNothing);
      expect(
        find.descendant(
          of: cardFor('sb-a1b2'),
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsOneWidget,
      );

      // (c) Plain offline node: gray dot, dimmed 0.55, no chevron, no web
      // action, not tappable.
      expect(
        (dotFor('gpu').decoration! as BoxDecoration).color,
        colorScheme.outline,
      );
      expect(opacityFor('gpu').opacity, 0.55);
      expect(find.byKey(const ValueKey('room-node-web:gpu')), findsNothing);
      expect(
        find.descendant(
          of: cardFor('gpu'),
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsNothing,
      );

      // Tapping plain offline does nothing; tapping sleeping and online invoke
      // onOpenTerminal.
      await tester.tap(find.text('gpu'));
      await tester.pump();
      expect(opened, isEmpty);

      await tester.tap(find.text('sb-a1b2'));
      await tester.pump();
      expect(opened, ['sb-a1b2']);

      await tester.tap(find.text('laptop'));
      await tester.pump();
      expect(opened, ['sb-a1b2', 'laptop']);
    },
  );

  testWidgets(
    'every node renders the machine icon with an online/offline status dot '
    'and no session badge or long-press end-session dialog',
    (tester) async {
      const onlineNode = RoomNode(
        name: 'laptop',
        status: NodeStatus.online,
        platform: 'darwin/arm64',
        note: 'primary workstation',
      );
      const offlineNode = RoomNode(name: 'gpu', status: NodeStatus.offline);
      final controller = await readyController(const [onlineNode, offlineNode]);
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.noNetwork(),
      );
      workspace.open(controller.hostFor(onlineNode));

      await tester.pumpWidget(wrap(controller, workspace: workspace));
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
      expect(find.byIcon(Icons.terminal_rounded), findsNothing);
      expect(find.byIcon(Icons.computer_rounded), findsNWidgets(2));
      expect(find.textContaining('session live'), findsNothing);

      final onlineCard = find.ancestor(
        of: find.text('laptop'),
        matching: find.byType(Card),
      );
      final offlineCard = find.ancestor(
        of: find.text('gpu'),
        matching: find.byType(Card),
      );
      final onlineDot = tester.widget<Container>(
        find.descendant(
          of: onlineCard,
          matching: find.byKey(const ValueKey('node-status-dot')),
        ),
      );
      final offlineDot = tester.widget<Container>(
        find.descendant(
          of: offlineCard,
          matching: find.byKey(const ValueKey('node-status-dot')),
        ),
      );
      final colorScheme = Theme.of(
        tester.element(find.byType(RoomPage)),
      ).colorScheme;
      expect(
        (onlineDot.decoration! as BoxDecoration).color,
        const Color(0xFF22C55E),
      );
      expect(
        (offlineDot.decoration! as BoxDecoration).color,
        colorScheme.outline,
      );

      // Long-pressing an online node with a live session does not show an
      // End session? dialog or close the session.
      await tester.longPress(find.text('laptop'));
      await tester.pumpAndSettle();

      expect(find.text('End session?'), findsNothing);
      expect(workspace.sessions, hasLength(1));
    },
  );

  testWidgets('an empty room shows the add-a-node hint', (tester) async {
    final controller = await readyController(const []);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(
      find.byKey(const ValueKey('room-empty-nodes-card')),
      findsOneWidget,
    );
    expect(find.textContaining('ssh tunn.sh connect | sh'), findsOneWidget);
    expect(find.byKey(const ValueKey('room-add-node-button')), findsNothing);
    expect(find.byKey(const ValueKey('room-empty-add-computer')), findsNothing);
  });

  testWidgets(
    'the room menu offers Appearance, Send feedback, and Disconnect',
    (tester) async {
      var appearanceOpened = 0;
      final controller = await readyController(const [
        RoomNode(name: 'laptop', status: NodeStatus.online),
      ]);

      await tester.pumpWidget(
        wrap(
          controller,
          onAppearance: () => appearanceOpened += 1,
          onSendFeedback: () {},
        ),
      );
      await tester.pumpAndSettle();

      await tester.tap(
        find.byWidgetPredicate((widget) => widget is PopupMenuButton),
      );
      await tester.pumpAndSettle();

      expect(find.text('Appearance'), findsOneWidget);
      expect(find.text('Send feedback'), findsOneWidget);
      expect(find.text('Disconnect'), findsOneWidget);
      expect(find.text('Lock'), findsNothing);

      await tester.tap(find.text('Appearance'));
      await tester.pumpAndSettle();

      expect(appearanceOpened, 1);
    },
  );

  testWidgets('the room header shows the room, your identity and node counts', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online, platform: 'darwin/arm64'),
      RoomNode(name: 'nas', status: NodeStatus.online),
      RoomNode(name: 'gpu', status: NodeStatus.offline),
    ]);

    await tester.pumpWidget(wrap(controller));
    // No probe runs on mount, so nothing animates and the tree settles.
    await tester.pumpAndSettle();

    expect(find.text('laptop'), findsOneWidget);
    expect(find.textContaining('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.textContaining('offline'), findsOneWidget);

    final header = find.byKey(const ValueKey('room-header'));
    expect(
      find.descendant(of: header, matching: find.text('ab12')),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: header,
        matching: find.textContaining('you are meng'),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(of: header, matching: find.text('3 nodes · 2 online')),
      findsOneWidget,
    );
    // The netcheck reading lives on the Room info page: no NAT / Relay /
    // External / RTT text and no loading caption.
    for (final gone in ['NAT', 'Relay', 'relay', 'External', 'ms']) {
      expect(
        find.descendant(of: header, matching: find.textContaining(gone)),
        findsNothing,
      );
    }
    // Icon-less on the right: no chevron, no info icon.
    for (final icon in [
      Icons.chevron_right_rounded,
      Icons.info_outline_rounded,
      Icons.info_outline,
      Icons.info_rounded,
    ]) {
      expect(
        find.descendant(of: header, matching: find.byIcon(icon)),
        findsNothing,
      );
    }
    expect(find.byType(CircularProgressIndicator), findsNothing);
    expect(find.byIcon(Icons.travel_explore_rounded), findsNothing);
  });

  testWidgets('the summary line is singular for a one-node room', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.offline),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('room-header-summary')), findsOneWidget);
    expect(find.text('1 node · 0 online'), findsOneWidget);
  });

  testWidgets('tapping the room header opens Room info', (tester) async {
    var roomInfoOpened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ]);

    await tester.pumpWidget(
      wrap(controller, onRoomInfo: () => roomInfoOpened += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.byKey(const ValueKey('room-header-summary')));
    await tester.pumpAndSettle();
    expect(roomInfoOpened, 1);

    await tester.tap(find.text('ab12'));
    await tester.pumpAndSettle();
    expect(roomInfoOpened, 2);

    // No other entry point: no app-bar info icon.
    expect(find.byTooltip('Room info'), findsNothing);
    expect(find.byIcon(Icons.info_outline_rounded), findsNothing);
  });

  testWidgets('the room menu disconnects immediately when idle', (
    tester,
  ) async {
    var disconnects = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ]);

    await tester.pumpWidget(
      wrap(controller, onDisconnect: () => disconnects += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.text('Disconnect'));
    await tester.pumpAndSettle();

    // Nothing to lose, so no confirmation dialog.
    expect(find.text('Disconnect?'), findsNothing);
    expect(disconnects, 1);
  });

  testWidgets('disconnecting with a live session confirms first', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', status: NodeStatus.online);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.noNetwork(),
    );
    workspace.open(controller.hostFor(node));
    var disconnects = 0;

    await tester.pumpWidget(
      wrap(
        controller,
        workspace: workspace,
        onDisconnect: () => disconnects += 1,
      ),
    );
    await tester.pumpAndSettle();

    Future<void> openDisconnectMenu() async {
      await tester.tap(
        find.byWidgetPredicate((widget) => widget is PopupMenuButton),
      );
      await tester.pumpAndSettle();
      await tester.tap(find.text('Disconnect'));
      await tester.pumpAndSettle();
    }

    await openDisconnectMenu();

    // A live session means the dialog warns before tearing it down.
    expect(find.text('Disconnect?'), findsOneWidget);
    expect(disconnects, 0);

    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();
    expect(disconnects, 0);
    expect(workspace.sessions, hasLength(1));

    await openDisconnectMenu();
    await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
    await tester.pumpAndSettle();

    expect(disconnects, 1);
  });

  testWidgets('disconnecting with an open browser tab confirms first', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', status: NodeStatus.online),
    ]);
    final browser = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(browser.dispose);
    browser.newTab(url: 'http://box.tunn');
    var disconnects = 0;

    await tester.pumpWidget(
      wrap(controller, browser: browser, onDisconnect: () => disconnects += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();
    await tester.tap(find.text('Disconnect'));
    await tester.pumpAndSettle();

    expect(find.text('Disconnect?'), findsOneWidget);
    expect(disconnects, 0);
  });

  testWidgets(
    'a node card ellipsizes a long description and shows a trailing chevron',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'gpu-box',
          status: NodeStatus.online,
          platform: 'linux/amd64',
          note:
              'A long description that runs on and on well past the second '
              'line, clipping mid-sentence without an ellipsis if unhandled',
        ),
        RoomNode(name: 'raspberry', status: NodeStatus.offline),
      ]);

      await tester.pumpWidget(wrap(controller));
      await tester.pumpAndSettle();

      final onlineCard = find.ancestor(
        of: find.text('gpu-box'),
        matching: find.byType(Card),
      );
      final description = tester.widget<Text>(
        find.descendant(
          of: onlineCard,
          matching: find.textContaining('linux/amd64'),
        ),
      );
      // The description caps at two lines and truncates cleanly with an ellipsis,
      // rather than hard-clipping mid-word.
      expect(description.maxLines, 2);
      expect(description.overflow, TextOverflow.ellipsis);

      // A tappable (online) node reads as a disclosure row.
      expect(
        find.descendant(
          of: onlineCard,
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsOneWidget,
      );

      // An offline node opens nothing, so it carries no chevron.
      final offlineCard = find.ancestor(
        of: find.text('raspberry'),
        matching: find.byType(Card),
      );
      expect(
        find.descendant(
          of: offlineCard,
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsNothing,
      );
    },
  );

  group('cross-node Agents section', () {
    testWidgets(
      'segmented tabs are always visible and Agents tab shows empty state when there are no agents',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        expect(find.byKey(const ValueKey('room-section-tabs')), findsOneWidget);
        expect(find.text('laptop'), findsOneWidget);

        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-empty-agents-card')),
          findsOneWidget,
        );
        expect(find.text('No active agents'), findsOneWidget);
        expect(find.text('laptop'), findsNothing);
      },
    );

    testWidgets(
      'switches between Nodes and Agents, includes idle agents, and orders flat list '
      'blocked -> error -> done -> working -> idle',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'gpu',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-idle',
                title: 'shell',
                status: AgentStatus(state: AgentState.idle),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'train-model',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 't-done',
                title: 'eval-run',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-err',
                title: 'lint-fix',
                status: AgentStatus(state: AgentState.error),
              ),
              RoomAgent(
                tab: 't-blk',
                title: 'deploy-pr',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        // Header sits above the section tabs; Nodes tab is active by default.
        final headerY = tester
            .getTopLeft(find.byKey(const ValueKey('room-header')))
            .dy;
        final tabsY = tester
            .getTopLeft(find.byKey(const ValueKey('room-section-tabs')))
            .dy;
        expect(headerY, lessThan(tabsY));
        expect(find.text('gpu'), findsOneWidget);
        expect(find.text('laptop'), findsOneWidget);

        // Switch to Agents tab.
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        // Idle agent is included.
        expect(find.text('shell'), findsOneWidget);

        // Flat urgency ordering: blocked -> error -> done -> working -> idle.
        final blkY = tester
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:laptop:t-blk')),
            )
            .dy;
        final errY = tester
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:laptop:t-err')),
            )
            .dy;
        final doneY = tester
            .getTopLeft(find.byKey(const ValueKey('room-agent-row:gpu:t-done')))
            .dy;
        final workY = tester
            .getTopLeft(find.byKey(const ValueKey('room-agent-row:gpu:t-work')))
            .dy;
        final idleY = tester
            .getTopLeft(find.byKey(const ValueKey('room-agent-row:gpu:t-idle')))
            .dy;
        expect(blkY, lessThan(errY));
        expect(errY, lessThan(doneY));
        expect(doneY, lessThan(workY));
        expect(workY, lessThan(idleY));

        // Blocked row identifies kind with compact pill ('Permission').
        expect(find.text('Permission'), findsOneWidget);

        // Only urgent states (blocked + error) carry a status pill.
        expect(find.byType(TunnStatusPill), findsNWidgets(2));
      },
    );

    testWidgets('tapping an agent row passes initialTabId to onOpenTerminal', (
      tester,
    ) async {
      RoomNode? openedNode;
      String? openedTabId;
      final controller = await readyController(const [
        RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          agents: [
            RoomAgent(
              tab: 'pane-42',
              title: 'fix-tests',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.question,
              ),
            ),
          ],
        ),
      ]);

      await tester.pumpWidget(
        wrap(
          controller,
          onTerminal: (node, {String? initialTabId}) {
            openedNode = node;
            openedTabId = initialTabId;
          },
        ),
      );
      await tester.pumpAndSettle();

      await tester.tap(find.text('Agents'));
      await tester.pumpAndSettle();

      await tester.tap(
        find.byKey(const ValueKey('room-agent-row:laptop:pane-42')),
      );
      await tester.pump();

      expect(openedNode?.name, 'laptop');
      expect(openedTabId, 'pane-42');
    });

    testWidgets(
      'deterministically orders same-state agents by node name then tab id',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'zebra',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 'tab-2',
                title: 'z2',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 'tab-1',
                title: 'z1',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
          RoomNode(
            name: 'alpha',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 'tab-9',
                title: 'a9',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final a9Y = tester
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:alpha:tab-9')),
            )
            .dy;
        final z1Y = tester
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:zebra:tab-1')),
            )
            .dy;
        final z2Y = tester
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:zebra:tab-2')),
            )
            .dy;
        expect(a9Y, lessThan(z1Y));
        expect(z1Y, lessThan(z2Y));
      },
    );

    testWidgets(
      'renders all agent rows and node cards without overflow at 320pt',
      (tester) async {
        tester.view.physicalSize = const Size(320, 1200);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            platform: 'linux/amd64',
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'deploy-pr',
                workspace: 'ws-1',
                workspaceLabel: 'platform-backend',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
              RoomAgent(
                tab: 't-err',
                title: 'lint-fix',
                workspace: 'ws-1',
                workspaceLabel: 'platform-backend',
                status: AgentStatus(state: AgentState.error),
              ),
              RoomAgent(
                tab: 't-done',
                title: 'eval-run',
                workspace: 'ws-1',
                workspaceLabel: 'platform-backend',
                status: AgentStatus(state: AgentState.done),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'train-model',
                workspace: 'ws-1',
                workspaceLabel: 'platform-backend',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 't-idle',
                title: 'idle-shell',
                workspace: 'ws-1',
                workspaceLabel: 'platform-backend',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);

        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byType(TunnStatusPill), findsNWidgets(2));
      },
    );

    testWidgets(
      'renders agent harness icon, status pill/dot, SSH host:location, progress, and elapsed time',
      (tester) async {
        final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Antigravity',
                app: 'antigravity',
                cwdLabel: 'app',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  msg: 'Approve rm -rf build/',
                  since: '2026-12-06T07:59:00Z',
                ),
                since: '2026-12-06T07:59:00Z',
              ),
              RoomAgent(
                tab: 't-work',
                title: 'Fix OAuth token refresh',
                app: 'claude',
                workspaceLabel: 'main',
                cwdLabel: 'auth-svc',
                status: AgentStatus(
                  state: AgentState.working,
                  msg: 'Running auth_test.go',
                  progress: 65,
                  since: '2026-12-06T07:52:00Z',
                ),
                since: '2026-12-06T07:52:00Z',
              ),
              RoomAgent(
                tab: 't-done',
                title: 'Fix keyboard inset',
                app: 'claude',
                cwdLabel: 'app',
                status: AgentStatus(
                  state: AgentState.done,
                  since: '2026-12-06T07:50:00Z',
                ),
                since: '2026-12-06T07:50:00Z',
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller, clock: () => fixedNow));
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final blkRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-blk'),
        );
        expect(
          tester
              .widget<AgentHarnessIcon>(
                find.descendant(
                  of: blkRow,
                  matching: find.byType(AgentHarnessIcon),
                ),
              )
              .harness,
          'antigravity',
        );
        expect(
          find.descendant(
            of: blkRow,
            matching: find.text('Approve rm -rf build/'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('workstation-a:app')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('Permission')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('5m')),
          findsOneWidget,
        );

        final workRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-work'),
        );
        expect(
          find.descendant(
            of: workRow,
            matching: find.text('Fix OAuth token refresh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: workRow,
            matching: find.text('workstation-a:main / auth-svc'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.text('65%')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.byType(AgentStatusDot)),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );

        final doneRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-done'),
        );
        final doneDot = tester.widget<AgentStatusDot>(
          find.descendant(of: doneRow, matching: find.byType(AgentStatusDot)),
        );
        expect(
          doneDot.color,
          AppPalette.catppuccin.success.withValues(alpha: 0.5),
        );
        expect(
          find.descendant(of: doneRow, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
      },
    );
  });

  group('swipe-left to close agent tab', () {
    Future<RoomController> readyNeutralController(
      List<RoomNode> nodes, {
      String room = 'ab12',
    }) async {
      final repository = InMemoryRoomRepository(paired: true);
      final client = FakeRoomClient(
        info: RoomInfo(room: room, self: 'alice', nodes: nodes),
      );
      final controller = RoomController(repository, client);
      await controller.init();
      return controller;
    }

    Future<void> swipeLeftToClose(WidgetTester tester, Finder finder) async {
      await tester.drag(finder, const Offset(-500, 0));
      await tester.pumpAndSettle();
    }

    testWidgets(
      'dragging left reveals danger-tinted delete background and full swipe-left calls onCloseAgentTab without opening terminal',
      (tester) async {
        RoomNode? closedNode;
        RoomAgent? closedAgent;
        var openCalls = 0;
        final controller = await readyNeutralController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'fix-tests',
                status: AgentStatus(state: AgentState.idle),
              ),
              RoomAgent(
                tab: 't-2',
                title: 'keep-alive',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            onTerminal: (_, {String? initialTabId}) => openCalls += 1,
            onCloseAgentTab: (node, agent) async {
              closedNode = node;
              closedAgent = agent;
              return true;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:t-1'),
        );
        final dismissFinder = find.ancestor(
          of: rowFinder,
          matching: find.byType(Dismissible),
        );
        expect(dismissFinder, findsOneWidget);
        expect(
          tester.widget<Dismissible>(dismissFinder).direction,
          DismissDirection.endToStart,
        );

        // Partial drag left reveals the danger-tinted delete background.
        final gesture = await tester.startGesture(tester.getCenter(rowFinder));
        await gesture.moveBy(const Offset(-40, 0));
        await tester.pump();
        await gesture.moveBy(const Offset(-120, 0));
        await tester.pump();

        final iconFinder = find.descendant(
          of: dismissFinder,
          matching: find.byIcon(Icons.delete_outline_rounded),
        );
        expect(iconFinder, findsOneWidget);
        final scheme = Theme.of(
          tester.element(find.byType(RoomPage)),
        ).colorScheme;
        final icon = tester.widget<Icon>(iconFinder);
        expect(icon.color, scheme.error);

        final bgContainer = tester.widget<Container>(
          find.ancestor(of: iconFinder, matching: find.byType(Container)).first,
        );
        expect(bgContainer.alignment, Alignment.centerRight);
        final decoration = bgContainer.decoration! as BoxDecoration;
        expect(decoration.color, scheme.error.withValues(alpha: 0.16));
        expect(
          decoration.borderRadius,
          BorderRadius.circular(TunnRadius.control),
        );

        // Complete the swipe-left past the dismiss threshold.
        await gesture.moveBy(const Offset(-400, 0));
        await gesture.up();
        await tester.pumpAndSettle();

        expect(closedNode?.name, 'laptop');
        expect(closedAgent?.tab, 't-1');
        expect(openCalls, 0);
        expect(rowFinder, findsNothing);

        // Tapping the remaining agent row still opens its terminal.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:laptop:t-2')),
        );
        await tester.pump();
        expect(openCalls, 1);
      },
    );

    testWidgets(
      'swiping left immediately removes row and hides Agents header when last',
      (tester) async {
        final completer = Completer<bool>();
        RoomNode? closedNode;
        RoomAgent? closedAgent;

        final controller = await readyNeutralController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'eval-run',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            onCloseAgentTab: (node, agent) {
              closedNode = node;
              closedAgent = agent;
              return completer.future;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );

        // Immediately hidden optimistically (no dialog, no waiting on RPC).
        expect(find.byType(AlertDialog), findsNothing);
        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-empty-agents-card')),
          findsOneWidget,
        );
        expect(closedNode?.name, 'laptop');
        expect(closedAgent?.tab, 't-1');

        completer.complete(true);
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-empty-agents-card')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'returning false rolls back the row, shows error SnackBar, and allows retry',
      (tester) async {
        var attempt = 0;
        final firstCompleter = Completer<bool>();
        final secondCompleter = Completer<bool>();
        var openedCount = 0;

        final controller = await readyNeutralController(const [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-2',
                title: 'lint-fix',
                status: AgentStatus(state: AgentState.error),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            onTerminal: (_, {String? initialTabId}) => openedCount += 1,
            onCloseAgentTab: (_, _) {
              attempt += 1;
              return attempt == 1
                  ? firstCompleter.future
                  : secondCompleter.future;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-2'),
        );

        await swipeLeftToClose(tester, rowFinder);
        expect(rowFinder, findsNothing);

        firstCompleter.complete(false);
        await tester.pumpAndSettle();

        expect(rowFinder, findsOneWidget);
        expect(
          find.text('Could not close tab on workstation-a.'),
          findsOneWidget,
        );

        // Row is interactive again.
        await tester.tap(rowFinder);
        await tester.pump();
        expect(openedCount, 1);

        // Retry swipe-left succeeds.
        await swipeLeftToClose(tester, rowFinder);
        expect(attempt, 2);
        expect(rowFinder, findsNothing);

        secondCompleter.complete(true);
        await tester.pumpAndSettle();
        expect(rowFinder, findsNothing);
      },
    );

    testWidgets(
      'throwing from callback rolls back the row, shows error SnackBar, and allows retry',
      (tester) async {
        var attempt = 0;
        final controller = await readyNeutralController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-err',
                title: 'build-app',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            onCloseAgentTab: (_, _) async {
              attempt += 1;
              if (attempt == 1) {
                throw StateError('boom');
              }
              return true;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:t-err'),
        );

        await swipeLeftToClose(tester, rowFinder);

        expect(rowFinder, findsOneWidget);
        expect(find.text('Could not close tab on laptop.'), findsOneWidget);

        // Retry succeeds after the throw rolled back cleanly.
        await swipeLeftToClose(tester, rowFinder);
        expect(attempt, 2);
        expect(rowFinder, findsNothing);
      },
    );

    testWidgets(
      'offline node agent row and null callback use DismissDirection.none and cannot be swiped closed',
      (tester) async {
        var closeCalls = 0;
        final controller = await readyNeutralController(const [
          RoomNode(
            name: 'workstation-b',
            status: NodeStatus.offline,
            agents: [
              RoomAgent(
                tab: 't-off',
                title: 'offline-agent',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-on',
                title: 'online-agent',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
        ]);

        final offlineRowFinder = find.byKey(
          const ValueKey('room-agent-row:workstation-b:t-off'),
        );
        final onlineRowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:t-on'),
        );
        final offlineDismissFinder = find.ancestor(
          of: offlineRowFinder,
          matching: find.byType(Dismissible),
        );
        final onlineDismissFinder = find.ancestor(
          of: onlineRowFinder,
          matching: find.byType(Dismissible),
        );

        // With callback: offline uses DismissDirection.none, online uses endToStart.
        await tester.pumpWidget(
          wrap(
            controller,
            onCloseAgentTab: (_, _) async {
              closeCalls += 1;
              return true;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        expect(
          tester.widget<Dismissible>(offlineDismissFinder).direction,
          DismissDirection.none,
        );
        expect(
          tester.widget<Dismissible>(onlineDismissFinder).direction,
          DismissDirection.endToStart,
        );

        await swipeLeftToClose(tester, offlineRowFinder);
        expect(offlineRowFinder, findsOneWidget);
        expect(closeCalls, 0);

        // Without callback: online uses DismissDirection.none too.
        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        expect(
          tester.widget<Dismissible>(onlineDismissFinder).direction,
          DismissDirection.none,
        );
        await swipeLeftToClose(tester, onlineRowFinder);
        expect(onlineRowFinder, findsOneWidget);
        expect(closeCalls, 0);
      },
    );

    testWidgets(
      'going offline mid-dismiss remounts the row cleanly without a Dismissible error',
      (tester) async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-1',
                    title: 'active-agent',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        await controller.init();

        var closeCalls = 0;
        await tester.pumpWidget(
          wrap(
            controller,
            onCloseAgentTab: (_, _) async {
              closeCalls += 1;
              return true;
            },
          ),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-1'),
        );
        // Drag past dismiss threshold and release so Dismissible enters its
        // resize animation (confirmDismiss returns true).
        await tester.drag(rowFinder, const Offset(-500, 0));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        // Flip the node offline before the resize animation finishes.
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.offline,
              agents: [
                RoomAgent(
                  tab: 't-1',
                  title: 'active-agent',
                  status: AgentStatus(state: AgentState.working),
                ),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(closeCalls, 0);
        expect(rowFinder, findsOneWidget);
        expect(
          tester
              .widget<Dismissible>(
                find.ancestor(
                  of: rowFinder,
                  matching: find.byType(Dismissible),
                ),
              )
              .direction,
          DismissDirection.none,
        );
      },
    );

    testWidgets(
      'reconciles optimistically closed keys after room refresh removes the agent',
      (tester) async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'alice',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-1',
                    title: 'first-run',
                    status: AgentStatus(state: AgentState.idle),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        await controller.init();

        await tester.pumpWidget(
          wrap(controller, onCloseAgentTab: (_, _) async => true),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        // Close t-1 optimistically via swipe-left.
        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        expect(find.text('first-run'), findsNothing);

        // Room refresh reports t-1 is gone -> _closedKeys reconciles.
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'alice',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        );
        await controller.refresh();
        await tester.pumpAndSettle();

        // Later a new tab reusing id t-1 appears -> should be visible.
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'alice',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 't-1',
                  title: 'second-run',
                  status: AgentStatus(state: AgentState.idle),
                ),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpAndSettle();

        expect(find.text('second-run'), findsOneWidget);
      },
    );

    testWidgets(
      'does not poison _closedKeys when room refresh removes tab before close resolves',
      (tester) async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'alice',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-1',
                    title: 'first-run',
                    status: AgentStatus(state: AgentState.idle),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        await controller.init();

        final completer = Completer<bool>();
        await tester.pumpWidget(
          wrap(controller, onCloseAgentTab: (_, _) => completer.future),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        expect(find.text('first-run'), findsNothing);

        // Watch/refresh removes t-1 BEFORE the close RPC resolves.
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'alice',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        );
        await controller.refresh();
        await tester.pump();

        // Now the close RPC resolves true -> must not leave a stale tombstone.
        completer.complete(true);
        await tester.pumpAndSettle();

        // Next snapshot reuses id t-1 -> must render cleanly.
        client.info = const RoomInfo(
          room: 'ab12',
          self: 'alice',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 't-1',
                  title: 'reused-tab',
                  status: AgentStatus(state: AgentState.idle),
                ),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpAndSettle();

        expect(find.text('reused-tab'), findsOneWidget);
      },
    );

    testWidgets(
      'resets closed state and ignores stale completion across room switch and controller swap',
      (tester) async {
        final repository = InMemoryRoomRepository(paired: true);
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'room-a',
            self: 'alice',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-1',
                    title: 'room-a-agent-1',
                    status: AgentStatus(state: AgentState.working),
                  ),
                  RoomAgent(
                    tab: 't-2',
                    title: 'room-a-agent-2',
                    status: AgentStatus(state: AgentState.idle),
                  ),
                ],
              ),
            ],
          ),
        );
        final controller = RoomController(repository, client);
        await controller.init();

        final firstCompleter = Completer<bool>();
        await tester.pumpWidget(
          wrap(controller, onCloseAgentTab: (_, _) => firstCompleter.future),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.text('Agents'));
        await tester.pumpAndSettle();

        // Start closing t-1 (optimistically hidden, in-flight).
        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        expect(find.text('room-a-agent-1'), findsNothing);

        // Switch directly to another room that also has laptop:t-1 and laptop:t-2.
        client.info = const RoomInfo(
          room: 'room-b',
          self: 'alice',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                RoomAgent(
                  tab: 't-1',
                  title: 'room-b-agent-1',
                  status: AgentStatus(state: AgentState.working),
                ),
                RoomAgent(
                  tab: 't-2',
                  title: 'room-b-agent-2',
                  status: AgentStatus(state: AgentState.idle),
                ),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpAndSettle();

        // New room's agents must not inherit the previous room's closed state.
        expect(find.text('room-b-agent-1'), findsOneWidget);
        expect(find.text('room-b-agent-2'), findsOneWidget);

        // Stale failure from room-a must be ignored (no SnackBar, rows untouched).
        firstCompleter.complete(false);
        await tester.pumpAndSettle();
        expect(find.text('room-b-agent-1'), findsOneWidget);
        expect(find.text('room-b-agent-2'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);

        // Now swap the controller instance while a close is in flight.
        final secondCompleter = Completer<bool>();
        await tester.pumpWidget(
          wrap(controller, onCloseAgentTab: (_, _) => secondCompleter.future),
        );
        await tester.pumpAndSettle();

        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        expect(find.text('room-b-agent-1'), findsNothing);

        final nextController = await readyNeutralController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'room-c-agent-1',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ], room: 'room-c');

        await tester.pumpWidget(
          wrap(
            nextController,
            onCloseAgentTab: (_, _) => secondCompleter.future,
          ),
        );
        await tester.pumpAndSettle();

        expect(find.text('room-c-agent-1'), findsOneWidget);

        secondCompleter.complete(false);
        await tester.pumpAndSettle();
        expect(find.text('room-c-agent-1'), findsOneWidget);
        expect(find.byType(SnackBar), findsNothing);
      },
    );

    testWidgets(
      'capsule section bar orders Nodes | Agents | Web, shows live counts, urgent dot for blocked/error, and semantics',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'approve-pr',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'building',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
          RoomNode(name: 'gpu', status: NodeStatus.offline),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            activeWebTabCount: 3,
            webSectionBuilder: (_) => const Text('Web Hub Body'),
          ),
        );
        await tester.pumpAndSettle();

        final nodesSeg = find.byKey(const ValueKey('room-section-nodes'));
        final agentsSeg = find.byKey(const ValueKey('room-section-agents'));
        final webSeg = find.byKey(const ValueKey('room-section-web'));
        expect(nodesSeg, findsOneWidget);
        expect(agentsSeg, findsOneWidget);
        expect(webSeg, findsOneWidget);
        expect(
          tester.getTopLeft(nodesSeg).dx,
          lessThan(tester.getTopLeft(agentsSeg).dx),
        );
        expect(
          tester.getTopLeft(agentsSeg).dx,
          lessThan(tester.getTopLeft(webSeg).dx),
        );

        // Separate label and count texts inside each segment.
        expect(
          find.descendant(of: nodesSeg, matching: find.text('Nodes')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: nodesSeg, matching: find.text('2')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: agentsSeg, matching: find.text('Agents')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: agentsSeg, matching: find.text('2')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: webSeg, matching: find.text('Web')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: webSeg, matching: find.text('3')),
          findsOneWidget,
        );
        // Urgent dot shown when a blocked agent is visible.
        expect(
          find.descendant(
            of: agentsSeg,
            matching: find.byKey(
              const ValueKey('room-section-agents-urgent-dot'),
            ),
          ),
          findsOneWidget,
        );

        // Semantics reflects selected state across all three segments.
        final nodesSem = tester.widget<Semantics>(
          find
              .ancestor(of: nodesSeg, matching: find.byType(Semantics))
              .first,
        );
        final agentsSem = tester.widget<Semantics>(
          find
              .ancestor(of: agentsSeg, matching: find.byType(Semantics))
              .first,
        );
        final webSem = tester.widget<Semantics>(
          find.ancestor(of: webSeg, matching: find.byType(Semantics)).first,
        );
        expect(nodesSem.properties.button, isTrue);
        expect(nodesSem.properties.selected, isTrue);
        expect(agentsSem.properties.button, isTrue);
        expect(agentsSem.properties.selected, isFalse);
        expect(webSem.properties.button, isTrue);
        expect(webSem.properties.selected, isFalse);
        expect(find.text('Web Hub Body'), findsNothing);

        // Switching to Web renders webSectionBuilder and updates semantics.
        await tester.tap(webSeg);
        await tester.pumpAndSettle();
        expect(find.text('Web Hub Body'), findsOneWidget);
        final webSemAfter = tester.widget<Semantics>(
          find.ancestor(of: webSeg, matching: find.byType(Semantics)).first,
        );
        expect(webSemAfter.properties.selected, isTrue);

        // Non-urgent agents (working/done/idle) do NOT show the urgent dot.
        controller.applyWatchedRoom(
          const RoomInfo(
            room: 'ab12',
            self: 'meng',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  RoomAgent(
                    tab: 't-work',
                    title: 'building',
                    status: AgentStatus(state: AgentState.working),
                  ),
                ],
              ),
            ],
          ),
        );
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('room-section-agents-urgent-dot')),
          findsNothing,
        );
        expect(
          find.descendant(of: nodesSeg, matching: find.text('1')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: agentsSeg, matching: find.text('1')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'controlled section and onSectionChanged drive active Room section',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-1',
                title: 'active-task',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ]);

        var currentSection = RoomSection.agents;
        final reported = <RoomSection>[];
        late StateSetter setHostState;
        await tester.pumpWidget(
          StatefulBuilder(
            builder: (context, setState) {
              setHostState = setState;
              return wrap(
                controller,
                section: currentSection,
                onSectionChanged: (next) {
                  reported.add(next);
                  setState(() => currentSection = next);
                },
              );
            },
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('room-section-nodes')));
        await tester.pumpAndSettle();
        expect(reported, [RoomSection.nodes]);
        expect(find.text('laptop'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('room-section-web')));
        await tester.pumpAndSettle();
        expect(reported, [RoomSection.nodes, RoomSection.web]);

        setHostState(() => currentSection = RoomSection.agents);
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'switching away from Web section unfocuses inline input in both uncontrolled and controlled modes',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(name: 'laptop', status: NodeStatus.online),
        ]);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        Widget webInput(BuildContext context) => TextField(
          key: const ValueKey('test-web-input'),
          focusNode: focusNode,
        );

        // 1. Uncontrolled mode: tap Web, focus input, tap Nodes -> unfocuses.
        await tester.pumpWidget(
          wrap(controller, webSectionBuilder: webInput),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('room-section-web')));
        await tester.pumpAndSettle();
        focusNode.requestFocus();
        await tester.pump();
        expect(focusNode.hasFocus, isTrue);

        await tester.tap(find.byKey(const ValueKey('room-section-nodes')));
        await tester.pumpAndSettle();
        expect(focusNode.hasFocus, isFalse);

        // 2. Controlled mode: programmatic section change away from Web -> unfocuses.
        var section = RoomSection.web;
        late StateSetter setHostState;
        await tester.pumpWidget(
          StatefulBuilder(
            builder: (context, setState) {
              setHostState = setState;
              return wrap(
                controller,
                section: section,
                onSectionChanged: (next) => setState(() => section = next),
                webSectionBuilder: webInput,
              );
            },
          ),
        );
        await tester.pumpAndSettle();
        focusNode.requestFocus();
        await tester.pump();
        expect(focusNode.hasFocus, isTrue);

        setHostState(() => section = RoomSection.agents);
        await tester.pumpAndSettle();
        expect(focusNode.hasFocus, isFalse);
      },
    );

    testWidgets(
      'capsule section bar renders without overflow at 320pt width and 3.0x text scale',
      (tester) async {
        tester.view.physicalSize = const Size(320, 640);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            status: NodeStatus.online,
            agents: [
              RoomAgent(
                tab: 't-err',
                title: 'build-failed',
                status: AgentStatus(state: AgentState.error),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          MediaQuery(
            data: const MediaQueryData(
              size: Size(320, 640),
              textScaler: TextScaler.linear(3.0),
            ),
            child: wrap(controller, activeWebTabCount: 12),
          ),
        );
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byKey(const ValueKey('room-section-tabs')), findsOneWidget);
        expect(find.byKey(const ValueKey('room-section-web')), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-section-agents-urgent-dot')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'tapping a sleeping node agent opens terminal while tapping an offline node agent shows SnackBar',
      (tester) async {
        final opened = <(String, String?)>[];
        final controller = await readyController(const [
          RoomNode(
            name: 'sandbox',
            status: NodeStatus.sleeping,
            agents: [
              RoomAgent(
                tab: 'p-sleep',
                title: 'waking-agent',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
          RoomNode(
            name: 'workstation-b',
            status: NodeStatus.offline,
            agents: [
              RoomAgent(
                tab: 'p-off',
                title: 'stale-agent',
                status: AgentStatus(state: AgentState.error),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(
          wrap(
            controller,
            onTerminal: (node, {String? initialTabId}) {
              opened.add((node.name, initialTabId));
            },
          ),
        );
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(const ValueKey('room-section-agents')));
        await tester.pumpAndSettle();

        // Sleeping node agent opens terminal with its tab id.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:sandbox:p-sleep')),
        );
        await tester.pump();
        expect(opened, [('sandbox', 'p-sleep')]);

        // Offline node agent shows concise snackbar and does not open terminal.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:workstation-b:p-off')),
        );
        await tester.pump();
        expect(opened, [('sandbox', 'p-sleep')]);
        expect(find.text('workstation-b is offline'), findsOneWidget);
      },
    );
  });
}

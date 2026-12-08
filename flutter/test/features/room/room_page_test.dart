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
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';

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
    VoidCallback? onAppearance,
    VoidCallback? onRoomInfo,
    VoidCallback? onDisconnect,
    BrowserWorkspaceController? browser,
    TerminalWorkspaceController? workspace,
    DateTime Function() clock = DateTime.now,
  }) {
    final ws =
        workspace ?? TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(ws.dispose);
    final bws = browser ?? browserWorkspace();
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        hasOpenWork: () => ws.sessions.isNotEmpty || bws.tabCount > 0,
        sessionListenable: ws,
        isSessionLive: (node) => ws.sessions.any(
          (session) => session.host.id == controller.hostFor(node).id,
        ),
        onEndSession: (node) {
          final hostId = controller.hostFor(node).id;
          for (final session in ws.sessions) {
            if (session.host.id == hostId) {
              unawaited(ws.close(session));
              break;
            }
          }
        },
        palette: AppPalette.catppuccin,
        onOpenTerminal: onTerminal ?? (_, {String? initialTabId}) {},
        onOpenAppearance: onAppearance ?? () {},
        onOpenRoomInfo: onRoomInfo ?? () {},
        onLock: () {},
        onDisconnect: onDisconnect ?? () {},
        clock: clock,
      ),
    );
  }

  testWidgets('renders the room header and every node', (tester) async {
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        platform: 'darwin/arm64',
        note: 'my laptop',
      ),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.text('ab12'), findsOneWidget);
    expect(find.textContaining('you are meng'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
    expect(find.textContaining('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.textContaining('offline'), findsOneWidget);
  });

  testWidgets('tapping an online node opens its terminal', (tester) async {
    RoomNode? opened;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(
        controller,
        onTerminal: (node, {String? initialTabId}) => opened = node,
      ),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('laptop'));
    await tester.pump();

    expect(opened?.name, 'laptop');
  });

  testWidgets('an offline node is not tappable', (tester) async {
    var taps = 0;
    final controller = await readyController(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(
      wrap(controller, onTerminal: (_, {String? initialTabId}) => taps += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('gpu'));
    await tester.pump();

    expect(taps, 0);
  });

  // The room list is the session switcher: the node card distinguishes
  // offline / online / online-with-a-live-session.
  Color dotColor(WidgetTester tester, String nodeName) {
    final container = tester.widget<Container>(
      find.descendant(
        of: find.ancestor(of: find.text(nodeName), matching: find.byType(Card)),
        matching: find.byKey(const ValueKey('node-status-dot')),
      ),
    );
    return (container.decoration! as BoxDecoration).color!;
  }

  testWidgets('an offline node shows a gray dot and no session badge', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'gpu'), isNot(const Color(0xFF22C55E)));
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('an online node with no session shows a plain green dot', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'laptop'), const Color(0xFF22C55E));
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('an online node with a live session shows the session badge', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    expect(dotColor(tester, 'laptop'), const Color(0xFF22C55E));
    expect(find.byKey(const ValueKey('node-session-badge')), findsOneWidget);
    expect(find.textContaining('session live'), findsOneWidget);
  });

  testWidgets('long-press ends a live session after confirming', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    await tester.longPress(find.text('laptop'));
    await tester.pumpAndSettle();

    expect(find.text('End session?'), findsOneWidget);
    await tester.tap(find.text('End session'));
    await tester.pumpAndSettle();

    expect(workspace.sessions, isEmpty);
    expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
  });

  testWidgets('cancelling the end-session dialog keeps the session', (
    tester,
  ) async {
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    workspace.open(controller.hostFor(node));

    await tester.pumpWidget(wrap(controller, workspace: workspace));
    await tester.pumpAndSettle();

    await tester.longPress(find.text('laptop'));
    await tester.pumpAndSettle();
    await tester.tap(find.text('Cancel'));
    await tester.pumpAndSettle();

    expect(workspace.sessions, hasLength(1));
    expect(find.byKey(const ValueKey('node-session-badge')), findsOneWidget);
  });

  testWidgets('an empty room shows the add-a-node hint', (tester) async {
    final controller = await readyController(const []);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.textContaining('No nodes yet'), findsOneWidget);
  });

  testWidgets('the room menu offers Appearance, trusted keys, and lock', (
    tester,
  ) async {
    var appearanceOpened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(
      wrap(controller, onAppearance: () => appearanceOpened += 1),
    );
    await tester.pumpAndSettle();

    await tester.tap(
      find.byWidgetPredicate((widget) => widget is PopupMenuButton),
    );
    await tester.pumpAndSettle();

    expect(find.text('Appearance'), findsOneWidget);
    expect(find.text('Trusted host keys'), findsNothing);
    expect(find.text('Diagnose'), findsNothing);
    expect(find.text('Room info'), findsNothing);
    expect(find.text('Lock'), findsOneWidget);
    expect(find.text('Disconnect'), findsOneWidget);
    expect(find.text('Saved machines'), findsNothing);

    await tester.tap(find.text('Appearance'));
    await tester.pumpAndSettle();

    expect(appearanceOpened, 1);
  });

  testWidgets(
    'the room overflow popup opens below the button with comfortable width',
    (tester) async {
      tester.view.devicePixelRatio = 2.0;
      tester.view.physicalSize = const Size(393 * 2, 852 * 2);
      tester.view.padding = const FakeViewPadding(top: 59 * 2, bottom: 34 * 2);
      addTearDown(tester.view.reset);

      final controller = await readyController(const [
        RoomNode(name: 'laptop', online: true),
      ]);

      await tester.pumpWidget(wrap(controller));
      await tester.pumpAndSettle();

      final buttonFinder = find.byWidgetPredicate(
        (widget) => widget is PopupMenuButton,
      );
      final buttonRect = tester.getRect(buttonFinder);

      await tester.tap(buttonFinder);
      await tester.pumpAndSettle();

      final menuFinder = find
          .ancestor(
            of: find.text('Appearance'),
            matching: find.byType(Material),
          )
          .first;
      final menuRect = tester.getRect(menuFinder);

      expect(menuRect.top, greaterThanOrEqualTo(buttonRect.bottom));
      expect(menuRect.width, greaterThanOrEqualTo(216));
    },
  );

  testWidgets('the room header shows the room, your identity and node counts', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
      RoomNode(name: 'nas', online: true),
      RoomNode(name: 'gpu', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    // No probe runs on mount, so nothing animates and the tree settles.
    await tester.pumpAndSettle();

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
      RoomNode(name: 'laptop', online: false),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.byKey(const ValueKey('room-header-summary')), findsOneWidget);
    expect(find.text('1 node · 0 online'), findsOneWidget);
  });

  testWidgets('tapping the room header opens Room info', (tester) async {
    var roomInfoOpened = 0;
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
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
      RoomNode(name: 'laptop', online: true),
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
    const node = RoomNode(name: 'laptop', online: true);
    final controller = await readyController(const [node]);
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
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
      RoomNode(name: 'laptop', online: true),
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

  testWidgets('a node card carries no per-node NAT / edge toggle', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    // Neither the header nor a node card carries a NAT/edge affordance (it
    // lives on the Room info page); the Browser has its own tab in AppShell.
    expect(find.byIcon(Icons.travel_explore_rounded), findsNothing);
    expect(find.byIcon(Icons.folder_outlined), findsNothing);
    expect(find.byTooltip('Browser'), findsNothing);
    expect(find.byKey(const ValueKey('room-browser-entry')), findsNothing);
  });

  testWidgets(
    'a node card ellipsizes a long description and shows a trailing chevron',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'gpu-box',
          online: true,
          platform: 'linux/amd64',
          note:
              'A long description that runs on and on well past the second '
              'line, clipping mid-sentence without an ellipsis if unhandled',
        ),
        RoomNode(name: 'raspberry', online: false),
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

  testWidgets('carries no Browser entry or AppBar action', (tester) async {
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(
      find.descendant(
        of: find.byType(AppBar),
        matching: find.byTooltip('Browser'),
      ),
      findsNothing,
    );
    expect(find.byKey(const ValueKey('room-browser-entry')), findsNothing);
  });

  group('cross-node Agents section', () {
    testWidgets('is hidden when there are no agents', (tester) async {
      final controller = await readyController(const [
        RoomNode(name: 'laptop', online: true),
      ]);

      await tester.pumpWidget(wrap(controller));
      await tester.pumpAndSettle();

      expect(
        find.byWidgetPredicate(
          (w) => w is TunnSectionLabel && w.label == 'Agents',
        ),
        findsNothing,
      );
      expect(find.text('AGENTS'), findsNothing);
    });

    testWidgets(
      'shows Nodes before Agents, includes idle agents, and orders flat list '
      'blocked -> error -> done -> working -> idle',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'gpu',
            online: true,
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
            online: true,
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

        // Section order: Header -> Nodes -> Agents.
        final headerY = tester
            .getTopLeft(find.byKey(const ValueKey('room-header')))
            .dy;
        final nodesLabelY = tester.getTopLeft(find.text('NODES')).dy;
        final agentsLabelY = tester.getTopLeft(find.text('AGENTS')).dy;
        expect(headerY, lessThan(nodesLabelY));
        expect(nodesLabelY, lessThan(agentsLabelY));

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
          online: true,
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
            online: true,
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
            online: true,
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
            online: true,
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
        expect(find.byType(TunnStatusPill), findsNWidgets(2));
      },
    );

    testWidgets(
      'renders agent rows with title primary line and SSH-colon host:location subtitle without chevrons',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            online: true,
            agents: [
              RoomAgent(
                tab: 'w1:p0',
                title: '1',
                workspaceLabel: 'backend',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 'w2:p0',
                title: 'webapp',
                workspaceLabel: 'webapp',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
          RoomNode(
            name: 'gpu',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-plain',
                title: 'fix-tests',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        final numberedRow = find.byKey(
          const ValueKey('room-agent-row:laptop:w1:p0'),
        );
        expect(
          find.descendant(of: numberedRow, matching: find.text('1')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: numberedRow, matching: find.text('laptop:backend')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: numberedRow, matching: find.textContaining('/')),
          findsNothing,
        );
        expect(
          find.descendant(
            of: numberedRow,
            matching: find.byIcon(Icons.chevron_right_rounded),
          ),
          findsNothing,
        );

        // When workspaceLabel matches title, subtitle omits the duplicate
        // workspace label and renders only the host name.
        final sameLabelRow = find.byKey(
          const ValueKey('room-agent-row:laptop:w2:p0'),
        );
        expect(
          find.descendant(of: sameLabelRow, matching: find.text('webapp')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: sameLabelRow, matching: find.text('laptop')),
          findsOneWidget,
        );

        final noWorkspaceRow = find.byKey(
          const ValueKey('room-agent-row:gpu:t-plain'),
        );
        expect(
          find.descendant(of: noWorkspaceRow, matching: find.text('fix-tests')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: noWorkspaceRow, matching: find.text('gpu')),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'renders harness icon, promoted msg, secondary msg, working progress, cwdLabel, and elapsed time',
      (tester) async {
        tester.view.physicalSize = const Size(390, 1200);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'Antigravity',
                app: 'antigravity',
                workspaceLabel: '1',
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
                tab: 't-no-app',
                title: 'shell-agent',
                status: AgentStatus(state: AgentState.done),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller, clock: () => fixedNow));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);

        // Promoted blocked msg, Antigravity icon, numeric workspace replaced by
        // cwdLabel ('workstation-a:app'), compact pill ('Permission'), and '5m'.
        final blkRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-blk'),
        );
        final blkIcon = tester.widget<AgentHarnessIcon>(
          find.descendant(of: blkRow, matching: find.byType(AgentHarnessIcon)),
        );
        expect(blkIcon.harness, 'antigravity');
        expect(
          find.descendant(of: blkRow, matching: find.text('Approve rm -rf build/')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('Antigravity')),
          findsNothing,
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

        // Explicit title kept on line 1, secondary msg on line 2, named
        // workspace + cwdLabel combined, tabular '65%' + muted dot (no pill), and '12m'.
        final workRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-work'),
        );
        final workIcon = tester.widget<AgentHarnessIcon>(
          find.descendant(of: workRow, matching: find.byType(AgentHarnessIcon)),
        );
        expect(workIcon.harness, 'claude');
        expect(
          find.descendant(
            of: workRow,
            matching: find.text('Fix OAuth token refresh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.text('Running auth_test.go')),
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
          find.descendant(of: workRow, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
        expect(
          find.descendant(of: workRow, matching: find.byType(AgentStatusDot)),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.text('12m')),
          findsOneWidget,
        );

        // Empty app falls back to AgentStatusDot inside TunnIconWell, plus
        // trailing mint AgentStatusDot for Done (2 dots total, no pill).
        final noAppRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-no-app'),
        );
        expect(
          find.descendant(of: noAppRow, matching: find.byType(AgentHarnessIcon)),
          findsNothing,
        );
        expect(
          find.descendant(of: noAppRow, matching: find.byType(AgentStatusDot)),
          findsNWidgets(2),
        );
        expect(
          find.descendant(of: noAppRow, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
      },
    );

    testWidgets(
      'tints icon wells and renders compact pills only for blocked/error, dots for done/working, and quiet idle',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'laptop',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk',
                title: 'deploy-pr',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
              RoomAgent(
                tab: 't-err',
                title: 'lint-fix',
                app: 'claude',
                status: AgentStatus(state: AgentState.error),
              ),
              RoomAgent(
                tab: 't-done',
                title: 'eval-run',
                app: 'claude',
                status: AgentStatus(state: AgentState.done),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'train-model',
                app: 'claude',
                status: AgentStatus(state: AgentState.working),
              ),
              RoomAgent(
                tab: 't-idle',
                title: 'shell',
                app: 'claude',
                status: AgentStatus(state: AgentState.idle),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        Finder rowOf(String tab) =>
            find.byKey(ValueKey('room-agent-row:laptop:$tab'));
        TunnIconWell wellOf(String tab) => tester.widget<TunnIconWell>(
          find.descendant(of: rowOf(tab), matching: find.byType(TunnIconWell)),
        );
        AgentHarnessIcon iconOf(String tab) => tester.widget<AgentHarnessIcon>(
          find.descendant(
            of: rowOf(tab),
            matching: find.byType(AgentHarnessIcon),
          ),
        );
        TunnStatusPill pillOf(String tab) => tester.widget<TunnStatusPill>(
          find.descendant(
            of: rowOf(tab),
            matching: find.byType(TunnStatusPill),
          ),
        );

        // No agent row renders a trailing chevron.
        for (final tab in const [
          't-blk',
          't-err',
          't-done',
          't-work',
          't-idle',
        ]) {
          expect(
            find.descendant(
              of: rowOf(tab),
              matching: find.byIcon(Icons.chevron_right_rounded),
            ),
            findsNothing,
          );
        }

        // Only blocked and error tint their icon well and render compact pills.
        for (final tab in const ['t-blk', 't-err']) {
          expect(wellOf(tab).tint, isNotNull);
          expect(pillOf(tab).compact, isTrue);
          expect(
            find.descendant(
              of: rowOf(tab),
              matching: find.byType(AgentStatusDot),
            ),
            findsNothing,
          );
        }
        expect(pillOf('t-blk').label, 'Permission');
        expect(pillOf('t-err').label, 'Error');

        // Done uses a neutral monochrome icon well and a mint trailing dot (no pill).
        expect(wellOf('t-done').tint, isNull);
        expect(
          find.descendant(
            of: rowOf('t-done'),
            matching: find.byType(TunnStatusPill),
          ),
          findsNothing,
        );
        final doneDot = tester.widget<AgentStatusDot>(
          find.descendant(
            of: rowOf('t-done'),
            matching: find.byType(AgentStatusDot),
          ),
        );
        expect(doneDot.color, AppPalette.catppuccin.success);
        expect(doneDot.size, 8);

        // Working uses a neutral monochrome icon well and a muted trailing dot (no pill).
        expect(wellOf('t-work').tint, isNull);
        expect(
          find.descendant(
            of: rowOf('t-work'),
            matching: find.byType(TunnStatusPill),
          ),
          findsNothing,
        );
        final workDot = tester.widget<AgentStatusDot>(
          find.descendant(
            of: rowOf('t-work'),
            matching: find.byType(AgentStatusDot),
          ),
        );
        expect(workDot.size, 8);
        expect(workDot.color, isNot(AppPalette.catppuccin.success));

        // Idle uses a dimmed neutral icon well with neither pill nor dot.
        expect(wellOf('t-idle').tint, isNull);
        expect(
          find.descendant(
            of: rowOf('t-idle'),
            matching: find.byType(TunnStatusPill),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: rowOf('t-idle'),
            matching: find.byType(AgentStatusDot),
          ),
          findsNothing,
        );
        expect(iconOf('t-idle').color.a, lessThan(iconOf('t-work').color.a));
      },
    );

    testWidgets(
      'replaces generic harness title with cwd basename and renders Fish-shortened SSH-colon cwd',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-idle',
                title: 'Antigravity',
                app: 'antigravity',
                workspaceLabel: 'tunn.sh',
                cwd: '~/Projects/tunn.sh',
                status: AgentStatus(state: AgentState.idle),
              ),
              RoomAgent(
                tab: 't-work',
                title: 'Claude Code',
                app: 'claude',
                workspaceLabel: 'agent-cwd-fallback',
                cwd: '~/Projects/tunn.sh.worktrees/agent-cwd-fallback',
                status: AgentStatus(state: AgentState.working),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        final idleRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-idle'),
        );
        expect(
          find.descendant(of: idleRow, matching: find.text('tunn.sh')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: idleRow,
            matching: find.text('workstation-a:~/P/tunn.sh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: idleRow, matching: find.text('Antigravity')),
          findsNothing,
        );

        final workRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-work'),
        );
        expect(
          find.descendant(of: workRow, matching: find.text('agent-cwd-fallback')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: workRow,
            matching: find.text('workstation-a:~/P/t/agent-cwd-fallback'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(of: workRow, matching: find.text('Claude Code')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'dot tooltips announce structured state rather than free-text msg, and blocked fallback uses Blocked pill',
      (tester) async {
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 't-blk-fallback',
                title: 'Claude Code',
                app: 'claude',
                cwd: '~/Projects/tunn.sh',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
              ),
              RoomAgent(
                tab: 't-done-msg',
                title: 'Refactor auth',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.done,
                  msg: 'Updated 14 handlers',
                ),
              ),
              RoomAgent(
                tab: 't-work-msg',
                title: 'Run CI suite',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.working,
                  progress: 45,
                  msg: 'Compiling integration tests',
                ),
              ),
            ],
          ),
        ]);

        await tester.pumpWidget(wrap(controller));
        await tester.pumpAndSettle();

        // Generic title + blocked with empty msg promotes 'Needs permission'
        // to primary text and uses 'Blocked' in the compact pill.
        final blkRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-blk-fallback'),
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('Needs permission')),
          findsOneWidget,
        );
        final blkPill = tester.widget<TunnStatusPill>(
          find.descendant(of: blkRow, matching: find.byType(TunnStatusPill)),
        );
        expect(blkPill.label, 'Blocked');

        // Done dot tooltip announces 'Done', not free-text msg.
        final doneRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-done-msg'),
        );
        final doneTooltip = tester.widget<Tooltip>(
          find.descendant(of: doneRow, matching: find.byType(Tooltip)),
        );
        expect(doneTooltip.message, 'Done');

        // Working dot tooltip announces 'Working 45%', not free-text msg.
        final workRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-work-msg'),
        );
        final workTooltip = tester.widget<Tooltip>(
          find.descendant(of: workRow, matching: find.byType(Tooltip)),
        );
        expect(workTooltip.message, 'Working 45%');
      },
    );

    testWidgets(
      'AgentLocationText handles empty nodeName, empty location, and both empty without stray colons',
      (tester) async {
        await tester.pumpWidget(
          const MaterialApp(
            home: Scaffold(
              body: Column(
                children: [
                  SizedBox(
                    key: ValueKey('loc-both'),
                    child: AgentLocationText(
                      nodeName: 'workstation-a',
                      location: '~/P/tunn.sh',
                    ),
                  ),
                  SizedBox(
                    key: ValueKey('loc-host-only'),
                    child: AgentLocationText(nodeName: 'build-box'),
                  ),
                  SizedBox(
                    key: ValueKey('loc-path-only'),
                    child: AgentLocationText(
                      nodeName: '',
                      location: '~/P/tunn.sh',
                    ),
                  ),
                  SizedBox(
                    key: ValueKey('loc-empty'),
                    child: AgentLocationText(nodeName: '  ', location: '  '),
                  ),
                ],
              ),
            ),
          ),
        );

        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-both')),
            matching: find.text('workstation-a:~/P/tunn.sh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-host-only')),
            matching: find.text('build-box'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-host-only')),
            matching: find.textContaining(':'),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-path-only')),
            matching: find.text('~/P/tunn.sh'),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-path-only')),
            matching: find.textContaining(':'),
          ),
          findsNothing,
        );
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('loc-empty')),
            matching: find.byType(Text),
          ),
          findsNothing,
        );
      },
    );
  });

  testWidgets(
    'overflow menu omits separate Live Activity item and opens Appearance',
    (tester) async {
      var openedAppearance = 0;
      final controller = await readyController(const [
        RoomNode(name: 'laptop', online: true),
      ]);

      await tester.pumpWidget(
        wrap(controller, onAppearance: () => openedAppearance++),
      );
      await tester.pumpAndSettle();

      await tester.tap(find.byIcon(Icons.more_vert));
      await tester.pumpAndSettle();

      expect(find.text('Appearance'), findsOneWidget);
      expect(find.text('Lock'), findsOneWidget);
      expect(find.text('Disconnect'), findsOneWidget);
      expect(find.text('Live Activity'), findsNothing);
      expect(find.text('Live Status'), findsNothing);

      await tester.tap(find.text('Appearance'));
      await tester.pumpAndSettle();
      expect(openedAppearance, 1);
    },
  );
}

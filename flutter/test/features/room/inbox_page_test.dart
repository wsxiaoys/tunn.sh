import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/inbox_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/agent_harness_icon.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  final fixedNow = DateTime.utc(2026, 12, 5, 12, 0, 0);

  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'dev', nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget wrap(
    RoomController controller, {
    Map<String, String> ackedSince = const <String, String>{},
    ValueChanged<InboxItem>? onAck,
    OpenTerminalCallback? onOpenTerminal,
    VoidCallback? onOpenRoomTab,
  }) {
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    return MaterialApp(
      home: InboxPage(
        controller: controller,
        workspace: workspace,
        palette: AppPalette.catppuccin,
        ackedSince: ackedSince,
        onAck: onAck ?? (_) {},
        onOpenTerminal: onOpenTerminal ?? (_, {String? initialTabId}) {},
        onOpenRoomTab: onOpenRoomTab ?? () {},
        onOpenAppearance: () {},
        onLock: () {},
        onDisconnect: () {},
        clock: () => fixedNow,
      ),
    );
  }

  testWidgets(
    'renders flat inbox rows with workspace + node tag, relative time, and no middots or slashes',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'laptop',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-blk',
              title: 'approve-deploy',
              workspace: 'ws-api',
              workspaceLabel: 'api',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
              since: '2026-12-05T11:48:00Z',
            ),
            RoomAgent(
              tab: 'p-done',
              title: '',
              status: AgentStatus(state: AgentState.done),
            ),
          ],
        ),
      ]);

      await tester.pumpWidget(wrap(controller));
      await tester.pumpAndSettle();

      final blkRow = find.byKey(const ValueKey('inbox-item:laptop:p-blk'));
      expect(blkRow, findsOneWidget);
      expect(
        find.descendant(of: blkRow, matching: find.text('approve-deploy')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: blkRow, matching: find.text('api')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: blkRow, matching: find.text('laptop')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: blkRow, matching: find.text('Needs permission')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: blkRow, matching: find.text('12m')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: blkRow, matching: find.textContaining('·')),
        findsNothing,
      );
      expect(
        find.descendant(of: blkRow, matching: find.textContaining('/')),
        findsNothing,
      );

      // Fallback title to tab id when title is empty; empty since omits time.
      final doneRow = find.byKey(const ValueKey('inbox-item:laptop:p-done'));
      expect(
        find.descendant(of: doneRow, matching: find.text('p-done')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: doneRow, matching: find.text('laptop')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: doneRow, matching: find.text('Done')),
        findsOneWidget,
      );
    },
  );

  testWidgets('tapping done auto-acks while tapping blocked or error does not', (
    tester,
  ) async {
    final acked = <InboxItem>[];
    final opened = <(String, String?)>[];
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        agents: [
          RoomAgent(
            tab: 'p-blk',
            title: 'blk-agent',
            status: AgentStatus(state: AgentState.blocked),
            since: '2026-12-05T11:00:00Z',
          ),
          RoomAgent(
            tab: 'p-err',
            title: 'err-agent',
            status: AgentStatus(state: AgentState.error),
            since: '2026-12-05T11:30:00Z',
          ),
          RoomAgent(
            tab: 'p-done',
            title: 'done-agent',
            status: AgentStatus(state: AgentState.done),
            since: '2026-12-05T11:45:00Z',
          ),
        ],
      ),
    ]);

    await tester.pumpWidget(
      wrap(
        controller,
        onAck: acked.add,
        onOpenTerminal: (node, {String? initialTabId}) =>
            opened.add((node.name, initialTabId)),
      ),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.byKey(const ValueKey('inbox-item:laptop:p-blk')));
    await tester.pump();
    expect(acked, isEmpty);
    expect(opened, [('laptop', 'p-blk')]);

    await tester.tap(find.byKey(const ValueKey('inbox-item:laptop:p-err')));
    await tester.pump();
    expect(acked, isEmpty);
    expect(opened, [('laptop', 'p-blk'), ('laptop', 'p-err')]);

    await tester.tap(find.byKey(const ValueKey('inbox-item:laptop:p-done')));
    await tester.pump();
    expect(acked.map((e) => e.agent.tab), ['p-done']);
    expect(opened, [
      ('laptop', 'p-blk'),
      ('laptop', 'p-err'),
      ('laptop', 'p-done'),
    ]);
  });

  testWidgets('swipe-to-dismiss wraps done and error rows but never blocked rows', (
    tester,
  ) async {
    final acked = <String>[];
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        agents: [
          RoomAgent(
            tab: 'p-blk',
            title: 'blk-agent',
            status: AgentStatus(state: AgentState.blocked),
            since: '2026-12-05T11:00:00Z',
          ),
          RoomAgent(
            tab: 'p-err',
            title: 'err-agent',
            status: AgentStatus(state: AgentState.error),
            since: '2026-12-05T11:30:00Z',
          ),
          RoomAgent(
            tab: 'p-done',
            title: 'done-agent',
            status: AgentStatus(state: AgentState.done),
            since: '2026-12-05T11:45:00Z',
          ),
        ],
      ),
    ]);

    await tester.pumpWidget(
      wrap(controller, onAck: (item) => acked.add(item.agent.tab)),
    );
    await tester.pumpAndSettle();

    expect(
      find.ancestor(
        of: find.byKey(const ValueKey('inbox-item:laptop:p-blk')),
        matching: find.byType(Dismissible),
      ),
      findsNothing,
    );
    expect(
      find.ancestor(
        of: find.byKey(const ValueKey('inbox-item:laptop:p-err')),
        matching: find.byType(Dismissible),
      ),
      findsOneWidget,
    );
    expect(
      find.ancestor(
        of: find.byKey(const ValueKey('inbox-item:laptop:p-done')),
        matching: find.byType(Dismissible),
      ),
      findsOneWidget,
    );

    await tester.drag(
      find.byKey(const ValueKey('inbox-item:laptop:p-err')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(acked, ['p-err']);

    await tester.drag(
      find.byKey(const ValueKey('inbox-item:laptop:p-done')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(acked, ['p-err', 'p-done']);
  });

  testWidgets('Inbox Zero shows clean empty state and tappable comma-separated Room hint', (
    tester,
  ) async {
    var openedRoom = 0;
    final controller = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        agents: [
          RoomAgent(tab: 'w1', status: AgentStatus(state: AgentState.working)),
          RoomAgent(tab: 'w2', status: AgentStatus(state: AgentState.working)),
          RoomAgent(tab: 'i1', status: AgentStatus(state: AgentState.idle)),
        ],
      ),
    ]);

    await tester.pumpWidget(
      wrap(controller, onOpenRoomTab: () => openedRoom += 1),
    );
    await tester.pumpAndSettle();

    expect(find.text('All clear'), findsOneWidget);
    expect(find.text('Nothing needs attention'), findsOneWidget);
    expect(find.text('2 working, 1 idle in Room →'), findsOneWidget);
    expect(find.textContaining('·'), findsNothing);

    await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
    await tester.pump();
    expect(openedRoom, 1);
  });

  testWidgets('Inbox Zero omits zero counts and hides hint when no working or idle agents', (
    tester,
  ) async {
    final onlyWorking = await readyController(const [
      RoomNode(
        name: 'laptop',
        online: true,
        agents: [
          RoomAgent(tab: 'w1', status: AgentStatus(state: AgentState.working)),
        ],
      ),
    ]);
    await tester.pumpWidget(wrap(onlyWorking));
    await tester.pumpAndSettle();
    expect(find.text('1 working in Room →'), findsOneWidget);

    final emptyRoom = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);
    await tester.pumpWidget(wrap(emptyRoom));
    await tester.pumpAndSettle();
    expect(find.text('All clear'), findsOneWidget);
    expect(find.byKey(const ValueKey('inbox-zero-room-hint')), findsNothing);
  });

  testWidgets('renders inbox rows without overflow at 320pt', (tester) async {
    tester.view.physicalSize = const Size(320, 800);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final controller = await readyController(const [
      RoomNode(
        name: 'workstation-a-long-hostname',
        online: true,
        agents: [
          RoomAgent(
            tab: 'p-1',
            title: 'a-very-long-agent-title-that-must-ellipsize-cleanly',
            workspace: 'ws-1',
            workspaceLabel: 'platform-backend-service',
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
            ),
            since: '2026-12-05T10:00:00Z',
          ),
        ],
      ),
    ]);

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.byType(TunnStatusPill), findsOneWidget);
  });

  testWidgets(
    'promotes generic agent msg and shows harness icon without putting msg inside pill',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-1',
              title: 'Antigravity',
              app: 'antigravity',
              workspaceLabel: 'app',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Approve database migration',
                since: '2026-12-05T11:55:00Z',
              ),
              since: '2026-12-05T11:55:00Z',
            ),
            RoomAgent(
              tab: 'p-2',
              title: 'Refactor router',
              app: 'claude',
              workspaceLabel: 'app',
              status: AgentStatus(
                state: AgentState.done,
                msg: 'Updated 14 handlers',
                since: '2026-12-05T11:40:00Z',
              ),
              since: '2026-12-05T11:40:00Z',
            ),
          ],
        ),
      ]);

      await tester.pumpWidget(wrap(controller));
      await tester.pumpAndSettle();

      final r1 = find.byKey(const ValueKey('inbox-item:workstation-a:p-1'));
      expect(
        find.descendant(of: r1, matching: find.byType(AgentHarnessIcon)),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: r1,
          matching: find.text('Approve database migration'),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r1, matching: find.text('Antigravity')),
        findsNothing,
      );
      expect(
        find.descendant(of: r1, matching: find.text('Needs permission')),
        findsOneWidget,
      );
      expect(find.descendant(of: r1, matching: find.text('5m')), findsOneWidget);

      final r2 = find.byKey(const ValueKey('inbox-item:workstation-a:p-2'));
      expect(
        find.descendant(of: r2, matching: find.text('Refactor router')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r2, matching: find.text('Updated 14 handlers')),
        findsOneWidget,
      );
      expect(find.descendant(of: r2, matching: find.text('Done')), findsOneWidget);
      expect(find.descendant(of: r2, matching: find.text('20m')), findsOneWidget);
    },
  );
}

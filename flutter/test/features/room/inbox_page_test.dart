import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/presentation/agent_harness_icon.dart';
import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/domain/inbox.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/inbox_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  final fixedNow = DateTime.utc(2026, 12, 5, 12, 0, 0);

  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'room-1', self: 'dev', nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget wrap(
    RoomController controller, {
    required List<InboxEntry> entries,
    ValueChanged<InboxProjectionItem>? onMarkRead,
    ValueChanged<InboxProjectionItem>? onMarkUnread,
    ValueChanged<InboxProjectionItem>? onArchive,
    void Function(InboxProjectionItem item, {bool asUnread})? onUnarchive,
    VoidCallback? onMarkAllRead,
    VoidCallback? onArchiveRead,
    ValueChanged<InboxProjectionItem>? onOpenItem,
    VoidCallback? onOpenRoomTab,
    InboxFilter initialFilter = InboxFilter.inbox,
  }) {
    return MaterialApp(
      home: InboxPage(
        controller: controller,
        hasOpenWork: () => false,
        palette: AppPalette.catppuccin,
        entries: entries,
        onMarkRead: onMarkRead ?? (_) {},
        onMarkUnread: onMarkUnread ?? (_) {},
        onArchive: onArchive ?? (_) {},
        onUnarchive: onUnarchive ?? (_, {bool asUnread = false}) {},
        onMarkAllRead: onMarkAllRead ?? () {},
        onArchiveRead: onArchiveRead ?? () {},
        onOpenItem: onOpenItem ?? (_) {},
        onOpenRoomTab: onOpenRoomTab ?? () {},
        onOpenAppearance: () {},
        onLock: () {},
        onDisconnect: () {},
        clock: () => fixedNow,
        initialFilter: initialFilter,
      ),
    );
  }

  testWidgets(
    'renders live unread, read, and resolved rows with status pills and unread dot',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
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
              tab: 'p-resolved',
              title: 'build-pipeline',
              status: AgentStatus(state: AgentState.working),
              since: '2026-12-05T11:55:00Z',
            ),
          ],
        ),
      ]);

      final entries = [
        InboxEntry(
          id: 'workstation-a:p-blk:blocked:2026-12-05T11:48:00Z',
          nodeName: 'workstation-a',
          tab: 'p-blk',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'approve-deploy',
          workspace: 'ws-api',
          workspaceLabel: 'api',
          since: '2026-12-05T11:48:00Z',
          receivedAt: fixedNow,
        ),
        InboxEntry(
          id: 'workstation-a:p-resolved:done:2026-12-05T11:30:00Z',
          nodeName: 'workstation-a',
          tab: 'p-resolved',
          alertState: AgentState.done,
          title: 'build-pipeline',
          since: '2026-12-05T11:30:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 30),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 35),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 55),
        ),
      ];

      var markAllReadCalls = 0;
      var archiveReadCalls = 0;
      await tester.pumpWidget(
        wrap(
          controller,
          entries: entries,
          onMarkAllRead: () => markAllReadCalls += 1,
          onArchiveRead: () => archiveReadCalls += 1,
        ),
      );
      await tester.pumpAndSettle();

      // Unread live blocked row has dot + live pill.
      final blkRow = find.byKey(
        const ValueKey('inbox-item:workstation-a:p-blk'),
      );
      expect(blkRow, findsOneWidget);
      expect(
        find.byKey(
          const ValueKey(
            'inbox-unread-dot:workstation-a:p-blk:blocked:2026-12-05T11:48:00Z',
          ),
        ),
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

      // Read resolved row has no unread dot and retains its original "Done"
      // alert pill even when the live agent has resumed working.
      final resolvedRow = find.byKey(
        const ValueKey('inbox-item:workstation-a:p-resolved'),
      );
      expect(resolvedRow, findsOneWidget);
      expect(
        find.byKey(
          const ValueKey(
            'inbox-unread-dot:workstation-a:p-resolved:done:2026-12-05T11:30:00Z',
          ),
        ),
        findsNothing,
      );
      expect(
        find.descendant(of: resolvedRow, matching: find.text('Done')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: resolvedRow, matching: find.text('Working')),
        findsNothing,
      );

      // Filter bar shows Unread (1), and both compact AppBar actions are visible
      // and wired.
      expect(find.text('Unread (1)'), findsOneWidget);
      final markAllBtn = find.byKey(const ValueKey('inbox-mark-all-read'));
      final archiveReadBtn = find.byKey(const ValueKey('inbox-archive-read'));
      expect(
        find.descendant(of: find.byType(AppBar), matching: markAllBtn),
        findsOneWidget,
      );
      expect(
        find.descendant(of: find.byType(AppBar), matching: archiveReadBtn),
        findsOneWidget,
      );
      await tester.tap(markAllBtn);
      await tester.tap(archiveReadBtn);
      await tester.pump();
      expect(markAllReadCalls, 1);
      expect(archiveReadCalls, 1);
    },
  );

  testWidgets('switches between Inbox, Unread, and Archived filter tabs', (
    tester,
  ) async {
    final controller = await readyController(const [
      RoomNode(name: 'workstation-a', online: true),
    ]);
    final entries = [
      InboxEntry(
        id: 'workstation-a:p-unread:error:1',
        nodeName: 'workstation-a',
        tab: 'p-unread',
        alertState: AgentState.error,
        title: 'Unread error',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 50),
      ),
      InboxEntry(
        id: 'workstation-a:p-read:done:2',
        nodeName: 'workstation-a',
        tab: 'p-read',
        alertState: AgentState.done,
        title: 'Read done',
        receivedAt: DateTime.utc(2026, 12, 5, 11, 40),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 5, 11, 45),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 45),
      ),
      InboxEntry(
        id: 'workstation-a:p-arch:done:3',
        nodeName: 'workstation-a',
        tab: 'p-arch',
        alertState: AgentState.done,
        title: 'Archived done',
        receivedAt: DateTime.utc(2026, 12, 5, 10, 0),
        status: InboxItemStatus.archived,
        archivedAt: DateTime.utc(2026, 12, 5, 11, 0),
      ),
    ];

    await tester.pumpWidget(wrap(controller, entries: entries));
    await tester.pumpAndSettle();

    // Inbox tab: unread + read, not archived.
    expect(find.text('Unread error'), findsOneWidget);
    expect(find.text('Read done'), findsOneWidget);
    expect(find.text('Archived done'), findsNothing);

    // Unread tab: only unread.
    await tester.tap(find.byKey(const ValueKey('inbox-filter-unread')));
    await tester.pumpAndSettle();
    expect(find.text('Unread error'), findsOneWidget);
    expect(find.text('Read done'), findsNothing);
    expect(find.text('Archived done'), findsNothing);

    // Archived tab: only archived.
    await tester.tap(find.byKey(const ValueKey('inbox-filter-archived')));
    await tester.pumpAndSettle();
    expect(find.text('Unread error'), findsNothing);
    expect(find.text('Read done'), findsNothing);
    expect(find.text('Archived done'), findsOneWidget);
  });

  testWidgets('swipe gestures: swipe right toggles read/unread, swipe left archives non-blocked only', (
    tester,
  ) async {
    final markedRead = <String>[];
    final markedUnread = <String>[];
    final archived = <String>[];

    final controller = await readyController(const [
      RoomNode(
        name: 'workstation-a',
        online: true,
        agents: [
          RoomAgent(
            tab: 'p-blk',
            title: 'blk-agent',
            status: AgentStatus(state: AgentState.blocked),
            since: '2026-12-05T11:00:00Z',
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

    var entries = [
      InboxEntry(
        id: 'workstation-a:p-blk:blocked:2026-12-05T11:00:00Z',
        nodeName: 'workstation-a',
        tab: 'p-blk',
        alertState: AgentState.blocked,
        title: 'blk-agent',
        since: '2026-12-05T11:00:00Z',
        receivedAt: fixedNow,
      ),
      InboxEntry(
        id: 'workstation-a:p-done:done:2026-12-05T11:45:00Z',
        nodeName: 'workstation-a',
        tab: 'p-done',
        alertState: AgentState.done,
        title: 'done-agent',
        since: '2026-12-05T11:45:00Z',
        receivedAt: fixedNow,
        status: InboxItemStatus.read,
        readAt: fixedNow,
      ),
    ];

    late StateSetter rebuild;
    await tester.pumpWidget(
      StatefulBuilder(
        builder: (context, setState) {
          rebuild = setState;
          return wrap(
            controller,
            entries: entries,
            onMarkRead: (item) {
              markedRead.add(item.entry.tab);
              rebuild(() {
                entries = markInboxEntryRead(
                  entries,
                  item.entry.id,
                  now: fixedNow,
                );
              });
            },
            onMarkUnread: (item) {
              markedUnread.add(item.entry.tab);
              rebuild(() {
                entries = markInboxEntryUnread(entries, item.entry.id);
              });
            },
            onArchive: (item) {
              archived.add(item.entry.tab);
              rebuild(() {
                entries = archiveInboxEntry(
                  entries,
                  item.entry.id,
                  now: fixedNow,
                );
              });
            },
          );
        },
      ),
    );
    await tester.pumpAndSettle();

    // Live blocked cannot be archived (swipe left is disabled).
    final blkDismiss = tester.widget<Dismissible>(
      find.ancestor(
        of: find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
        matching: find.byType(Dismissible),
      ),
    );
    expect(blkDismiss.direction, DismissDirection.startToEnd);

    // Swipe right on unread p-blk marks it read without removing from Inbox.
    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
      const Offset(500, 0),
    );
    await tester.pumpAndSettle();
    expect(markedRead, ['p-blk']);
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
      findsOneWidget,
    );

    // Swipe right on read p-done marks it unread.
    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      const Offset(500, 0),
    );
    await tester.pumpAndSettle();
    expect(markedUnread, ['p-done']);

    // Swipe left on p-done archives it.
    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(archived, ['p-done']);
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      findsNothing,
    );
  });

  testWidgets('tailored empty states for Inbox, Unread, and Archived filters', (
    tester,
  ) async {
    var openedRoom = 0;
    final controller = await readyController(const [
      RoomNode(
        name: 'workstation-a',
        online: true,
        agents: [
          RoomAgent(tab: 'w1', status: AgentStatus(state: AgentState.working)),
          RoomAgent(tab: 'w2', status: AgentStatus(state: AgentState.working)),
          RoomAgent(tab: 'i1', status: AgentStatus(state: AgentState.idle)),
        ],
      ),
    ]);

    await tester.pumpWidget(
      wrap(
        controller,
        entries: const [],
        onOpenRoomTab: () => openedRoom += 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('All clear'), findsOneWidget);
    expect(find.text('Nothing needs attention'), findsOneWidget);
    expect(find.text('2 working, 1 idle in Room →'), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
    await tester.pump();
    expect(openedRoom, 1);

    await tester.tap(find.byKey(const ValueKey('inbox-filter-unread')));
    await tester.pumpAndSettle();
    expect(find.text('All caught up'), findsOneWidget);
    expect(find.text('No unread reminders'), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('inbox-filter-archived')));
    await tester.pumpAndSettle();
    expect(find.text('No archived reminders'), findsOneWidget);
    expect(find.byKey(const ValueKey('inbox-zero-room-hint')), findsNothing);
  });

  testWidgets('renders inbox rows and filter bar without overflow at 320pt', (
    tester,
  ) async {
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
    final entries = reconcileInboxWithRoom(
      const [],
      controller.room!,
      now: fixedNow,
    );

    await tester.pumpWidget(wrap(controller, entries: entries));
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
      final entries = reconcileInboxWithRoom(
        const [],
        controller.room!,
        now: fixedNow,
      );

      await tester.pumpWidget(wrap(controller, entries: entries));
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

  testWidgets(
    'resolved rows keep their original alert pill regardless of live state',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-done-working',
              title: 'task-working',
              status: AgentStatus(state: AgentState.working),
              since: '2026-12-05T11:55:00Z',
            ),
            RoomAgent(
              tab: 'p-blk-idle',
              title: 'task-idle',
              status: AgentStatus(state: AgentState.idle),
              since: '2026-12-05T11:54:00Z',
            ),
          ],
        ),
        RoomNode(name: 'workstation-b', online: false),
      ]);

      final entries = [
        InboxEntry(
          id: 'workstation-a:p-done-working:done:2026-12-05T11:30:00Z',
          nodeName: 'workstation-a',
          tab: 'p-done-working',
          alertState: AgentState.done,
          title: 'task-working',
          since: '2026-12-05T11:30:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 30),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 55),
        ),
        InboxEntry(
          id: 'workstation-a:p-blk-idle:blocked:2026-12-05T11:25:00Z',
          nodeName: 'workstation-a',
          tab: 'p-blk-idle',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'task-idle',
          since: '2026-12-05T11:25:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 25),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 54),
        ),
        InboxEntry(
          id: 'workstation-b:p-err-offline:error:2026-12-05T11:20:00Z',
          nodeName: 'workstation-b',
          tab: 'p-err-offline',
          alertState: AgentState.error,
          title: 'task-offline',
          since: '2026-12-05T11:20:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 20),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 50),
        ),
        InboxEntry(
          id: 'workstation-a:p-closed:done:2026-12-05T11:15:00Z',
          nodeName: 'workstation-a',
          tab: 'p-closed',
          alertState: AgentState.done,
          title: 'task-closed',
          since: '2026-12-05T11:15:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 15),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 45),
        ),
      ];

      await tester.pumpWidget(wrap(controller, entries: entries));
      await tester.pumpAndSettle();

      expect(
        find.descendant(
          of: find.byKey(
            const ValueKey('inbox-item:workstation-a:p-done-working'),
          ),
          matching: find.text('Done'),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('inbox-item:workstation-a:p-blk-idle')),
          matching: find.text('Needs permission'),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(
            const ValueKey('inbox-item:workstation-b:p-err-offline'),
          ),
          matching: find.text('Error'),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('inbox-item:workstation-a:p-closed')),
          matching: find.text('Done'),
        ),
        findsOneWidget,
      );
      expect(find.text('Working'), findsNothing);
      expect(find.text('Idle'), findsNothing);
      expect(find.text('Offline'), findsNothing);
      expect(find.text('Resolved'), findsNothing);
    },
  );
}

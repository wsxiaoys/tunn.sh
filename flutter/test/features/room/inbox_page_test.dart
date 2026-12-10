import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_blocked_keypad.dart';

import '../../support/test_doubles.dart';

void main() {
  final fixedNow = DateTime.utc(2026, 12, 5, 12);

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
    VoidCallback? onMarkAllRead,
    ValueChanged<InboxProjectionItem>? onOpenItem,
    VoidCallback? onOpenRoomTab,
    InboxFilter initialFilter = InboxFilter.unread,
  }) {
    return MaterialApp(
      home: InboxPage(
        controller: controller,
        hasOpenWork: () => false,
        palette: AppPalette.catppuccin,
        entries: entries,
        onMarkRead: onMarkRead ?? (_) {},
        onMarkUnread: onMarkUnread ?? (_) {},
        onMarkAllRead: onMarkAllRead ?? () {},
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
    'renders Unread/All tabs, live blocked + read live done/error dimmed + single-state origin pills, and hides Mark all read when only live blocked remain',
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
              tab: 'p-done-read',
              title: 'done-already-read',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-05T11:45:00Z',
            ),
            RoomAgent(
              tab: 'p-err-read',
              title: 'error-already-read',
              status: AgentStatus(state: AgentState.error),
              since: '2026-12-05T11:44:00Z',
            ),
            RoomAgent(
              tab: 'p-resolved',
              title: 'build-pipeline',
              status: AgentStatus(state: AgentState.working),
              since: '2026-12-05T11:55:00Z',
            ),
          ],
        ),
        RoomNode(name: 'workstation-b', online: false),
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
          id: 'workstation-a:p-done-read:done:2026-12-05T11:45:00Z',
          nodeName: 'workstation-a',
          tab: 'p-done-read',
          alertState: AgentState.done,
          title: 'done-already-read',
          since: '2026-12-05T11:45:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 45),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 46),
        ),
        InboxEntry(
          id: 'workstation-a:p-err-read:error:2026-12-05T11:44:00Z',
          nodeName: 'workstation-a',
          tab: 'p-err-read',
          alertState: AgentState.error,
          title: 'error-already-read',
          since: '2026-12-05T11:44:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 44),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 45),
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
        InboxEntry(
          id: 'workstation-b:p-offline:error:2026-12-05T11:20:00Z',
          nodeName: 'workstation-b',
          tab: 'p-offline',
          alertState: AgentState.error,
          title: 'offline-error',
          since: '2026-12-05T11:20:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 20),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 25),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 25),
        ),
        InboxEntry(
          id: 'workstation-a:p-closed:done:2026-12-05T11:10:00Z',
          nodeName: 'workstation-a',
          tab: 'p-closed',
          alertState: AgentState.done,
          title: 'closed-tab',
          since: '2026-12-05T11:10:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 10),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 12),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 12),
        ),
      ];

      await tester.pumpWidget(wrap(controller, entries: entries));
      await tester.pumpAndSettle();

      // Default Unread tab shows only the live blocked row; read live done/error
      // and resolved read rows are absent from Unread.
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
      final blkPill = tester.widget<TunnStatusPill>(
        find.descendant(of: blkRow, matching: find.byType(TunnStatusPill)),
      );
      expect(blkPill.label, 'Permission');
      expect(blkPill.compact, isTrue);
      expect(
        find.descendant(
          of: blkRow,
          matching: find.byIcon(Icons.chevron_right_rounded),
        ),
        findsNothing,
      );
      expect(
        find.descendant(of: blkRow, matching: find.text('12m')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done-read')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-err-read')),
        findsNothing,
      );
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-resolved')),
        findsNothing,
      );

      // Filter bar has 2 segments (Unread (1) and All); Mark all read is hidden
      // because only a live blocked item remains.
      expect(find.byKey(const ValueKey('inbox-filter-unread')), findsOneWidget);
      expect(find.byKey(const ValueKey('inbox-filter-all')), findsOneWidget);
      expect(find.text('Unread (1)'), findsOneWidget);
      expect(find.byKey(const ValueKey('inbox-mark-all-read')), findsNothing);

      // Switch to All tab: live read done/error and resolved entries render
      // dimmed with neutral icon wells and no status pills or trailing dots.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await tester.pumpAndSettle();

      for (final key in const [
        'inbox-item:workstation-a:p-done-read',
        'inbox-item:workstation-a:p-err-read',
        'inbox-item:workstation-a:p-resolved',
        'inbox-item:workstation-b:p-offline',
        'inbox-item:workstation-a:p-closed',
      ]) {
        final row = find.byKey(ValueKey(key));
        expect(row, findsOneWidget);
        final well = tester.widget<TunnIconWell>(
          find.descendant(of: row, matching: find.byType(TunnIconWell)),
        );
        expect(well.tint, isNull);
        expect(
          find.descendant(of: row, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
        expect(
          find.descendant(
            of: row,
            matching: find.byIcon(Icons.chevron_right_rounded),
          ),
          findsNothing,
        );
      }
      // Only the live blocked row carries a status pill.
      expect(find.byType(TunnStatusPill), findsOneWidget);
    },
  );

  testWidgets('switches between Unread and All tabs and wires Mark all read when markable unread exists', (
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
    ];

    var markAllReadCalls = 0;
    await tester.pumpWidget(
      wrap(
        controller,
        entries: entries,
        onMarkAllRead: () => markAllReadCalls += 1,
      ),
    );
    await tester.pumpAndSettle();

    // Unread tab (default): only unread.
    expect(find.text('Unread error'), findsOneWidget);
    expect(find.text('Read done'), findsNothing);

    final markAllBtn = find.byKey(const ValueKey('inbox-mark-all-read'));
    expect(
      find.descendant(of: find.byType(AppBar), matching: markAllBtn),
      findsOneWidget,
    );
    await tester.tap(markAllBtn);
    await tester.pump();
    expect(markAllReadCalls, 1);

    // All tab: both unread and read.
    await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
    await tester.pumpAndSettle();
    expect(find.text('Unread error'), findsOneWidget);
    expect(find.text('Read done'), findsOneWidget);
  });

  testWidgets('swipe gestures: live blocked disabled, Unread swipe left marks read & dismisses, All swipe left toggles read/unread and snaps back', (
    tester,
  ) async {
    final markedRead = <String>[];
    final markedUnread = <String>[];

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
          );
        },
      ),
    );
    await tester.pumpAndSettle();

    // Live blocked cannot be swiped at all (DismissDirection.none).
    final blkDismiss = tester.widget<Dismissible>(
      find.ancestor(
        of: find.byKey(const ValueKey('inbox-item:workstation-a:p-blk')),
        matching: find.byType(Dismissible),
      ),
    );
    expect(blkDismiss.direction, DismissDirection.none);

    // In Unread tab: swipe left on p-done marks it read and removes from Unread.
    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(markedRead, ['p-done']);
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      findsNothing,
    );

    // Switch to All tab: p-done is read and renders dimmed; swipe left toggles
    // it back to unread and snaps back cleanly without removing the row.
    await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
    await tester.pumpAndSettle();
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      findsOneWidget,
    );

    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(markedUnread, ['p-done']);
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      findsOneWidget,
    );

    // Swipe left again in All tab toggles it back to read and keeps the row.
    await tester.drag(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      const Offset(-500, 0),
    );
    await tester.pumpAndSettle();
    expect(markedRead, ['p-done', 'p-done']);
    expect(
      find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
      findsOneWidget,
    );
  });

  testWidgets('tailored empty states for Unread and All filters with Room hint', (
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

    expect(find.text('All caught up'), findsOneWidget);
    expect(find.text('Nothing needs attention'), findsOneWidget);
    expect(find.text('2 working, 1 idle in Room →'), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
    await tester.pump();
    expect(openedRoom, 1);

    await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
    await tester.pumpAndSettle();
    expect(find.text('No reminders yet'), findsOneWidget);
    expect(
      find.text('Completed, blocked, and error alerts appear here for 7 days'),
      findsOneWidget,
    );
    expect(find.text('2 working, 1 idle in Room →'), findsOneWidget);
  });

  testWidgets('renders inbox rows, 2-segment bar, and single-state origin pills without overflow at 320pt', (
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
          RoomAgent(
            tab: 'p-2',
            title: 'another-long-resolved-task-title-to-verify-ellipsizing',
            workspace: 'ws-2',
            workspaceLabel: 'frontend-web-dashboard',
            status: AgentStatus(state: AgentState.working),
            since: '2026-12-05T11:30:00Z',
          ),
        ],
      ),
      RoomNode(name: 'workstation-b-long-hostname', online: false),
    ]);
    final entries = [
      ...reconcileInboxWithRoom(const [], controller.room!, now: fixedNow),
      InboxEntry(
        id: 'workstation-a-long-hostname:p-2:blocked:2026-12-05T09:50:00Z',
        nodeName: 'workstation-a-long-hostname',
        tab: 'p-2',
        alertState: AgentState.blocked,
        title: 'another-long-resolved-task-title-to-verify-ellipsizing',
        workspaceLabel: 'frontend-web-dashboard',
        since: '2026-12-05T09:50:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 9, 50),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 5, 10),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 30),
      ),
      InboxEntry(
        id: 'workstation-b-long-hostname:p-3:error:2026-12-05T09:40:00Z',
        nodeName: 'workstation-b-long-hostname',
        tab: 'p-3',
        alertState: AgentState.error,
        title: 'offline-error-task-title',
        workspaceLabel: 'infra-deploy',
        since: '2026-12-05T09:40:00Z',
        receivedAt: DateTime.utc(2026, 12, 5, 9, 40),
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 5, 9, 45),
        resolvedAt: DateTime.utc(2026, 12, 5, 9, 45),
      ),
    ];

    await tester.pumpWidget(
      wrap(controller, entries: entries, initialFilter: InboxFilter.all),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    final resolvedBlockedRow = find.byKey(
      const ValueKey('inbox-item:workstation-a-long-hostname:p-2'),
    );
    expect(
      find.descendant(
        of: resolvedBlockedRow,
        matching: find.byType(TunnStatusPill),
      ),
      findsNothing,
    );

    final offlineErrorRow = find.byKey(
      const ValueKey('inbox-item:workstation-b-long-hostname:p-3'),
    );
    expect(
      find.descendant(
        of: offlineErrorRow,
        matching: find.byType(TunnStatusPill),
      ),
      findsNothing,
    );

    expect(find.text('Blocked · Working'), findsNothing);
    expect(find.text('Error · Offline'), findsNothing);
    // Only the live blocked row renders a compact chromatic status pill.
    expect(find.byType(TunnStatusPill), findsOneWidget);
  });

  testWidgets(
    'renders agent harness icon, promoted msg, host:location, status pill/dot, and elapsed time',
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
        find.descendant(of: r1, matching: find.text('Permission')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r1, matching: find.text('workstation-a:app')),
        findsOneWidget,
      );
      expect(find.descendant(of: r1, matching: find.text('5m')), findsOneWidget);

      final r2 = find.byKey(const ValueKey('inbox-item:workstation-a:p-2'));
      expect(
        find.descendant(of: r2, matching: find.text('Refactor router')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r2, matching: find.byType(AgentStatusDot)),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r2, matching: find.byType(TunnStatusPill)),
        findsNothing,
      );
    },
  );

  testWidgets(
    'renders monospace snippet shelf on live (5 lines) and resolved (2 lines) cards and omits it when empty',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-live',
              title: 'fix-auth',
              app: 'claude',
              workspaceLabel: 'api',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
              since: '2026-12-05T11:55:00Z',
            ),
            RoomAgent(
              tab: 'p-resolved',
              title: 'db-migrate',
              app: 'codex',
              status: AgentStatus(state: AgentState.working),
              since: '2026-12-05T11:58:00Z',
            ),
            RoomAgent(
              tab: 'p-plain',
              title: 'plain-alert',
              app: 'pi',
              status: AgentStatus(state: AgentState.error),
              since: '2026-12-05T11:50:00Z',
            ),
          ],
        ),
      ]);

      const liveId = 'workstation-a:p-live:blocked:2026-12-05T11:55:00Z';
      const resolvedId = 'workstation-a:p-resolved:error:2026-12-05T11:40:00Z';
      const plainId = 'workstation-a:p-plain:error:2026-12-05T11:50:00Z';
      const liveSnippet =
          'Bash: git push origin feat/auth\nDo you want to proceed?\n❯ 1. Yes\n2. Allow session\n3. No';
      const resolvedSnippet = 'FAIL internal/node\nexit status 1\nline 3';

      final entries = [
        InboxEntry(
          id: liveId,
          nodeName: 'workstation-a',
          tab: 'p-live',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'fix-auth',
          app: 'claude',
          workspaceLabel: 'api',
          snippet: liveSnippet,
          since: '2026-12-05T11:55:00Z',
          receivedAt: fixedNow,
        ),
        InboxEntry(
          id: resolvedId,
          nodeName: 'workstation-a',
          tab: 'p-resolved',
          alertState: AgentState.error,
          title: 'db-migrate',
          app: 'codex',
          snippet: resolvedSnippet,
          since: '2026-12-05T11:40:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 40),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 45),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 58),
        ),
        InboxEntry(
          id: plainId,
          nodeName: 'workstation-a',
          tab: 'p-plain',
          alertState: AgentState.error,
          title: 'plain-alert',
          app: 'pi',
          since: '2026-12-05T11:50:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 50),
        ),
      ];

      await tester.pumpWidget(
        wrap(controller, entries: entries, initialFilter: InboxFilter.all),
      );
      await tester.pumpAndSettle();

      // Live card shows 5-line monospace snippet shelf.
      final liveShelf = find.byKey(const ValueKey('inbox-snippet:$liveId'));
      expect(liveShelf, findsOneWidget);
      final liveText = tester.widget<Text>(
        find.descendant(of: liveShelf, matching: find.byType(Text)),
      );
      expect(liveText.data, liveSnippet);
      expect(liveText.maxLines, 5);
      expect(liveText.style?.fontFamily, 'AtkynsonMonoNerdFontMono');

      // Resolved card shows dimmed 2-line monospace snippet shelf.
      final resolvedShelf = find.byKey(
        const ValueKey('inbox-snippet:$resolvedId'),
      );
      expect(resolvedShelf, findsOneWidget);
      final resolvedText = tester.widget<Text>(
        find.descendant(of: resolvedShelf, matching: find.byType(Text)),
      );
      expect(resolvedText.data, resolvedSnippet);
      expect(resolvedText.maxLines, 2);

      // Card without snippet renders no snippet shelf.
      expect(
        find.byKey(const ValueKey('inbox-snippet:$plainId')),
        findsNothing,
      );
    },
  );

  testWidgets(
    'peeked (read) live blocked item in Unread stays elevated with chromatic pill, no unread dot, and DismissDirection.none',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-blk-read',
              title: 'approve-deploy',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
              ),
              since: '2026-12-05T11:50:00Z',
            ),
          ],
        ),
      ]);

      final entries = [
        InboxEntry(
          id: 'workstation-a:p-blk-read:blocked:2026-12-05T11:50:00Z',
          nodeName: 'workstation-a',
          tab: 'p-blk-read',
          alertState: AgentState.blocked,
          blockedKind: AgentBlockedKind.permission,
          title: 'approve-deploy',
          since: '2026-12-05T11:50:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 50),
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 52),
        ),
      ];

      await tester.pumpWidget(wrap(controller, entries: entries));
      await tester.pumpAndSettle();

      final rowFinder = find.byKey(
        const ValueKey('inbox-item:workstation-a:p-blk-read'),
      );
      expect(rowFinder, findsOneWidget);

      // Card uses elevated surfaceContainerHighest (needsAttention == true).
      final card = tester.widget<Card>(rowFinder);
      final scheme = Theme.of(tester.element(rowFinder)).colorScheme;
      expect(card.color, scheme.surfaceContainerHighest);

      // Unread dot is omitted because status == read.
      expect(
        find.byKey(
          const ValueKey(
            'inbox-unread-dot:workstation-a:p-blk-read:blocked:2026-12-05T11:50:00Z',
          ),
        ),
        findsNothing,
      );

      // Status pill keeps compact chromatic Permission styling.
      final pill = tester.widget<TunnStatusPill>(
        find.descendant(of: rowFinder, matching: find.byType(TunnStatusPill)),
      );
      expect(pill.label, 'Permission');
      expect(pill.compact, isTrue);

      // Swipe is disabled while live blocked, and key is filter-scoped.
      final dismissible = tester.widget<Dismissible>(
        find.ancestor(of: rowFinder, matching: find.byType(Dismissible)),
      );
      expect(dismissible.direction, DismissDirection.none);
      expect(
        dismissible.key,
        const ValueKey(
          'inbox-dismiss:unread:workstation-a:p-blk-read:blocked:2026-12-05T11:50:00Z',
        ),
      );
    },
  );

  testWidgets(
    'controlled filter delegates changes to onFilterChanged and preserves value if switching to uncontrolled',
    (tester) async {
      final controller = await readyController(const [
        RoomNode(
          name: 'workstation-a',
          online: true,
          agents: [
            RoomAgent(
              tab: 'p-done',
              title: 'build-green',
              status: AgentStatus(state: AgentState.done),
              since: '2026-12-05T11:55:00Z',
            ),
          ],
        ),
      ]);
      addTearDown(controller.dispose);

      final entries = [
        InboxEntry(
          id: 'workstation-a:p-done:done:2026-12-05T11:55:00Z',
          nodeName: 'workstation-a',
          tab: 'p-done',
          alertState: AgentState.done,
          title: 'build-green',
          since: '2026-12-05T11:55:00Z',
          receivedAt: DateTime.utc(2026, 12, 5, 11, 55),
          status: InboxItemStatus.read,
        ),
      ];

      final requested = <InboxFilter>[];
      Widget buildControlled({
        required InboxFilter? filter,
        required ValueChanged<InboxFilter>? onFilterChanged,
      }) {
        return MaterialApp(
          home: InboxPage(
            controller: controller,
            hasOpenWork: () => false,
            palette: AppPalette.catppuccin,
            entries: entries,
            onMarkRead: (_) {},
            onMarkUnread: (_) {},
            onMarkAllRead: () {},
            onOpenItem: (_) {},
            onOpenRoomTab: () {},
            onOpenAppearance: () {},
            onLock: () {},
            onDisconnect: () {},
            clock: () => fixedNow,
            filter: filter,
            onFilterChanged: onFilterChanged,
          ),
        );
      }

      await tester.pumpWidget(
        buildControlled(
          filter: InboxFilter.unread,
          onFilterChanged: requested.add,
        ),
      );
      await tester.pumpAndSettle();

      expect(find.text('All caught up'), findsOneWidget);

      // Tapping All calls onFilterChanged without mutating internal state until parent updates.
      await tester.tap(find.byKey(const ValueKey('inbox-filter-all')));
      await tester.pumpAndSettle();
      expect(requested, [InboxFilter.all]);
      expect(find.text('All caught up'), findsOneWidget);

      // Parent updates controlled filter to All -> read item is shown.
      await tester.pumpWidget(
        buildControlled(
          filter: InboxFilter.all,
          onFilterChanged: requested.add,
        ),
      );
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsOneWidget,
      );

      // Switching from controlled (All) to uncontrolled preserves All.
      await tester.pumpWidget(
        buildControlled(filter: null, onFilterChanged: null),
      );
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('inbox-item:workstation-a:p-done')),
        findsOneWidget,
      );
    },
  );

  group('blocked card quick-reply mock', () {
    testWidgets(
      'tapping blocked card body still opens terminal in 1 tap without docking keypad',
      (tester) async {
        final opened = <InboxProjectionItem>[];
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'p-blk',
                title: 'approve-deploy',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:55:00Z',
              ),
            ],
          ),
        ]);
        addTearDown(controller.dispose);

        const entryId = 'workstation-a:p-blk:blocked:2026-12-05T11:55:00Z';
        final entries = [
          InboxEntry(
            id: entryId,
            nodeName: 'workstation-a',
            tab: 'p-blk',
            alertState: AgentState.blocked,
            blockedKind: AgentBlockedKind.permission,
            title: 'approve-deploy',
            app: 'claude',
            snippet: 'Do you want to proceed?\n1. Yes\n2. No',
            since: '2026-12-05T11:55:00Z',
            receivedAt: fixedNow,
          ),
        ];

        await tester.pumpWidget(
          wrap(controller, entries: entries, onOpenItem: opened.add),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalBlockedKeypad), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-quick-reply-toggle:$entryId')),
          findsOneWidget,
        );

        await tester.tap(find.text('approve-deploy'));
        await tester.pumpAndSettle();

        expect(opened, hasLength(1));
        expect(opened.single.entry.id, entryId);
        expect(find.byType(TerminalBlockedKeypad), findsNothing);
      },
    );

    testWidgets(
      'quick-reply toggle selects card, expands snippet, docks single keypad, and Open terminal calls onOpenItem',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final opened = <InboxProjectionItem>[];
        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'p-blk',
                title: 'approve-deploy',
                app: 'claude',
                workspaceLabel: 'api',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:55:00Z',
              ),
            ],
          ),
        ]);
        addTearDown(controller.dispose);

        const entryId = 'workstation-a:p-blk:blocked:2026-12-05T11:55:00Z';
        final entries = [
          InboxEntry(
            id: entryId,
            nodeName: 'workstation-a',
            tab: 'p-blk',
            alertState: AgentState.blocked,
            blockedKind: AgentBlockedKind.permission,
            title: 'approve-deploy',
            app: 'claude',
            workspaceLabel: 'api',
            snippet: 'line 1\nline 2\nline 3\nline 4\nline 5\nline 6',
            since: '2026-12-05T11:55:00Z',
            receivedAt: fixedNow,
          ),
        ];

        await tester.pumpWidget(
          wrap(controller, entries: entries, onOpenItem: opened.add),
        );
        await tester.pumpAndSettle();

        final snippetFinder = find.descendant(
          of: find.byKey(const ValueKey('inbox-snippet:$entryId')),
          matching: find.byType(Text),
        );
        expect(tester.widget<Text>(snippetFinder).maxLines, 5);

        await tester.tap(
          find.byKey(const ValueKey('inbox-quick-reply-toggle:$entryId')),
        );
        await tester.pumpAndSettle();

        // Tapping the toggle must not open the terminal.
        expect(opened, isEmpty);
        expect(tester.takeException(), isNull);

        // Snippet expands from 5 to 10 lines and a single keypad is docked.
        expect(tester.widget<Text>(snippetFinder).maxLines, 10);
        expect(find.byType(TerminalBlockedKeypad), findsOneWidget);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.text('approve-deploy · workstation-a'), findsOneWidget);

        final openTerminalBtn = find.byKey(
          const ValueKey('inbox-quick-reply-open-terminal'),
        );
        expect(openTerminalBtn, findsOneWidget);
        await tester.tap(openTerminalBtn);
        await tester.pumpAndSettle();

        expect(opened, hasLength(1));
        expect(opened.single.entry.id, entryId);
      },
    );

    testWidgets(
      'multiple blocked cards share one keypad, show mock toast, auto-advance on key tap, and dismiss cleanly',
      (tester) async {
        tester.view.physicalSize = const Size(390, 844);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await readyController(const [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              RoomAgent(
                tab: 'p-1',
                title: 'approve-deploy',
                app: 'claude',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                ),
                since: '2026-12-05T11:54:00Z',
              ),
              RoomAgent(
                tab: 'p-2',
                title: 'run-migrations',
                app: 'codex',
                status: AgentStatus(
                  state: AgentState.blocked,
                  kind: AgentBlockedKind.question,
                ),
                since: '2026-12-05T11:56:00Z',
              ),
            ],
          ),
        ]);
        addTearDown(controller.dispose);

        const id1 = 'workstation-a:p-1:blocked:2026-12-05T11:54:00Z';
        const id2 = 'workstation-a:p-2:blocked:2026-12-05T11:56:00Z';
        final entries = [
          InboxEntry(
            id: id1,
            nodeName: 'workstation-a',
            tab: 'p-1',
            alertState: AgentState.blocked,
            blockedKind: AgentBlockedKind.permission,
            title: 'approve-deploy',
            app: 'claude',
            since: '2026-12-05T11:54:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 54),
          ),
          InboxEntry(
            id: id2,
            nodeName: 'workstation-a',
            tab: 'p-2',
            alertState: AgentState.blocked,
            blockedKind: AgentBlockedKind.question,
            title: 'run-migrations',
            app: 'codex',
            since: '2026-12-05T11:56:00Z',
            receivedAt: DateTime.utc(2026, 12, 5, 11, 56),
          ),
        ];

        await tester.pumpWidget(wrap(controller, entries: entries));
        await tester.pumpAndSettle();

        // Select first blocked card.
        await tester.tap(
          find.byKey(const ValueKey('inbox-quick-reply-toggle:$id1')),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalBlockedKeypad), findsOneWidget);
        expect(find.text('approve-deploy · workstation-a'), findsOneWidget);
        expect(find.text('1/2'), findsOneWidget);

        // Tap key "1": shows mock toast and auto-advances to second blocked card.
        await tester.tap(
          find.descendant(
            of: find.byKey(keyboardBarBlockedKeypadKey),
            matching: find.text('1'),
          ),
        );
        await tester.pumpAndSettle();

        expect(find.byType(TerminalBlockedKeypad), findsOneWidget);
        expect(
          find.text('Sent "1" to approve-deploy (mock)'),
          findsOneWidget,
        );
        expect(find.text('run-migrations · workstation-a'), findsOneWidget);
        expect(find.text('2/2'), findsOneWidget);

        // Tap Enter: shows mock toast for second card and wraps back to first.
        await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
        await tester.pumpAndSettle();

        expect(
          find.text('Sent Enter to run-migrations (mock)'),
          findsOneWidget,
        );
        expect(find.text('approve-deploy · workstation-a'), findsOneWidget);
        expect(find.text('1/2'), findsOneWidget);

        // Tap dismiss chevron: hides the docked tray.
        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalBlockedKeypad), findsNothing);
        expect(
          find.byKey(const ValueKey('inbox-quick-reply-tray')),
          findsNothing,
        );
      },
    );
  });
}

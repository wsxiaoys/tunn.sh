import 'dart:async';

import 'package:flutter/foundation.dart'
    show TargetPlatform, debugDefaultTargetPlatformOverride;
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/inbox_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';
import 'room_widget_test_support.dart';

void main() {
  final fixedNow = DateTime.utc(2026, 12, 5, 12);

  Widget wrap(
    RoomController controller, {
    required List<InboxEntry> entries,
    ValueChanged<InboxProjectionItem>? onMarkRead,
    ValueChanged<InboxProjectionItem>? onMarkUnread,
    VoidCallback? onMarkAllRead,
    ValueChanged<InboxProjectionItem>? onOpenItem,
    VoidCallback? onOpenRoomTab,
    InboxPushHintConfig pushHint = const InboxPushHintConfig(),
  }) => wrapInboxPage(
    controller,
    entries: entries,
    onMarkRead: onMarkRead,
    onMarkUnread: onMarkUnread,
    onMarkAllRead: onMarkAllRead,
    onOpenItem: onOpenItem,
    onOpenRoomTab: onOpenRoomTab,
    pushHint: pushHint,
    clock: () => fixedNow,
  );

  InboxEntry entry(
    String tab, {
    String node = 'workstation-a',
    AgentState state = AgentState.done,
    AgentBlockedKind? kind,
    String title = '',
    String app = '',
    String workspace = '',
    String workspaceLabel = '',
    String snippet = '',
    String since = '2026-12-05T11:50:00Z',
    DateTime? receivedAt,
    InboxItemStatus status = InboxItemStatus.unread,
    DateTime? readAt,
    DateTime? resolvedAt,
  }) => InboxEntry(
    id: '$node:$tab:${state.name}:$since',
    nodeName: node,
    tab: tab,
    alertState: state,
    blockedKind: kind,
    title: title,
    app: app,
    workspace: workspace,
    workspaceLabel: workspaceLabel,
    snippet: snippet,
    since: since,
    receivedAt: receivedAt ?? fixedNow,
    status: status,
    readAt: readAt,
    resolvedAt: resolvedAt,
  );

  testWidgets(
    'renders Needs attention & Recent sections, hides filter bar, hides Mark all read when only live blocked remain, and shows read/resolved rows cleanly',
    (tester) async {
      final controller = await createReadyRoomController(
        room: 'room-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              testRoomAgent(
                'p-blk',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                title: 'approve-deploy',
                workspace: 'ws-api',
                workspaceLabel: 'api',
                since: '2026-12-05T11:48:00Z',
              ),
              testRoomAgent(
                'p-done-read',
                AgentState.done,
                title: 'done-read',
                since: '2026-12-05T11:45:00Z',
              ),
              testRoomAgent(
                'p-err-read',
                AgentState.error,
                title: 'err-read',
                since: '2026-12-05T11:44:00Z',
              ),
              testRoomAgent(
                'p-resolved',
                AgentState.working,
                title: 'build-pipeline',
                since: '2026-12-05T11:55:00Z',
              ),
            ],
          ),
          const RoomNode(name: 'workstation-b', status: NodeStatus.offline),
        ],
      );

      final entries = [
        entry(
          'p-blk',
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          title: 'approve-deploy',
          workspace: 'ws-api',
          workspaceLabel: 'api',
          since: '2026-12-05T11:48:00Z',
        ),
        entry(
          'p-done-read',
          title: 'done-read',
          since: '2026-12-05T11:45:00Z',
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 46),
        ),
        entry(
          'p-err-read',
          state: AgentState.error,
          title: 'err-read',
          since: '2026-12-05T11:44:00Z',
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 45),
        ),
        entry(
          'p-resolved',
          title: 'build-pipeline',
          since: '2026-12-05T11:30:00Z',
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 35),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 55),
        ),
        entry(
          'p-offline',
          node: 'workstation-b',
          state: AgentState.error,
          title: 'offline-error',
          since: '2026-12-05T11:20:00Z',
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 25),
          resolvedAt: DateTime.utc(2026, 12, 5, 11, 25),
        ),
      ];

      await tester.pumpWidget(wrap(controller, entries: entries));
      await tester.pump();

      expect(find.byKey(const ValueKey('inbox-filter-bar')), findsNothing);
      expect(find.byKey(const ValueKey('inbox-mark-all-read')), findsNothing);
      expect(
        find.byKey(const ValueKey('inbox-section-needs-attention')),
        findsOneWidget,
      );
      expect(find.text('NEEDS ATTENTION · 1'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('inbox-section-recent')),
        findsOneWidget,
      );

      final blkRow = find.byKey(const ValueKey('inbox-item:workstation-a:p-blk'));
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
      expect(find.descendant(of: blkRow, matching: find.text('12m')), findsOneWidget);

      // Recent rows (including read live error) have no chromatic status pill
      // or tinted icon well, and use subtle outlineVariant borders.
      for (final key in const [
        'inbox-item:workstation-a:p-done-read',
        'inbox-item:workstation-a:p-err-read',
        'inbox-item:workstation-a:p-resolved',
        'inbox-item:workstation-b:p-offline',
      ]) {
        final row = find.byKey(ValueKey(key));
        expect(
          tester
              .widget<TunnIconWell>(
                find.descendant(of: row, matching: find.byType(TunnIconWell)),
              )
              .tint,
          isNull,
        );
        expect(
          find.descendant(of: row, matching: find.byType(TunnStatusPill)),
          findsNothing,
        );
      }
    },
  );

  testWidgets(
    'wires Mark all read in AppBar, disables swipe on live blocked, and toggles read/unread on swipe-left',
    (tester) async {
      final markedRead = <String>[];
      final markedUnread = <String>[];
      var markAllCalls = 0;

      final controller = await createReadyRoomController(
        room: 'room-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              testRoomAgent(
                'p-blk',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                title: 'blk-agent',
                since: '2026-12-05T11:00:00Z',
              ),
              testRoomAgent(
                'p-done',
                AgentState.done,
                title: 'done-agent',
                since: '2026-12-05T11:45:00Z',
              ),
            ],
          ),
        ],
      );

      var entries = [
        entry(
          'p-blk',
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          title: 'blk-agent',
          since: '2026-12-05T11:00:00Z',
          status: InboxItemStatus.read,
          readAt: DateTime.utc(2026, 12, 5, 11, 2),
        ),
        entry(
          'p-done',
          title: 'done-agent',
          since: '2026-12-05T11:45:00Z',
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
              onMarkAllRead: () => markAllCalls += 1,
              onMarkRead: (item) {
                markedRead.add(item.entry.tab);
                rebuild(
                  () => entries = markInboxEntryRead(
                    entries,
                    item.entry.id,
                    now: fixedNow,
                  ),
                );
              },
              onMarkUnread: (item) {
                markedUnread.add(item.entry.tab);
                rebuild(
                  () => entries = markInboxEntryUnread(entries, item.entry.id),
                );
              },
            );
          },
        ),
      );
      await tester.pump();

      // Mark all read button is in AppBar.
      final markAllBtn = find.byKey(const ValueKey('inbox-mark-all-read'));
      expect(
        find.descendant(of: find.byType(AppBar), matching: markAllBtn),
        findsOneWidget,
      );
      await tester.tap(markAllBtn);
      await tester.pump();
      expect(markAllCalls, 1);

      // Peeked (read) live blocked stays elevated, has no unread dot, and cannot be swiped.
      final blkRow = find.byKey(const ValueKey('inbox-item:workstation-a:p-blk'));
      expect(
        tester.widget<Card>(blkRow).color,
        Theme.of(tester.element(blkRow)).colorScheme.surfaceContainerHighest,
      );
      expect(
        find.byKey(
          const ValueKey(
            'inbox-unread-dot:workstation-a:p-blk:blocked:2026-12-05T11:00:00Z',
          ),
        ),
        findsNothing,
      );
      final blkDismiss = tester.widget<Dismissible>(
        find.ancestor(of: blkRow, matching: find.byType(Dismissible)),
      );
      expect(blkDismiss.direction, DismissDirection.none);
      expect(
        blkDismiss.key,
        const ValueKey(
          'inbox-dismiss:workstation-a:p-blk:blocked:2026-12-05T11:00:00Z',
        ),
      );

      // Initially both live blocked and unread live done live in Needs attention.
      expect(find.text('NEEDS ATTENTION · 2'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('inbox-section-recent')),
        findsNothing,
      );

      // Unread live done keeps high-emphasis surface and subtle outlineVariant
      // border (no loud alert-colored border).
      final doneRow = find.byKey(
        const ValueKey('inbox-item:workstation-a:p-done'),
      );
      final doneScheme = Theme.of(tester.element(doneRow)).colorScheme;
      final doneCard = tester.widget<Card>(doneRow);
      expect(doneCard.color, doneScheme.surfaceContainerHighest);
      expect(
        (doneCard.shape! as RoundedRectangleBorder).side.color,
        doneScheme.outlineVariant,
      );

      // Swipe-left on done moves it Needs attention -> Recent -> Needs attention -> Recent.
      await tester.drag(doneRow, const Offset(-500, 0));
      await tester.pumpAndSettle();
      expect(find.text('NEEDS ATTENTION · 1'), findsOneWidget);
      final recentHeader = find.byKey(const ValueKey('inbox-section-recent'));
      expect(recentHeader, findsOneWidget);
      expect(
        tester.getTopLeft(doneRow).dy,
        greaterThan(tester.getTopLeft(recentHeader).dy),
      );
      expect(tester.widget<Card>(doneRow).color, doneScheme.surfaceContainer);

      await tester.drag(doneRow, const Offset(-500, 0));
      await tester.pumpAndSettle();
      expect(find.text('NEEDS ATTENTION · 2'), findsOneWidget);
      expect(recentHeader, findsNothing);

      await tester.drag(doneRow, const Offset(-500, 0));
      await tester.pumpAndSettle();
      expect(find.text('NEEDS ATTENTION · 1'), findsOneWidget);
      expect(recentHeader, findsOneWidget);
      expect(markedRead, ['p-done', 'p-done']);
      expect(markedUnread, ['p-done']);
      expect(doneRow, findsOneWidget);
    },
  );

  testWidgets(
    'empty state shows Room hint, and push-denied hint displays platform-aware settings copy',
    (tester) async {
      var openedRoom = 0;
      final controller = await createReadyRoomController(
        room: 'room-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              testRoomAgent('w1', AgentState.working),
              testRoomAgent('w2', AgentState.working),
              testRoomAgent('i1', AgentState.idle),
            ],
          ),
        ],
      );

      await tester.pumpWidget(
        wrap(
          controller,
          entries: const [],
          onOpenRoomTab: () => openedRoom += 1,
        ),
      );
      await tester.pump();
      expect(find.text('No reminders yet'), findsOneWidget);
      expect(find.text('2 working, 1 idle in Room →'), findsOneWidget);
      await tester.tap(find.byKey(const ValueKey('inbox-zero-room-hint')));
      await tester.pump();
      expect(openedRoom, 1);

      const hint = InboxPushHintConfig(show: true);
      try {
        for (final (platform, expected) in [
          (TargetPlatform.iOS, 'Alerts are off in iOS Settings.'),
          (TargetPlatform.android, 'Alerts are off in Android Settings.'),
          (TargetPlatform.macOS, 'Alerts are off in System Settings.'),
        ]) {
          debugDefaultTargetPlatformOverride = platform;
          await tester.pumpWidget(
            wrap(controller, entries: const [], pushHint: hint),
          );
          await tester.pump();
          expect(find.text(expected), findsOneWidget);
        }
      } finally {
        debugDefaultTargetPlatformOverride = null;
      }
    },
  );

  testWidgets(
    'renders harness icon, promoted msg, host:location, snippet shelf (5 live / 2 resolved / omitted done), sleeping vs offline opacity, and fits 320pt',
    (tester) async {
      tester.view.physicalSize = const Size(320, 1200);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final controller = await createReadyRoomController(
        room: 'room-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              testRoomAgent(
                'p-live',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                title: 'a-very-long-agent-title-that-must-ellipsize-cleanly',
                app: 'antigravity',
                workspaceLabel: 'app',
                msg: 'Approve database migration',
                since: '2026-12-05T11:55:00Z',
              ),
              testRoomAgent(
                'p-resolved',
                AgentState.working,
                title: 'db-migrate',
                app: 'codex',
                since: '2026-12-05T11:58:00Z',
              ),
              testRoomAgent(
                'p-done',
                AgentState.done,
                title: 'Refactor router',
                app: 'claude',
                workspaceLabel: 'app',
                since: '2026-12-05T11:40:00Z',
              ),
            ],
          ),
          const RoomNode(name: 'now-sandbox', status: NodeStatus.sleeping),
          const RoomNode(name: 'offline-box', status: NodeStatus.offline),
        ],
      );

      const liveSnippet = 'Bash: git push\n❯ 1. Yes\n2. Allow\n3. No\n4. Skip';
      const resolvedSnippet = 'FAIL internal/node\nexit status 1\nline 3';
      final liveEntry = entry(
        'p-live',
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        title: 'a-very-long-agent-title-that-must-ellipsize-cleanly',
        app: 'antigravity',
        workspaceLabel: 'app',
        snippet: liveSnippet,
        since: '2026-12-05T11:55:00Z',
      );
      final resolvedEntry = entry(
        'p-resolved',
        state: AgentState.error,
        title: 'db-migrate',
        app: 'codex',
        snippet: resolvedSnippet,
        since: '2026-12-05T11:40:00Z',
        status: InboxItemStatus.read,
        readAt: DateTime.utc(2026, 12, 5, 11, 45),
        resolvedAt: DateTime.utc(2026, 12, 5, 11, 58),
      );
      final doneEntry = entry(
        'p-done',
        title: 'Refactor router',
        app: 'claude',
        workspaceLabel: 'app',
        snippet: 'Persisted done tail',
        since: '2026-12-05T11:40:00Z',
      );

      await tester.pumpWidget(
        wrap(
          controller,
          entries: [
            liveEntry,
            resolvedEntry,
            doneEntry,
            entry('p-sleep', node: 'now-sandbox', title: 'sleeping-task'),
            entry('p-off', node: 'offline-box', title: 'offline-task'),
          ],
        ),
      );
      await tester.pump();
      expect(tester.takeException(), isNull);

      final r1 = find.byKey(const ValueKey('inbox-item:workstation-a:p-live'));
      expect(
        find.descendant(of: r1, matching: find.byType(AgentHarnessIcon)),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r1, matching: find.text('Approve database migration')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: r1, matching: find.text('workstation-a:app')),
        findsOneWidget,
      );
      expect(find.descendant(of: r1, matching: find.text('5m')), findsOneWidget);

      // Snippet shelf assertions: 5 lines live, 2 lines resolved, omitted on done.
      final liveText = tester.widget<Text>(
        find.descendant(
          of: find.byKey(ValueKey('inbox-snippet:${liveEntry.id}')),
          matching: find.byType(Text),
        ),
      );
      expect(liveText.maxLines, 5);
      expect(liveText.style?.fontFamily, kMonospaceFontFamily);

      final resolvedText = tester.widget<Text>(
        find.descendant(
          of: find.byKey(ValueKey('inbox-snippet:${resolvedEntry.id}')),
          matching: find.byType(Text),
        ),
      );
      expect(resolvedText.maxLines, 2);
      expect(
        find.byKey(ValueKey('inbox-snippet:${doneEntry.id}')),
        findsNothing,
      );

      // Done row uses faded success dot without pill.
      final doneRow = find.byKey(
        const ValueKey('inbox-item:workstation-a:p-done'),
      );
      expect(
        tester
            .widget<AgentStatusDot>(
              find.descendant(
                of: doneRow,
                matching: find.byType(AgentStatusDot),
              ),
            )
            .color,
        AppPalette.catppuccin.success.withValues(alpha: 0.5),
      );

      // Sleeping stays full opacity; offline is dimmed to 0.72.
      final sleepingRow = find.byKey(
        const ValueKey('inbox-item:now-sandbox:p-sleep'),
      );
      final offlineRow = find.byKey(
        const ValueKey('inbox-item:offline-box:p-off'),
      );
      expect(
        find.descendant(of: sleepingRow, matching: find.byType(Opacity)),
        findsNothing,
      );
      expect(
        tester
            .widget<Opacity>(
              find.descendant(of: offlineRow, matching: find.byType(Opacity)),
            )
            .opacity,
        closeTo(0.72, 0.001),
      );
    },
  );

  testWidgets(
    'manual refresh shows AppBar spinner, deduplicates concurrent taps, and null-room loading suppresses AppBar spinner',
    (tester) async {
      final client = FakeRoomClient(
        info: RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  't1',
                  AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  title: 'api-server',
                ),
              ],
            ),
          ],
        ),
      );
      final controller = await createReadyRoomController(client: client);
      final initialFetches = client.fetchCount;
      await tester.pumpWidget(wrap(controller, entries: const []));
      await tester.pump();

      client.gate = Completer<void>();
      await tester.tap(find.byKey(const ValueKey('room-appbar-refresh')));
      await tester.pump();
      expect(controller.refreshTrigger, RefreshTrigger.manual);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('room-appbar-refresh')),
          matching: find.byType(CircularProgressIndicator),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(const ValueKey('room-appbar-refresh')));
      unawaited(controller.refresh());
      await tester.pump();
      expect(client.fetchCount, initialFetches + 1);

      client.gate!.complete();
      await tester.pumpAndSettle();
      expect(find.byType(CircularProgressIndicator), findsNothing);

      // Null room while connecting suppresses AppBar refresh spinner.
      final coldRepo = InMemoryRoomRepository(paired: true);
      await coldRepo.createIdentity();
      final coldClient = FakeRoomClient()..gate = Completer<void>();
      final coldCtrl = RoomController(coldRepo, coldClient);
      addTearDown(coldCtrl.dispose);
      unawaited(coldCtrl.init());
      await tester.pumpWidget(wrap(coldCtrl, entries: const []));
      await tester.pump();
      expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(const ValueKey('room-appbar-refresh')),
          matching: find.byType(CircularProgressIndicator),
        ),
        findsNothing,
      );
    },
  );

  testWidgets(
    'orders live blocked, unread live error, and unread live done in Needs attention with calm border on done, and Mark all read moves error and done to Recent',
    (tester) async {
      final controller = await createReadyRoomController(
        room: 'room-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              testRoomAgent(
                'p-blk',
                AgentState.blocked,
                kind: AgentBlockedKind.permission,
                title: 'approve-deploy',
                since: '2026-12-05T11:48:00Z',
              ),
              testRoomAgent(
                'p-err',
                AgentState.error,
                title: 'failing-tests',
                since: '2026-12-05T11:52:00Z',
              ),
              testRoomAgent(
                'p-done',
                AgentState.done,
                title: 'finished-docs',
                since: '2026-12-05T11:55:00Z',
              ),
            ],
          ),
        ],
      );

      var entries = [
        entry(
          'p-done',
          title: 'finished-docs',
          since: '2026-12-05T11:55:00Z',
        ),
        entry(
          'p-err',
          state: AgentState.error,
          title: 'failing-tests',
          since: '2026-12-05T11:52:00Z',
        ),
        entry(
          'p-blk',
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
          title: 'approve-deploy',
          since: '2026-12-05T11:48:00Z',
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
              onMarkAllRead: () {
                final proj = projectInbox(controller.room!, entries);
                final liveBlockedIds = {
                  for (final item in proj.needsAttentionItems)
                    if (item.isLiveBlocked) item.entry.id,
                };
                rebuild(
                  () => entries = markAllInboxRead(
                    entries,
                    now: fixedNow,
                    skipIds: liveBlockedIds,
                  ),
                );
              },
            );
          },
        ),
      );
      await tester.pump();

      expect(find.text('NEEDS ATTENTION · 3'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('inbox-section-recent')),
        findsNothing,
      );

      final blkRow = find.byKey(const ValueKey('inbox-item:workstation-a:p-blk'));
      final errRow = find.byKey(const ValueKey('inbox-item:workstation-a:p-err'));
      final doneRow = find.byKey(const ValueKey('inbox-item:workstation-a:p-done'));
      expect(tester.getTopLeft(blkRow).dy, lessThan(tester.getTopLeft(errRow).dy));
      expect(tester.getTopLeft(errRow).dy, lessThan(tester.getTopLeft(doneRow).dy));

      final theme = Theme.of(tester.element(blkRow));
      final scheme = theme.colorScheme;
      final blkBorder =
          (tester.widget<Card>(blkRow).shape! as RoundedRectangleBorder).side.color;
      final errBorder =
          (tester.widget<Card>(errRow).shape! as RoundedRectangleBorder).side.color;
      final doneBorder =
          (tester.widget<Card>(doneRow).shape! as RoundedRectangleBorder).side.color;
      expect(blkBorder, isNot(scheme.outlineVariant));
      expect(errBorder, isNot(scheme.outlineVariant));
      expect(doneBorder, scheme.outlineVariant);

      // Mark all read moves error & done into Recent while live blocked stays.
      await tester.tap(find.byKey(const ValueKey('inbox-mark-all-read')));
      await tester.pumpAndSettle();

      expect(find.text('NEEDS ATTENTION · 1'), findsOneWidget);
      final recentHeader = find.byKey(const ValueKey('inbox-section-recent'));
      expect(recentHeader, findsOneWidget);
      expect(
        tester.getTopLeft(blkRow).dy,
        lessThan(tester.getTopLeft(recentHeader).dy),
      );
      expect(
        tester.getTopLeft(doneRow).dy,
        greaterThan(tester.getTopLeft(recentHeader).dy),
      );
      expect(
        tester.getTopLeft(errRow).dy,
        greaterThan(tester.getTopLeft(recentHeader).dy),
      );
      expect(
        (tester.widget<Card>(errRow).shape! as RoundedRectangleBorder).side.color,
        scheme.outlineVariant,
      );
      expect(
        find.descendant(of: errRow, matching: find.byType(TunnStatusPill)),
        findsNothing,
      );
      expect(find.byKey(const ValueKey('inbox-mark-all-read')), findsNothing);
    },
  );
}

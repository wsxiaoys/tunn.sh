import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/room/presentation/widgets/room_node_group_card.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/test_ssh_key.dart';
import 'room_widget_test_support.dart';

void main() {
  Future<void> swipeLeftToClose(WidgetTester tester, Finder finder) async {
    await tester.drag(finder, const Offset(-500, 0));
    await tester.pumpAndSettle();
  }

  group('nodes, status rendering, header, and menu', () {
    testWidgets(
      'online, sleeping, and offline nodes render distinct states, icons, and tap/long-press behavior',
      (tester) async {
        final opened = <String>[];
        const laptop = RoomNode(
          name: 'laptop',
          status: NodeStatus.online,
          platform: 'darwin/arm64',
          note: 'primary workstation',
        );
        const sandbox = RoomNode(
          name: 'sb-a1b2',
          status: NodeStatus.sleeping,
          note: 'on-demand sandbox',
        );
        const gpu = RoomNode(name: 'gpu', status: NodeStatus.offline);
        final controller = await createReadyRoomController(
          nodes: const [laptop, sandbox, gpu],
        );
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        workspace.open(controller.hostFor(laptop));

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            workspace: workspace,
            onTerminal: (node, {String? initialTabId}) => opened.add(node.name),
            onOpenNodeWeb: (_) {},
          ),
        );
        await tester.pump();

        expect(find.text('1/3 online'), findsOneWidget);
        expect(find.text('gpu'), findsNothing);
        await tester.tap(
          find.byKey(const ValueKey('room-section-sleeping-toggle')),
        );
        await tester.tap(
          find.byKey(const ValueKey('room-section-offline-toggle')),
        );
        await tester.pump();

        final colorScheme = Theme.of(
          tester.element(find.byType(RoomPage)),
        ).colorScheme;
        Finder rowFor(String name) =>
            find.byKey(ValueKey('room-node-row:$name'));
        Container dotFor(String name) => tester.widget<Container>(
          find.descendant(
            of: rowFor(name),
            matching: find.byKey(const ValueKey('node-status-dot')),
          ),
        );

        // No session badge or terminal icon; machine icon on every node.
        expect(find.byKey(const ValueKey('node-session-badge')), findsNothing);
        expect(find.byIcon(Icons.terminal_rounded), findsNothing);
        expect(find.byIcon(Icons.computer_rounded), findsNWidgets(3));

        // Online: green dot, full opacity, web action + chevron.
        expect(
          (dotFor('laptop').decoration! as BoxDecoration).color,
          const Color(0xFF22C55E),
        );
        expect(
          find.ancestor(of: rowFor('laptop'), matching: find.byType(Opacity)),
          findsNothing,
        );
        expect(
          find.byKey(const ValueKey('room-node-web:laptop')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: rowFor('laptop'),
            matching: find.byIcon(Icons.chevron_right_rounded),
          ),
          findsOneWidget,
        );

        // Sleeping: amber dot, full opacity, sleeping subtitle, chevron, no web action.
        expect(
          (dotFor('sb-a1b2').decoration! as BoxDecoration).color,
          const Color(0xFFF59E0B),
        );
        expect(
          find.descendant(
            of: rowFor('sb-a1b2'),
            matching: find.text(
              'sleeps · wakes on connect · on-demand sandbox',
            ),
          ),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-node-web:sb-a1b2')),
          findsNothing,
        );

        // Offline: outline dot, dimmed 0.55, no chevron, no web action.
        expect(
          (dotFor('gpu').decoration! as BoxDecoration).color,
          colorScheme.outline,
        );
        expect(
          tester
              .widget<Opacity>(
                find
                    .ancestor(of: rowFor('gpu'), matching: find.byType(Opacity))
                    .first,
              )
              .opacity,
          0.55,
        );
        expect(find.byKey(const ValueKey('room-node-web:gpu')), findsNothing);
        expect(
          find.descendant(
            of: rowFor('gpu'),
            matching: find.byIcon(Icons.chevron_right_rounded),
          ),
          findsNothing,
        );

        // Offline not tappable; sleeping & online open terminal; long-press does not show End session dialog.
        await tester.tap(find.text('gpu'));
        await tester.pump();
        expect(opened, isEmpty);
        await tester.tap(find.text('sb-a1b2'));
        await tester.tap(find.text('laptop'));
        await tester.pump();
        expect(opened, ['sb-a1b2', 'laptop']);

        await tester.longPress(find.text('laptop'));
        await tester.pump();
        expect(find.text('End session?'), findsNothing);
        expect(workspace.sessions, hasLength(1));
      },
    );

    testWidgets(
      'empty room shows add-a-node hint, and AppBar header opens Room info',
      (tester) async {
        var roomInfoOpened = 0;
        final emptyCtrl = await createReadyRoomController();
        await tester.pumpWidget(
          wrapRoomPage(emptyCtrl, onRoomInfo: () => roomInfoOpened += 1),
        );
        await tester.pump();

        expect(
          find.byKey(const ValueKey('room-empty-nodes-card')),
          findsOneWidget,
        );
        expect(find.textContaining('ssh tunn.sh connect | sh'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-add-node-button')),
          findsNothing,
        );
        expect(find.byTooltip('Room info'), findsNothing);
        expect(find.byIcon(Icons.info_outline_rounded), findsNothing);

        final header = find.byKey(const ValueKey('room-appbar-title'));
        expect(header, findsOneWidget);
        expect(
          find.descendant(
            of: header,
            matching: find.byIcon(Icons.chevron_right_rounded),
          ),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: header,
            matching: find.byIcon(Icons.keyboard_arrow_down_rounded),
          ),
          findsNothing,
        );

        await tester.tap(find.byKey(const ValueKey('room-header-summary')));
        await tester.tap(find.text('ab12'));
        await tester.pump();
        expect(roomInfoOpened, 2);

        // Single offline node reports 0/1 online.
        final singleOff = await createReadyRoomController(
          nodes: const [RoomNode(name: 'laptop', status: NodeStatus.offline)],
        );
        await tester.pumpWidget(wrapRoomPage(singleOff));
        await tester.pump();
        expect(find.text('0/1 online'), findsOneWidget);
      },
    );

    testWidgets(
      'room menu offers Appearance/Send feedback/Disconnect and confirms Disconnect only when work is open',
      (tester) async {
        var appearanceOpened = 0;
        var disconnects = 0;
        const node = RoomNode(name: 'laptop', status: NodeStatus.online);
        final controller = await createReadyRoomController(nodes: const [node]);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);
        final browser = BrowserWorkspaceController(
          startProxy: () async => throw StateError('no proxy'),
        );
        addTearDown(browser.dispose);

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            workspace: workspace,
            browser: browser,
            onAppearance: () => appearanceOpened += 1,
            onSendFeedback: () {},
            onDisconnect: () => disconnects += 1,
          ),
        );
        await tester.pump();

        Future<void> openMenu() async {
          await tester.tap(
            find.byWidgetPredicate((widget) => widget is PopupMenuButton),
          );
          await tester.pumpAndSettle();
        }

        await openMenu();
        expect(find.text('Appearance'), findsOneWidget);
        expect(find.text('Send feedback'), findsOneWidget);
        expect(find.text('Disconnect'), findsOneWidget);
        expect(find.text('Lock'), findsNothing);
        await tester.tap(find.text('Appearance'));
        await tester.pumpAndSettle();
        expect(appearanceOpened, 1);

        // Idle: disconnects immediately without confirmation dialog.
        await openMenu();
        await tester.tap(find.text('Disconnect'));
        await tester.pumpAndSettle();
        expect(find.text('Disconnect?'), findsNothing);
        expect(disconnects, 1);

        // Open terminal session: confirms first; cancel preserves, confirm disconnects.
        workspace.open(controller.hostFor(node));
        await openMenu();
        await tester.tap(find.text('Disconnect'));
        await tester.pumpAndSettle();
        expect(find.text('Disconnect?'), findsOneWidget);
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();
        expect(disconnects, 1);

        await openMenu();
        await tester.tap(find.text('Disconnect'));
        await tester.pumpAndSettle();
        await tester.tap(find.widgetWithText(FilledButton, 'Disconnect'));
        await tester.pumpAndSettle();
        expect(disconnects, 2);

        // Open browser tab alone also confirms first.
        await workspace.closeAll();
        browser.newTab(url: 'http://box.tunn');
        await openMenu();
        await tester.tap(find.text('Disconnect'));
        await tester.pumpAndSettle();
        expect(find.text('Disconnect?'), findsOneWidget);
        expect(disconnects, 2);
      },
    );

    testWidgets(
      'long description ellipsizes cleanly and fits iPhone portrait with soft-keyboard inset',
      (tester) async {
        setPhoneViewport(tester, keyboardInset: 336);
        final controller = await createReadyRoomController(
          nodes: const [
            RoomNode(
              name:
                  'a-very-long-node-name-that-would-overflow-a-single-line-row',
              status: NodeStatus.online,
              platform: 'linux/amd64',
              note:
                  'A long description that runs on and on well past the first '
                  'line, clipping mid-sentence without an ellipsis if unhandled',
            ),
            RoomNode(name: 'gpu', status: NodeStatus.offline),
          ],
        );

        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();
        expect(tester.takeException(), isNull);

        final onlineCard = find.ancestor(
          of: find.textContaining('a-very-long-node-name'),
          matching: find.byType(Card),
        );
        final description = tester.widget<Text>(
          find.descendant(
            of: onlineCard,
            matching: find.textContaining('linux/amd64'),
          ),
        );
        expect(description.maxLines, 1);
        expect(description.overflow, TextOverflow.ellipsis);

        await tester.tap(
          find.byKey(const ValueKey('room-section-offline-toggle')),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);
        expect(find.text('gpu'), findsOneWidget);
      },
    );

    testWidgets(
      'pull-to-refresh shows no duplicate AppBar spinner and null-room loading shows TunnSurfaceOverlay',
      (tester) async {
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [RoomNode(name: 'workstation-a', status: NodeStatus.online)],
          ),
        );
        final controller = await createReadyRoomController(client: client);
        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();

        client.gate = Completer<void>();
        await tester.fling(find.byType(ListView), const Offset(0, 320), 800);
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 250));
        expect(controller.refreshTrigger, RefreshTrigger.pull);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsNothing,
        );
        client.gate!.complete();
        await tester.pumpAndSettle();

        // Null room while connecting shows TunnSurfaceOverlay and suppresses AppBar spinner.
        final coldRepo = InMemoryRoomRepository(paired: true);
        await coldRepo.createIdentity();
        final coldClient = FakeRoomClient()..gate = Completer<void>();
        final coldCtrl = RoomController(coldRepo, coldClient);
        addTearDown(coldCtrl.dispose);
        unawaited(coldCtrl.init());
        await tester.pumpWidget(wrapRoomPage(coldCtrl));
        await tester.pump();
        expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
        expect(find.byType(CircularProgressIndicator), findsOneWidget);
        expect(
          find.descendant(
            of: find.byKey(const ValueKey('room-appbar-refresh')),
            matching: find.byType(CircularProgressIndicator),
          ),
          findsNothing,
        );
      },
    );
  });

  group('Node -> Agents grouped hierarchy', () {
    testWidgets(
      'groups agents under parent nodes in urgency order, renders all idle tabs directly, and passes initialTabId on tap',
      (tester) async {
        tester.view.physicalSize = const Size(800, 1400);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        RoomNode? openedNode;
        String? openedTabId;
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-idle-1', AgentState.idle, title: 'shell-1'),
                testRoomAgent('t-idle-2', AgentState.idle, title: 'shell-2'),
                testRoomAgent('t-idle-3', AgentState.idle, title: 'shell-3'),
                testRoomAgent(
                  't-work',
                  AgentState.working,
                  title: 'train-model',
                ),
                testRoomAgent('t-done', AgentState.done, title: 'eval-run'),
              ],
            ),
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-err', AgentState.error, title: 'lint-fix'),
                testRoomAgent(
                  't-blk',
                  AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  title: 'deploy-pr',
                ),
              ],
            ),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            onTerminal: (node, {String? initialTabId}) {
              openedNode = node;
              openedTabId = initialTabId;
            },
          ),
        );
        await tester.pump();

        expect(find.byKey(const ValueKey('room-section-tabs')), findsNothing);
        expect(find.text('shell-1'), findsOneWidget);
        expect(find.text('shell-3'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('room-node-idle-toggle:gpu')),
          findsNothing,
        );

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
            .getTopLeft(
              find.byKey(const ValueKey('room-agent-row:gpu:t-idle-1')),
            )
            .dy;
        expect(blkY, lessThan(errY));
        expect(errY, lessThan(doneY));
        expect(doneY, lessThan(workY));
        expect(workY, lessThan(idleY));
        expect(find.text('Permission'), findsOneWidget);
        expect(find.byType(TunnStatusPill), findsNWidgets(2));

        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:laptop:t-blk')),
        );
        await tester.pump();
        expect(openedNode?.name, 'laptop');
        expect(openedTabId, 't-blk');
      },
    );

    testWidgets(
      'deterministically orders same-state agents by node name then tab id and fits 320pt narrow width',
      (tester) async {
        tester.view.physicalSize = const Size(320, 1200);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'zebra',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  'tab-2',
                  AgentState.working,
                  title: 'z2',
                  workspaceLabel: 'platform-backend',
                ),
                testRoomAgent(
                  'tab-1',
                  AgentState.working,
                  title: 'z1',
                  workspaceLabel: 'platform-backend',
                ),
              ],
            ),
            RoomNode(
              name: 'alpha',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  'tab-9',
                  AgentState.working,
                  title: 'a9',
                  workspaceLabel: 'platform-backend',
                ),
              ],
            ),
          ],
        );

        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();
        expect(tester.takeException(), isNull);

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
      'renders harness icon, status pill/dot, location without redundant nodeName prefix, progress, and elapsed time',
      (tester) async {
        final fixedNow = DateTime.utc(2026, 12, 6, 8, 4);
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  't-blk',
                  AgentState.blocked,
                  kind: AgentBlockedKind.permission,
                  title: 'Antigravity',
                  app: 'antigravity',
                  cwdLabel: 'app',
                  msg: 'Approve rm -rf build/',
                  since: '2026-12-06T07:59:00Z',
                ),
                testRoomAgent(
                  't-work',
                  AgentState.working,
                  title: 'Fix OAuth token refresh',
                  app: 'claude',
                  workspaceLabel: 'main',
                  cwdLabel: 'auth-svc',
                  msg: 'Running auth_test.go',
                  progress: 65,
                  since: '2026-12-06T07:52:00Z',
                ),
                testRoomAgent(
                  't-done',
                  AgentState.done,
                  title: 'Fix keyboard inset',
                  app: 'claude',
                  cwdLabel: 'app',
                  since: '2026-12-06T07:50:00Z',
                ),
              ],
            ),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(controller, clock: () => fixedNow),
        );
        await tester.pump();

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
          find.descendant(of: blkRow, matching: find.text('app')),
          findsOneWidget,
        );
        expect(
          find.descendant(
            of: blkRow,
            matching: find.textContaining('workstation-a:'),
          ),
          findsNothing,
        );
        expect(
          find.descendant(of: blkRow, matching: find.text('5m')),
          findsOneWidget,
        );

        final workRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-work'),
        );
        expect(
          find.descendant(of: workRow, matching: find.text('main / auth-svc')),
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

        final doneRow = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-done'),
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
      },
    );

    testWidgets(
      'fleet search controls stay hidden when room has 5 or fewer nodes',
      (tester) async {
        final controller = await createReadyRoomController(
          nodes: const [
            RoomNode(name: 'node-1', status: NodeStatus.online),
            RoomNode(name: 'node-2', status: NodeStatus.online),
            RoomNode(name: 'node-3', status: NodeStatus.online),
            RoomNode(name: 'node-4', status: NodeStatus.sleeping),
            RoomNode(name: 'node-5', status: NodeStatus.offline),
          ],
        );

        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();

        expect(find.byKey(const ValueKey('room-fleet-controls')), findsNothing);
        expect(find.byKey(const ValueKey('room-search-input')), findsNothing);
      },
    );

    testWidgets(
      'long-press pins node into Tier 1, fleet >5 shows full-width search with auto-expand, and sleeping vs offline agent taps behave distinctly',
      (tester) async {
        tester.view.physicalSize = const Size(420, 1600);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final opened = <(String, String?)>[];
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  't-work',
                  AgentState.working,
                  title: 'Build server',
                ),
                testRoomAgent(
                  't-idle',
                  AgentState.idle,
                  title: 'Hidden docs shell',
                ),
              ],
            ),
            RoomNode(
              name: 'docs-node',
              status: NodeStatus.online,
              agents: [
                testRoomAgent(
                  't-docs',
                  AgentState.idle,
                  title: 'Idle docs agent',
                ),
              ],
            ),
            const RoomNode(name: 'dev-east', status: NodeStatus.online),
            const RoomNode(name: 'gpu-lab', status: NodeStatus.online),
            const RoomNode(name: 'edge-west', status: NodeStatus.online),
            RoomNode(
              name: 'mac-mini',
              status: NodeStatus.sleeping,
              note: 'iOS build box',
              agents: [
                testRoomAgent(
                  'p-sleep',
                  AgentState.idle,
                  title: 'waking-agent',
                ),
              ],
            ),
            RoomNode(
              name: 'archive-01',
              status: NodeStatus.offline,
              note: 'Cold storage',
              agents: [
                testRoomAgent('p-off', AgentState.error, title: 'stale-agent'),
              ],
            ),
            const RoomNode(
              name: 'sleep-runner',
              status: NodeStatus.sleeping,
              note: 'iOS archive runner',
            ),
            const RoomNode(
              name: 'cold-vault',
              status: NodeStatus.offline,
              note: 'Backup vault',
            ),
          ],
        );

        final pinned = <String>{'archive-01'};
        await tester.pumpWidget(
          StatefulBuilder(
            builder: (_, setState) => wrapRoomPage(
              controller,
              pinnedNodes: Set<String>.of(pinned),
              onTogglePinNode: (name) => setState(() {
                if (!pinned.remove(name)) pinned.add(name);
              }),
              onTerminal: (node, {String? initialTabId}) =>
                  opened.add((node.name, initialTabId)),
            ),
          ),
        );
        await tester.pump();

        final controls = find.byKey(const ValueKey('room-fleet-controls'));
        final searchInput = find.byKey(const ValueKey('room-search-input'));
        expect(controls, findsOneWidget);
        expect(searchInput, findsOneWidget);
        expect(
          tester.getRect(searchInput).width,
          tester.getRect(controls).width,
        );
        expect(find.text('ONLINE · 3'), findsOneWidget);
        expect(find.text('Sleeping (1)'), findsOneWidget);
        expect(find.text('Offline (1)'), findsOneWidget);
        expect(find.text('sleep-runner'), findsNothing);
        expect(find.text('cold-vault'), findsNothing);

        // Tap sleeping agent -> opens terminal; tap offline agent -> SnackBar.
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:mac-mini:p-sleep')),
        );
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:archive-01:p-off')),
        );
        await tester.pump();
        expect(opened, [('mac-mini', 'p-sleep')]);
        expect(find.text('archive-01 is offline'), findsOneWidget);

        // Long-press pins dev-east into Tier 1.
        await tester.longPress(
          find.byKey(const ValueKey('room-node-row:dev-east')),
        );
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-node-group:dev-east')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-node-pin:dev-east')),
          findsOneWidget,
        );

        // Search matches Offline node by name and auto-expands Offline section.
        await tester.enterText(searchInput, 'vault');
        await tester.pump();
        expect(find.text('cold-vault'), findsOneWidget);
        expect(find.text('workstation-a'), findsNothing);

        // Search matches Sleeping node by note and auto-expands Sleeping section.
        await tester.enterText(searchInput, 'iOS archive');
        await tester.pump();
        expect(find.text('sleep-runner'), findsOneWidget);
        expect(find.text('cold-vault'), findsNothing);

        // Search matches agent title.
        await tester.enterText(searchInput, 'Hidden docs');
        await tester.pump();
        expect(find.text('Hidden docs shell'), findsOneWidget);

        // Non-matching search shows empty state with Clear search and resets cleanly.
        await tester.enterText(searchInput, 'no-such-node');
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-empty-filter-card')),
          findsOneWidget,
        );
        expect(find.text('Clear search'), findsOneWidget);
        expect(find.text('Clear filter'), findsNothing);

        await tester.tap(find.text('Clear search'));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-empty-filter-card')),
          findsNothing,
        );
        expect(find.text('workstation-a'), findsOneWidget);
        expect(find.text('ONLINE · 2'), findsOneWidget);
        expect(find.text('Sleeping (1)'), findsOneWidget);
        expect(find.text('Offline (1)'), findsOneWidget);
      },
    );
  });

  group('E2EE sealed agents rendering', () {
    final fixture =
        jsonDecode(
              File('../testdata/envelopes/vectors.json').readAsStringSync(),
            )
            as Map<String, Object?>;
    final hostKeyLine =
        ((fixture['identities']! as Map<String, Object?>)['host']!
                as Map<String, Object?>)['ssh_pub']!
            as String;
    final firstValid =
        ((fixture['agents_envelope']! as Map<String, Object?>)['valid']!
                    as List<Object?>)
                .first!
            as Map<String, Object?>;
    final roomId = firstValid['room_id']! as String;
    final expectedAgents = (firstValid['expected_agents']! as List<Object?>)
        .cast<Map<String, Object?>>();

    final generated = const TestSshKeyService().generateEd25519();
    final recipientIdentity = RoomIdentity(
      privateKeyPem: generated.privateKeyPem,
      publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
      fingerprintSha256: generated.details.fingerprintSha256,
    );

    testWidgets(
      'renders decrypted agent row from sealed blob and fails closed on tampered blob',
      (tester) async {
        final validInfo = RoomInfo.fromJson({
          'room': roomId,
          'self': 'me',
          'nodes': [
            {
              'name': 'laptop',
              'status': 'online',
              'host_key': hostKeyLine,
              'presence': {
                'agents': fakePresenceBlobJson(
                  roomId: roomId,
                  agents: expectedAgents,
                  keyFingerprint: recipientIdentity.fingerprintSha256,
                ),
              },
            },
          ],
        });
        final controller = await createReadyRoomController(
          repository: InMemoryRoomRepository(
            identity: recipientIdentity,
            paired: true,
          ),
          client: FakeRoomClient(info: validInfo),
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );

        await tester.pumpWidget(wrapRoomPage(controller));
        await pumpRoomFrames(tester);

        final row = find.byKey(const ValueKey('room-agent-row:laptop:pane-1'));
        expect(row, findsOneWidget);
        expect(
          find.descendant(of: row, matching: find.text('fix bug')),
          findsOneWidget,
        );
        expect(
          find.descendant(of: row, matching: find.text('api')),
          findsOneWidget,
        );

        // Tampered blob fails closed with no agent row and no crash.
        final tamperedInfo = RoomInfo.fromJson({
          'room': roomId,
          'self': 'me',
          'nodes': [
            {
              'name': 'laptop',
              'status': 'online',
              'host_key': hostKeyLine,
              'presence': {
                'agents': fakePresenceBlobJson(
                  roomId: roomId,
                  agents: expectedAgents,
                  keyFingerprint: recipientIdentity.fingerprintSha256,
                  sig: 'tampered-sig',
                ),
              },
            },
          ],
        });
        controller.applyWatchedRoom(tamperedInfo);
        await pumpRoomFrames(tester);
        expect(find.text('laptop'), findsOneWidget);
        expect(row, findsNothing);
        expect(find.textContaining('fix bug'), findsNothing);
      },
    );
  });

  group('swipe-left to close agent tab', () {
    testWidgets(
      'partial drag reveals danger delete background and full swipe optimistically closes without opening terminal',
      (tester) async {
        RoomNode? closedNode;
        RoomAgent? closedAgent;
        var openCalls = 0;
        final completer = Completer<bool>();
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-1', AgentState.idle, title: 'fix-tests'),
                testRoomAgent('t-2', AgentState.working, title: 'keep-alive'),
              ],
            ),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            onTerminal: (_, {String? initialTabId}) => openCalls += 1,
            onCloseAgentTab: (node, agent) {
              closedNode = node;
              closedAgent = agent;
              return completer.future;
            },
          ),
        );
        await tester.pump();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:laptop:t-1'),
        );
        final dismissFinder = find.ancestor(
          of: rowFinder,
          matching: find.byType(Dismissible),
        );
        expect(
          tester.widget<Dismissible>(dismissFinder).direction,
          DismissDirection.endToStart,
        );

        final gesture = await tester.startGesture(tester.getCenter(rowFinder));
        await gesture.moveBy(const Offset(-40, 0));
        await tester.pump();
        await gesture.moveBy(const Offset(-120, 0));
        await tester.pump();
        final iconFinder = find.descendant(
          of: dismissFinder,
          matching: find.byIcon(Icons.delete_outline_rounded),
        );
        final scheme = Theme.of(
          tester.element(find.byType(RoomPage)),
        ).colorScheme;
        expect(tester.widget<Icon>(iconFinder).color, scheme.error);
        final bg = tester.widget<Container>(
          find.ancestor(of: iconFinder, matching: find.byType(Container)).first,
        );
        expect(
          (bg.decoration! as BoxDecoration).color,
          scheme.error.withValues(alpha: 0.16),
        );

        await gesture.moveBy(const Offset(-400, 0));
        await gesture.up();
        await tester.pumpAndSettle();

        expect(closedNode?.name, 'laptop');
        expect(closedAgent?.tab, 't-1');
        expect(openCalls, 0);
        expect(rowFinder, findsNothing);

        completer.complete(true);
        await tester.pumpAndSettle();
        await tester.tap(
          find.byKey(const ValueKey('room-agent-row:laptop:t-2')),
        );
        await tester.pump();
        expect(openCalls, 1);
      },
    );

    testWidgets(
      'returning false or throwing rolls back row, shows error SnackBar, and allows retry',
      (tester) async {
        var attempt = 0;
        var openCalls = 0;
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-2', AgentState.error, title: 'lint-fix'),
              ],
            ),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            onTerminal: (_, {String? initialTabId}) => openCalls += 1,
            onCloseAgentTab: (_, _) async {
              attempt += 1;
              if (attempt == 1) return false;
              if (attempt == 2) throw StateError('boom');
              return true;
            },
          ),
        );
        await tester.pump();

        final rowFinder = find.byKey(
          const ValueKey('room-agent-row:workstation-a:t-2'),
        );

        await swipeLeftToClose(tester, rowFinder);
        expect(rowFinder, findsOneWidget);
        expect(
          find.text('Could not close tab on workstation-a.'),
          findsOneWidget,
        );
        await tester.tap(rowFinder);
        await tester.pump();
        expect(openCalls, 1);

        await swipeLeftToClose(tester, rowFinder);
        expect(rowFinder, findsOneWidget);

        await swipeLeftToClose(tester, rowFinder);
        expect(attempt, 3);
        expect(rowFinder, findsNothing);
      },
    );

    testWidgets(
      'offline node, null callback, and going offline mid-dismiss stay safe without Dismissible error',
      (tester) async {
        final client = FakeRoomClient(
          info: RoomInfo(
            room: 'ab12',
            self: 'dev',
            nodes: [
              RoomNode(
                name: 'workstation-b',
                status: NodeStatus.offline,
                agents: [testRoomAgent('t-off', AgentState.idle, title: 'off')],
              ),
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  testRoomAgent('t-on', AgentState.working, title: 'on'),
                ],
              ),
            ],
          ),
        );
        final controller = await createReadyRoomController(client: client);
        var closeCalls = 0;

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            pinnedNodes: const {'workstation-b', 'laptop'},
            onCloseAgentTab: (_, _) async {
              closeCalls += 1;
              return true;
            },
          ),
        );
        await tester.pump();

        final offRow = find.byKey(
          const ValueKey('room-agent-row:workstation-b:t-off'),
        );
        final onRow = find.byKey(const ValueKey('room-agent-row:laptop:t-on'));
        expect(
          tester
              .widget<Dismissible>(
                find.ancestor(of: offRow, matching: find.byType(Dismissible)),
              )
              .direction,
          DismissDirection.none,
        );
        await swipeLeftToClose(tester, offRow);
        expect(closeCalls, 0);

        // Flip online node offline mid-dismiss resize animation.
        await tester.drag(onRow, const Offset(-500, 0));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));
        client.info = RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.offline,
              agents: [testRoomAgent('t-on', AgentState.working, title: 'on')],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull);
        expect(closeCalls, 0);
        expect(onRow, findsOneWidget);

        // Null callback uses DismissDirection.none even when online.
        client.info = RoomInfo(
          room: 'ab12',
          self: 'dev',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [testRoomAgent('t-on', AgentState.working, title: 'on')],
            ),
          ],
        );
        await controller.refresh();
        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();
        expect(
          tester
              .widget<Dismissible>(
                find.ancestor(of: onRow, matching: find.byType(Dismissible)),
              )
              .direction,
          DismissDirection.none,
        );
      },
    );

    testWidgets(
      'reconciles _closedKeys without poisoning reused tab ids, and resets across room switch and controller swap',
      (tester) async {
        final client = FakeRoomClient(
          info: RoomInfo(
            room: 'room-a',
            self: 'alice',
            nodes: [
              RoomNode(
                name: 'laptop',
                status: NodeStatus.online,
                agents: [
                  testRoomAgent('t-1', AgentState.idle, title: 'first-run'),
                ],
              ),
            ],
          ),
        );
        final controller = await createReadyRoomController(client: client);
        var closeCompleter = Completer<bool>();
        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            onCloseAgentTab: (_, _) => closeCompleter.future,
          ),
        );
        await tester.pump();

        // Close t-1 while refresh removes t-1 BEFORE close RPC resolves -> no stale tombstone.
        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        client.info = const RoomInfo(
          room: 'room-a',
          self: 'alice',
          nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
        );
        await controller.refresh();
        await tester.pump();
        closeCompleter.complete(true);
        await tester.pumpAndSettle();

        // Reusing t-1 renders cleanly.
        client.info = RoomInfo(
          room: 'room-a',
          self: 'alice',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-1', AgentState.working, title: 'reused-tab'),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pump();
        expect(find.text('reused-tab'), findsOneWidget);

        // Room switch resets in-flight closed state and ignores stale failure.
        closeCompleter = Completer<bool>();
        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        client.info = RoomInfo(
          room: 'room-b',
          self: 'alice',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-1', AgentState.working, title: 'room-b-agent'),
              ],
            ),
          ],
        );
        await controller.refresh();
        await tester.pump();
        expect(find.text('room-b-agent'), findsOneWidget);
        closeCompleter.complete(false);
        await tester.pumpAndSettle();
        expect(find.byType(SnackBar), findsNothing);

        // Controller swap resets in-flight closed state and ignores stale failure.
        closeCompleter = Completer<bool>();
        await swipeLeftToClose(
          tester,
          find.byKey(const ValueKey('room-agent-row:laptop:t-1')),
        );
        final nextCtrl = await createReadyRoomController(
          room: 'room-c',
          nodes: [
            RoomNode(
              name: 'laptop',
              status: NodeStatus.online,
              agents: [
                testRoomAgent('t-1', AgentState.working, title: 'room-c-agent'),
              ],
            ),
          ],
        );
        await tester.pumpWidget(
          wrapRoomPage(
            nextCtrl,
            onCloseAgentTab: (_, _) => closeCompleter.future,
          ),
        );
        await tester.pump();
        expect(find.text('room-c-agent'), findsOneWidget);
        closeCompleter.complete(false);
        await tester.pumpAndSettle();
        expect(find.byType(SnackBar), findsNothing);
      },
    );
  });

  group('room node access indicators', () {
    testWidgets(
      'renders compact key icon with tooltip for full-access nodes across Tier 1, Tier 2, Sleeping, and Offline rows while keeping restricted nodes silent',
      (tester) async {
        tester.view.physicalSize = const Size(420, 1200);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);

        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: 'build-box',
              status: NodeStatus.online,
              platform: 'linux/arm64',
              note: 'CI runner',
              restricted: true,
              agents: [
                testRoomAgent('t-1', AgentState.working, title: 'run-ci'),
              ],
            ),
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              platform: 'linux/amd64',
              agents: [testRoomAgent('t-2', AgentState.idle, title: 'shell')],
            ),
            const RoomNode(
              name: 'staging-box',
              status: NodeStatus.online,
              platform: 'linux/amd64',
              restricted: true,
            ),
            const RoomNode(
              name: 'dev-east',
              status: NodeStatus.online,
              platform: 'darwin/arm64',
            ),
            const RoomNode(
              name: 'sandbox-01',
              status: NodeStatus.sleeping,
              restricted: true,
            ),
            const RoomNode(name: 'sandbox-open', status: NodeStatus.sleeping),
            const RoomNode(
              name: 'archive-01',
              status: NodeStatus.offline,
              restricted: true,
            ),
            const RoomNode(name: 'archive-open', status: NodeStatus.offline),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            pinnedNodes: const {'workstation-a', 'build-box'},
            onTogglePinNode: (_) {},
            onOpenNodeWeb: (_) {},
          ),
        );
        await tester.pump();
        await tester.tap(
          find.byKey(const ValueKey('room-section-sleeping-toggle')),
        );
        await tester.tap(
          find.byKey(const ValueKey('room-section-offline-toggle')),
        );
        await tester.pump();

        // No lock icons or plain-text access labels appear in Room rows.
        expect(find.byIcon(Icons.lock_outline_rounded), findsNothing);
        expect(find.text('Restricted'), findsNothing);
        expect(find.text('Full access'), findsNothing);

        // Full-access (!restricted) nodes across all tiers render the key indicator.
        for (final name in [
          'workstation-a',
          'dev-east',
          'sandbox-open',
          'archive-open',
        ]) {
          final indicator = find.byKey(ValueKey('room-node-full-access:$name'));
          expect(indicator, findsOneWidget);
          expect(tester.widget(indicator), isA<RoomNodeFullAccessIndicator>());
          final tooltip = tester.widget<Tooltip>(
            find.descendant(of: indicator, matching: find.byType(Tooltip)),
          );
          expect(tooltip.message, RoomNodeFullAccessIndicator.tooltipMessage);
          final icon = tester.widget<Icon>(
            find.descendant(of: indicator, matching: find.byType(Icon)),
          );
          expect(icon.icon, Icons.key_rounded);
          expect(icon.size, 14);
          expect(icon.semanticLabel, 'Full access');
        }

        // Restricted nodes across all tiers stay completely silent.
        for (final name in [
          'build-box',
          'staging-box',
          'sandbox-01',
          'archive-01',
        ]) {
          expect(
            find.byKey(ValueKey('room-node-full-access:$name')),
            findsNothing,
          );
          expect(
            find.byKey(ValueKey('room-node-restricted:$name')),
            findsNothing,
          );
        }

        // Pinned + full-access node renders [name] [key] [pin] in order.
        final keyRect = tester.getRect(
          find.byKey(const ValueKey('room-node-full-access:workstation-a')),
        );
        final pinRect = tester.getRect(
          find.byKey(const ValueKey('room-node-pin:workstation-a')),
        );
        expect(keyRect.right, lessThan(pinRect.left));

        // Pinned + restricted node still shows pin without key indicator.
        expect(
          find.byKey(const ValueKey('room-node-pin:build-box')),
          findsOneWidget,
        );

        // Offline full-access indicator inherits the row's 0.55 dimmed Opacity.
        final offlineOpacity = tester.widget<Opacity>(
          find
              .ancestor(
                of: find.byKey(
                  const ValueKey('room-node-full-access:archive-open'),
                ),
                matching: find.byType(Opacity),
              )
              .first,
        );
        expect(offlineOpacity.opacity, 0.55);
      },
    );

    testWidgets(
      'pinned + full-access long node name ellipsizes cleanly without overflow at 360px and 1.3x text scale',
      (tester) async {
        tester.view.physicalSize = const Size(360, 800);
        tester.view.devicePixelRatio = 1.0;
        addTearDown(tester.view.reset);
        tester.platformDispatcher.textScaleFactorTestValue = 1.3;
        addTearDown(tester.platformDispatcher.clearTextScaleFactorTestValue);

        const longName =
            'very-long-full-access-and-pinned-node-hostname-that-must-ellipsize';
        final controller = await createReadyRoomController(
          nodes: [
            RoomNode(
              name: longName,
              status: NodeStatus.online,
              platform: 'linux/amd64',
              note: 'long note for narrow mobile viewport testing',
              agents: [testRoomAgent('t-1', AgentState.idle, title: 'shell')],
            ),
            const RoomNode(
              name:
                  'another-very-long-restricted-compact-online-hostname-example',
              status: NodeStatus.online,
              platform: 'linux/arm64',
              restricted: true,
            ),
          ],
        );

        await tester.pumpWidget(
          wrapRoomPage(
            controller,
            pinnedNodes: const {longName},
            onTogglePinNode: (_) {},
            onOpenNodeWeb: (_) {},
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);

        expect(find.byIcon(Icons.lock_outline_rounded), findsNothing);
        final keyFinder = find.byKey(
          const ValueKey('room-node-full-access:$longName'),
        );
        final pinFinder = find.byKey(const ValueKey('room-node-pin:$longName'));
        expect(keyFinder, findsOneWidget);
        expect(pinFinder, findsOneWidget);
        expect(
          tester.getRect(keyFinder).right,
          lessThan(tester.getRect(pinFinder).left),
        );
        expect(tester.getRect(pinFinder).right, lessThanOrEqualTo(360));
      },
    );
  });
}

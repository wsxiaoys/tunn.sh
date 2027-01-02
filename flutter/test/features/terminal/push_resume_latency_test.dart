import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/app/shell_navigation_coordinator.dart';
import 'package:tunn_app/core/domain/resume_latency_tracker.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/terminal_event.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_controller.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/inbox_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';
import '../../support/test_ssh_key.dart';

RoomIdentity _makeIdentity() {
  final generated = const TestSshKeyService().generateEd25519(
    comment: 'tunn-test',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

void main() {
  test(
    'ResumeLatencyTracker merges/splits traces, deduplicates milestones, handles clock step-back and throwing sinks',
    () {
      var now = DateTime.utc(2026, 12, 7, 3);
      final events = <TerminalEvent>[];
      final tracker = ResumeLatencyTracker(
        eventSink: events.add,
        clock: () => now,
      );

      final t1 = tracker.startPushTap(
        node: 'gpu',
        tab: 'tab-7',
        state: 'blocked',
        source: 'tap',
      );
      expect(t1, 1);
      expect(
        tracker.ensurePushTap(node: 'gpu', tab: 'tab-7', state: 'blocked'),
        1,
      );
      expect(events.where((e) => e.kind == 'push_tap'), hasLength(1));

      // Foreground resume within window merges onto trace 1; monotonic fallback
      // keeps since_t0_ms non-negative even if wall clock steps backwards.
      now = now.subtract(const Duration(seconds: 30));
      expect(tracker.startForegroundResume(generation: 1), 1);
      expect(
        events.last.fields['since_t0_ms']! as int,
        greaterThanOrEqualTo(0),
      );

      // Per-trace milestone deduplication.
      tracker.markFirstStdout(host: 'gpu', tab: 'tab-7', sinceConnectMs: 50);
      tracker.markFirstStdout(host: 'gpu', tab: 'tab-7', sinceConnectMs: 60);
      expect(events.where((e) => e.kind == 'first_stdout'), hasLength(1));

      tracker.markTabSwitchReady(
        host: 'gpu',
        tab: 'tab-7',
        reason: 'initial_tab_redraw',
        switchMs: 80,
      );
      tracker.markTabSwitchReady(
        host: 'gpu',
        tab: 'tab-7',
        reason: 'already_active',
        switchMs: 0,
      );
      expect(events.where((e) => e.kind == 'tab_switch_ready'), hasLength(1));

      // Advancing past merge window opens a fresh trace.
      now = DateTime.utc(2026, 12, 7, 3, 1);
      expect(tracker.startForegroundResume(generation: 2), 2);
      expect(events.last.fields['origin'], 'foreground_resume');

      // Null and throwing sinks never throw.
      ResumeLatencyTracker().startPushTap(node: 'a', tab: '1', source: 'tap');
      final throwing = ResumeLatencyTracker(
        eventSink: (_) => throw StateError('sink failed'),
      );
      expect(
        () => throwing.startPushTap(node: 'a', tab: '1', source: 'tap'),
        returnsNormally,
      );
    },
  );

  group('PushTapPayload.state & silent reconnect preservation', () {
    test(
      'blocked push state enables expectedBlockedTab even with empty node.agents and survives silent reconnect',
      () async {
        final fake = FakeAsync();
        // Node snapshot has NO agents (empty/stale).
        const node = RoomNode(name: 'gpu', status: NodeStatus.online);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: [node]),
          ),
        );
        addTearDown(roomController.dispose);
        await roomController.init();

        final sessions = <ControllableAuxSession>[];
        final repo = FakeTerminalRepository.callback((
          host,
          initialTabId,
          _,
        ) async {
          final session = ControllableAuxSession(
            state: TermState(
              muxer: 'rex',
              tabs: [
                const TerminalTab(id: 'tab-1', title: 'shell'),
                TerminalTab(
                  id: 'tab-7',
                  title: 'claude',
                  active: initialTabId == 'tab-7',
                  status: const AgentStatus(state: AgentState.blocked),
                ),
              ],
            ),
            initialTabAccepted: initialTabId == 'tab-7',
          );
          sessions.add(session);
          return session;
        });

        final workspace = TerminalWorkspaceController(repo);
        addTearDown(() => fake.run((_) => workspace.dispose()));
        final alerts = InAppAlertController();
        addTearDown(alerts.dispose);

        // Existing session was previously connected, then OS killed the socket
        // while backgrounded.
        final existing = fake.run(
          (_) => workspace.open(roomController.hostFor(node)),
        );
        fake.run((_) => unawaited(existing.connect()));
        await pumpFakeMicrotasks(fake);
        sessions.first.alive = false;

        late ShellNavigationCoordinator nav;
        nav = ShellNavigationCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          alertController: alerts,
          isActive: () => true,
          isTerminalOpen: () => true,
          popToRoot: () {},
          popToTerminalRoute: () {},
          openTerminal:
              (
                n, {
                String? initialTabId,
                bool expectBlocked = false,
                String? previewSnippet,
                String? previewTimestamp,
                AgentState? previewAlertState,
              }) async {},
          onTerminalTargetPrepared: () {},
        );
        addTearDown(nav.dispose);

        // Push arrives with state: 'blocked' while node.agents is empty and
        // existing session is dead -> triggers silent reconnect automatically.
        fake.run(
          (_) => nav.handlePushTap(
            const PushTapPayload(node: 'gpu', tab: 'tab-7', state: 'blocked'),
          ),
        );

        // Frame 0: blocked keypad hint & switching state set immediately.
        expect(existing.isActiveTabBlocked, isTrue);
        expect(existing.isExpectedBlockedTab, isTrue);
        expect(existing.effectiveActiveTabId, 'tab-7');
        expect(existing.switchingTabId, 'tab-7');

        // Let silent reconnect complete.
        await pumpFakeMicrotasks(fake);

        // Silent reconnect preserved switchingTabId across _closeSession and
        // passed initialTabId: 'tab-7' to repository.connect!
        expect(repo.connects, hasLength(2));
        expect(repo.connects.last.initialTabId, 'tab-7');
        expect(existing.status, TerminalConnectionStatus.connected);
        expect(existing.isActiveTabBlocked, isTrue);
        expect(existing.activeTab?.id, 'tab-7');
      },
    );
  });

  group('TerminalWorkspaceController.handleAppResumed concurrency & priority', () {
    test(
      'active session resumes immediately without waiting for slow inactive session, and slow active does not stall inactive sessions past head start',
      () async {
        final fake = FakeAsync();
        final slowInactiveGate = Completer<void>();
        final slowActiveGate = Completer<void>();
        final slowInactive2Gate = Completer<void>();
        final started = <String>[];

        final initialByHost = <String, FakeTerminalSession>{};
        final repo = FakeTerminalRepository.callback((host, _, index) async {
          if (index < 3) {
            final s = FakeTerminalSession();
            initialByHost[host.id] = s;
            return s;
          }
          started.add(host.id);
          if (host.id == 'inactive-1') {
            await slowInactiveGate.future;
          } else if (host.id == 'inactive-2') {
            await slowInactive2Gate.future;
          } else if (host.id == 'active-node') {
            await slowActiveGate.future;
          }
          return FakeTerminalSession();
        });

        final workspace = TerminalWorkspaceController(
          repo,
          inactiveResumeHeadStart: const Duration(milliseconds: 40),
        );
        addTearDown(() => fake.run((_) => workspace.dispose()));

        final inactive1 = fake.run(
          (_) => workspace.open(buildHost('inactive-1')),
        );
        final inactive2 = fake.run(
          (_) => workspace.open(buildHost('inactive-2')),
        );
        final active = fake.run(
          (_) => workspace.open(buildHost('active-node')),
        );
        fake.run((_) {
          unawaited(inactive1.connect());
          unawaited(inactive2.connect());
          unawaited(active.connect());
        });
        await pumpFakeMicrotasks(fake);
        expect(workspace.activeSession, same(active));

        // Mark all three dead (background suspend).
        for (final s in initialByHost.values) {
          s.alive = false;
        }

        final resumeFuture = fake.run((_) => workspace.handleAppResumed());
        await pumpFakeMicrotasks(fake);

        // Active session started FIRST; inactive sessions wait during head start.
        expect(started, ['active-node']);

        // After head start elapses (40ms), BOTH inactive sessions start
        // CONCURRENTLY even though active-node is still blocked!
        fake.run((async) => async.elapse(const Duration(milliseconds: 40)));
        await pumpFakeMicrotasks(fake);
        expect(started, ['active-node', 'inactive-1', 'inactive-2']);

        // Unblock active-node: active becomes connected while inactive sessions
        // are still blocked!
        slowActiveGate.complete();
        await pumpFakeMicrotasks(fake);
        expect(active.status, TerminalConnectionStatus.connected);
        expect(inactive1.status, TerminalConnectionStatus.connecting);
        expect(inactive2.status, TerminalConnectionStatus.connecting);

        // Unblock inactive sessions so handleAppResumed completes cleanly.
        var resumeCompleted = false;
        Object? resumeError;
        unawaited(
          resumeFuture.then(
            (_) => resumeCompleted = true,
            onError: (Object error, StackTrace _) => resumeError = error,
          ),
        );
        slowInactiveGate.complete();
        slowInactive2Gate.complete();
        await pumpFakeMicrotasks(fake);
        expect(resumeError, isNull);
        expect(resumeCompleted, isTrue);
        expect(inactive1.status, TerminalConnectionStatus.connected);
        expect(inactive2.status, TerminalConnectionStatus.connected);
      },
    );

    test(
      'fast active session unlocks inactive sessions immediately without waiting full head start',
      () async {
        final started = <String>[];
        final initialByHost = <String, FakeTerminalSession>{};
        final repo = FakeTerminalRepository.callback((host, _, index) async {
          if (index < 2) {
            final s = FakeTerminalSession();
            initialByHost[host.id] = s;
            return s;
          }
          started.add(host.id);
          return FakeTerminalSession();
        });

        final workspace = TerminalWorkspaceController(
          repo,
          inactiveResumeHeadStart: const Duration(seconds: 5),
        );
        addTearDown(workspace.dispose);

        final inactive = workspace.open(buildHost('inactive'));
        final active = workspace.open(buildHost('active'));
        await inactive.connect();
        await active.connect();
        for (final s in initialByHost.values) {
          s.alive = false;
        }

        final sw = Stopwatch()..start();
        await workspace.handleAppResumed();
        sw.stop();

        expect(started, ['active', 'inactive']);
        // Completed far faster than the 5s head-start cap.
        expect(sw.elapsedMilliseconds, lessThan(500));
      },
    );
  });

  group('Optimistic selectTab & initialTabId fallback', () {
    test(
      'reusing connected session with hasCtrl fires optimistic selectTab without extra fetchState and stays silent on refusal',
      () async {
        const node = RoomNode(name: 'mac', status: NodeStatus.online);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: [node]),
          ),
        );
        addTearDown(roomController.dispose);
        await roomController.init();

        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.callback(
          (_, _, _) async => auxSession,
        );
        final workspace = TerminalWorkspaceController(repo);
        addTearDown(workspace.dispose);
        final alerts = InAppAlertController();
        addTearDown(alerts.dispose);

        final session = workspace.open(roomController.hostFor(node));
        await session.connect();
        await pumpEventQueue();
        expect(auxSession.fetchStateCalls, 1);

        final nav = ShellNavigationCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          alertController: alerts,
          isActive: () => true,
          isTerminalOpen: () => false,
          popToRoot: () {},
          popToTerminalRoute: () {},
          openTerminal:
              (
                _, {
                String? initialTabId,
                bool expectBlocked = false,
                String? previewSnippet,
                String? previewTimestamp,
                AgentState? previewAlertState,
              }) async {},
          onTerminalTargetPrepared: () {},
        );
        addTearDown(nav.dispose);

        // Jump to a brand-new tab ('tab-9') not yet in local session.tabs:
        // must fire selectTab('tab-9') immediately WITHOUT a preceding fetchState().
        nav.scheduleTabJump(session, 'tab-9', title: 'new-agent');
        await pumpEventQueue();
        expect(auxSession.selectedTabs, ['tab-9']);
        expect(auxSession.fetchStateCalls, 1);

        // When optimistic selectTab is refused by server (stale tab), it rolls
        // back silently with NO "[tab switch failed]" text written to buffer.
        auxSession.refuseTabActions = true;
        nav.scheduleTabJump(session, 'tab-stale', title: 'gone');
        await pumpEventQueue();
        expect(auxSession.selectedTabs, ['tab-9', 'tab-stale']);
        expect(session.tabActionFailure, isNull);
        expect(session.isSwitchingTab, isFalse);
      },
    );

    test(
      'AppResumeCoordinator background SOCKS reset marks socksBackground true and ignores stale generation endpoint updates',
      () async {
        final events = <TerminalEvent>[];
        final tracker = ResumeLatencyTracker(eventSink: events.add);
        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(room: 'r1', self: 'ios', nodes: []),
          ),
        );
        addTearDown(roomController.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        final socksGate = Completer<String>();
        final socksProxy = TunnSocksProxy(
          FakeSocksBackend(),
          resetInvoker: (_) => socksGate.future,
        )..start(relay: 'tunn.sh', keyPem: 'KEY');

        var endpointChanges = 0;
        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          resetSocksProxy: ({required isStillCurrent}) {
            if (!socksProxy.isRunning) return false;
            final beforeAddr = socksProxy.endpoint?.addr;
            unawaited(() async {
              final ep = await socksProxy.resetAsync();
              if (!isStillCurrent()) return;
              if (beforeAddr != null && ep.addr != beforeAddr) {
                endpointChanges += 1;
              }
            }());
            return true;
          },
          resetRelay: () async {},
          latencyTracker: tracker,
          initialState: AppLifecycleState.paused,
        );
        addTearDown(coordinator.dispose);
        coordinator.attachShell(
          onBackground: () {},
          onResumedAfterReset: () {},
        );

        coordinator.handleLifecycleState(AppLifecycleState.resumed);
        await pumpEventQueue();

        final phase1 = events.firstWhere((e) => e.kind == 'resume_phase1_done');
        expect(phase1.fields['socks_background'], isTrue);

        // Re-background before SOCKS finishes; stale endpoint change is ignored.
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        socksGate.complete('{"ok":true,"addr":"127.0.0.1:60000"}');
        await pumpEventQueue();
        expect(endpointChanges, 0);
      },
    );
  });

  group('Cold-start stale-while-revalidate push dial', () {
    Future<
      ({
        RoomController roomController,
        TerminalWorkspaceController workspaceController,
        PushController pushController,
        FakePushService pushService,
        FakeRoomClient roomClient,
        FakeTerminalRepository terminalRepo,
        List<TerminalEvent> events,
      })
    >
    pumpColdStart(
      WidgetTester tester, {
      required RoomInfo cachedRoom,
      required PushTapPayload initialPush,
      required Future<SshTerminalSession> Function(
        RoomTarget host,
        String? initialTabId,
        int callIndex,
      )
      connectFactory,
    }) async {
      final events = <TerminalEvent>[];
      final tracker = ResumeLatencyTracker(eventSink: events.add);
      final roomClient = FakeRoomClient()..gate = Completer<void>();
      final roomController = RoomController(
        InMemoryRoomRepository(
          identity: _makeIdentity(),
          paired: true,
          cachedRoom: cachedRoom,
        ),
        roomClient,
      );
      final terminalRepo = FakeTerminalRepository.callback(connectFactory);
      final workspaceController = TerminalWorkspaceController(
        terminalRepo,
        latencyTracker: tracker,
      );
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
        initialNotification: initialPush,
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async => '{"ok":true,"stdout":""}',
        ),
        roomController: roomController,
        latencyTracker: tracker,
      );

      await mountAppShell(
        tester,
        roomController: roomController,
        terminalRepository: terminalRepo,
        workspaceController: workspaceController,
        inboxRepository: KvInboxRepository(MemoryKvStore()),
        pushController: pushController,
        latencyTracker: tracker,
        frames: 6,
      );

      return (
        roomController: roomController,
        workspaceController: workspaceController,
        pushController: pushController,
        pushService: pushService,
        roomClient: roomClient,
        terminalRepo: terminalRepo,
        events: events,
      );
    }

    testWidgets(
      'opens terminal immediately while connecting with pinned hostKey and keeps connected session even if live room says offline',
      (tester) async {
        const cachedRoom = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUKEY',
            ),
          ],
        );
        final harness = await pumpColdStart(
          tester,
          cachedRoom: cachedRoom,
          initialPush: const PushTapPayload(
            node: 'gpu',
            tab: 'tab-7',
            state: 'blocked',
          ),
          connectFactory: (_, initialTabId, _) async => ControllableAuxSession(
            state: const TermState(
              muxer: 'rex',
              tabs: [TerminalTab(id: 'tab-7', title: 'claude', active: true)],
            ),
            initialTabAccepted: initialTabId == 'tab-7',
          ),
        );
        addTearDown(() {
          harness.pushController.dispose();
          harness.roomController.dispose();
          harness.workspaceController.dispose();
          harness.pushService.dispose();
        });

        // Room is STILL connecting, yet terminal opened speculatively!
        expect(harness.roomController.status, RoomStatus.connecting);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(harness.terminalRepo.connects.single.host, 'gpu');
        expect(harness.terminalRepo.connects.single.initialTabId, 'tab-7');
        expect(
          harness.events.where((e) => e.kind == 'push_cold_start_speculative'),
          hasLength(1),
        );
        expect(
          harness.workspaceController.activeSession?.status,
          TerminalConnectionStatus.connected,
        );

        // Even if live room reports gpu offline, an already-connected session
        // is kept open.
        harness.roomClient.info = const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', status: NodeStatus.offline)],
        );
        harness.roomClient.gate!.complete();
        await tester.pumpAndSettle();

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(harness.workspaceController.sessions, hasLength(1));
      },
    );

    testWidgets(
      'rolls back to Room and closes unconnected speculative session when live room reports node offline',
      (tester) async {
        const cachedRoom = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUKEY',
            ),
          ],
        );
        final pendingConnect = Completer<SshTerminalSession>();
        final harness = await pumpColdStart(
          tester,
          cachedRoom: cachedRoom,
          initialPush: const PushTapPayload(
            node: 'gpu',
            tab: 'tab-7',
            state: 'blocked',
          ),
          connectFactory: (_, _, _) => pendingConnect.future,
        );
        addTearDown(() {
          harness.pushController.dispose();
          harness.roomController.dispose();
          harness.workspaceController.dispose();
          harness.pushService.dispose();
        });

        // Speculatively dialed while connecting (still in connecting state).
        expect(harness.roomController.status, RoomStatus.connecting);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(
          harness.workspaceController.activeSession?.status,
          TerminalConnectionStatus.connecting,
        );

        // Live room settles and reports gpu is offline -> rolls back to Room
        // (default when Inbox tab is hidden) and closes the speculative session.
        harness.roomClient.info = const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [RoomNode(name: 'gpu', status: NodeStatus.offline)],
        );
        harness.roomClient.gate!.complete();
        await tester.pumpAndSettle();

        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byKey(const ValueKey('room-appbar-title')), findsOneWidget);
        expect(harness.workspaceController.sessions, isEmpty);
      },
    );

    testWidgets(
      'replaces unconnected speculative session and re-dials when live room has rotated hostKey',
      (tester) async {
        const oldKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIOLDKEY';
        const newKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINEWKEY';
        const cachedRoom = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(name: 'gpu', status: NodeStatus.online, hostKey: oldKey),
          ],
        );
        final firstConnect = Completer<SshTerminalSession>();
        final harness = await pumpColdStart(
          tester,
          cachedRoom: cachedRoom,
          initialPush: const PushTapPayload(
            node: 'gpu',
            tab: 'tab-7',
            state: 'blocked',
          ),
          connectFactory: (host, initialTabId, callIndex) {
            if (callIndex == 0) {
              return firstConnect.future;
            }
            return Future.value(
              ControllableAuxSession(
                state: const TermState(
                  muxer: 'rex',
                  tabs: [
                    TerminalTab(
                      id: 'tab-7',
                      title: 'claude',
                      active: true,
                      status: AgentStatus(state: AgentState.blocked),
                    ),
                  ],
                ),
                initialTabAccepted: initialTabId == 'tab-7',
              ),
            );
          },
        );
        addTearDown(() {
          harness.pushController.dispose();
          harness.roomController.dispose();
          harness.workspaceController.dispose();
          harness.pushService.dispose();
        });

        expect(harness.terminalRepo.connects, hasLength(1));
        expect(harness.terminalRepo.connects.single.hostKey, oldKey);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Live room arrives with a rotated hostKey while speculative connect
        // has not yet succeeded -> must close stale session and re-dial with
        // newKey, preserving target tab and expectBlocked.
        harness.roomClient.info = const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(name: 'gpu', status: NodeStatus.online, hostKey: newKey),
          ],
        );
        harness.roomClient.gate!.complete();
        await tester.pumpAndSettle();

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(harness.terminalRepo.connects, hasLength(2));
        expect(harness.terminalRepo.connects.last.hostKey, newKey);
        expect(harness.terminalRepo.connects.last.initialTabId, 'tab-7');
        expect(
          harness.workspaceController.activeSession?.status,
          TerminalConnectionStatus.connected,
        );
      },
    );

    testWidgets(
      'switching to another node before fetchRoom settles does not yank user to Inbox when speculative node is offline',
      (tester) async {
        const cachedRoom = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIGPUKEY',
            ),
            RoomNode(
              name: 'mac',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMACKEY',
            ),
          ],
        );
        final pendingGpu = Completer<SshTerminalSession>();
        final harness = await pumpColdStart(
          tester,
          cachedRoom: cachedRoom,
          initialPush: const PushTapPayload(
            node: 'gpu',
            tab: 'tab-7',
            state: 'blocked',
          ),
          connectFactory: (host, _, _) {
            if (host.name == 'gpu') {
              return pendingGpu.future;
            }
            return Future.value(
              ControllableAuxSession(
                state: const TermState(
                  muxer: 'rex',
                  tabs: [
                    TerminalTab(id: 'tab-1', title: 'shell', active: true),
                  ],
                ),
              ),
            );
          },
        );
        addTearDown(() {
          harness.pushController.dispose();
          harness.roomController.dispose();
          harness.workspaceController.dispose();
          harness.pushService.dispose();
        });

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(harness.workspaceController.activeSession?.host.name, 'gpu');

        // User switches to 'mac' while fetchRoom is still in flight.
        final macSession = harness.workspaceController.open(
          harness.roomController.hostFor(cachedRoom.nodes[1]),
        );
        await macSession.connect();
        await tester.pump();
        expect(harness.workspaceController.activeSession?.host.name, 'mac');

        // Live room settles with gpu offline and mac online -> must NOT yank
        // the user back to Inbox while they are viewing mac!
        harness.roomClient.info = const RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(name: 'gpu', status: NodeStatus.offline),
            RoomNode(
              name: 'mac',
              status: NodeStatus.online,
              hostKey: 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMACKEY',
            ),
          ],
        );
        harness.roomClient.gate!.complete();
        await tester.pumpAndSettle();

        expect(find.byType(TerminalPage), findsOneWidget);
        expect(harness.workspaceController.activeSession?.host.name, 'mac');
        expect(harness.workspaceController.sessions.map((s) => s.host.name), [
          'mac',
        ]);
      },
    );
  });

  group('Review regression tests', () {
    test(
      'overlapping handleAppResumed calls while _closeSession is pending coalesce into one silent reconnect preserving initialTabId and expectedBlockedTabId',
      () async {
        final closeGate = Completer<void>();
        final sessions = <ControllableAuxSession>[];
        final repo = FakeTerminalRepository.callback((
          host,
          initialTabId,
          index,
        ) async {
          final session = ControllableAuxSession(
            state: TermState(
              muxer: 'rex',
              tabs: [
                TerminalTab(
                  id: 'tab-1',
                  title: 'shell',
                  active: initialTabId != 'tab-7',
                ),
                TerminalTab(
                  id: 'tab-7',
                  title: 'claude',
                  active: initialTabId == 'tab-7',
                  status: const AgentStatus(state: AgentState.blocked),
                ),
              ],
            ),
            initialTabAccepted: initialTabId == 'tab-7',
          );
          if (index == 0) {
            session.closeGate = closeGate;
          }
          sessions.add(session);
          return session;
        });

        final controller = TerminalSessionController(
          host: buildHost('gpu'),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await pumpEventQueue();
        expect(repo.connects, hasLength(1));

        // Mark old socket dead and arm pending blocked-tab navigation.
        sessions.first.alive = false;
        controller.expectBlockedTab('tab-7');
        controller.beginTabSwitch('tab-7', title: 'claude');

        // Trigger two overlapping handleAppResumed() calls while _closeSession
        // is blocked on closeGate.
        final first = controller.handleAppResumed();
        await pumpEventQueue();
        final second = controller.handleAppResumed();

        expect(controller.isReconnecting, isTrue);
        expect(controller.isExpectedBlockedTab, isTrue);
        expect(controller.switchingTabId, 'tab-7');

        closeGate.complete();
        await Future.wait([first, second]);

        // Only ONE reconnect connect() call should have fired, carrying
        // initialTabId: 'tab-7' and preserving blocked state.
        expect(repo.connects, hasLength(2));
        expect(repo.connects.last.initialTabId, 'tab-7');
        expect(controller.status, TerminalConnectionStatus.connected);
        expect(controller.isActiveTabBlocked, isTrue);
      },
    );

    test(
      'optimistic selectTab(silentFailure: true) clears isExpectedBlockedTab when tabAction fails and fetchState is unavailable',
      () async {
        final auxSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'herdr',
            tabs: [TerminalTab(id: 'tab-1', title: 'shell', active: true)],
          ),
        );
        final repo = FakeTerminalRepository.callback(
          (_, _, _) async => auxSession,
        );
        final controller = TerminalSessionController(
          host: buildHost('mac'),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        await pumpEventQueue();

        controller.expectBlockedTab('tab-stale');
        controller.beginTabSwitch('tab-stale', title: 'gone');
        expect(controller.isExpectedBlockedTab, isTrue);

        auxSession.refuseTabActions = true;
        auxSession.failFetchState = true;

        final ok = await controller.selectTab('tab-stale', silentFailure: true);
        await pumpEventQueue();

        expect(ok, isFalse);
        expect(controller.isExpectedBlockedTab, isFalse);
        expect(controller.isActiveTabBlocked, isFalse);
        expect(controller.tabActionFailure, isNull);
      },
    );

    test(
      'silent reconnect interrupting in-flight selectTab on older node (initialTabAccepted=false) re-selects target tab and clears scrim instead of sticking',
      () async {
        final stuckSelectGate = Completer<void>();
        final initialSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/old',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab-1', title: 'shell', active: true),
              TerminalTab(
                id: 'tab-7',
                title: 'claude',
                status: AgentStatus(state: AgentState.blocked),
              ),
            ],
          ),
          selectGate: stuckSelectGate,
        );
        // Older node: rejects TUNN_INITIAL_TAB (`initialTabAccepted: false`)
        // and initially lands on tab-1.
        final reconnectedSession = ControllableAuxSession(
          state: const TermState(
            cwd: '/new',
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab-1', title: 'shell', active: true),
              TerminalTab(
                id: 'tab-7',
                title: 'claude',
                status: AgentStatus(state: AgentState.blocked),
              ),
            ],
          ),
        );
        final repo = FakeTerminalRepository.callback((_, _, callIndex) async {
          return callIndex == 0 ? initialSession : reconnectedSession;
        });
        final controller = TerminalSessionController(
          host: buildHost('gpu'),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(() {
          if (!stuckSelectGate.isCompleted) stuckSelectGate.complete();
          controller.dispose();
        });

        await controller.connect();
        await pumpEventQueue();
        expect(controller.activeTab?.id, 'tab-1');

        // Start an optimistic/manual selectTab('tab-7') with expectedBlockedTab
        // (no ShellNavigationCoordinator._pendingJumpListener attached).
        controller.expectBlockedTab('tab-7');
        unawaited(controller.selectTab('tab-7', silentFailure: true));
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.switchingTabId, 'tab-7');

        // Silent reconnect interrupts while selectTab is still in flight.
        initialSession.alive = false;
        await controller.handleAppResumed();
        await pumpEventQueue();

        // Reconnected session automatically drove selectTab('tab-7') on the
        // older node and armed redraw wait; emitting stdout lifts the scrim!
        expect(reconnectedSession.selectedTabs, ['tab-7']);
        expect(controller.activeTab?.id, 'tab-7');
        expect(controller.isExpectedBlockedTab, isFalse);
        expect(controller.isActiveTabBlocked, isTrue);

        reconnectedSession.emitStdout(
          '${terminalSwitchResetMarker}tab-7 live frame\r\n',
        );
        await pumpEventQueue();
        expect(controller.isSwitchingTab, isFalse);
        expect(controller.cwd, '/new');
      },
    );

    test(
      'silent reconnect interrupting in-flight selectTab clears scrim and expectedBlockedTab when reconnected node lacks ctrl or target tab',
      () async {
        final stuckSelectGate = Completer<void>();
        final initialSession = ControllableAuxSession(
          state: const TermState(
            muxer: 'rex',
            tabs: [
              TerminalTab(id: 'tab-1', title: 'shell', active: true),
              TerminalTab(id: 'tab-7', title: 'claude'),
            ],
          ),
          selectGate: stuckSelectGate,
        );
        // Reconnected node has degraded ctrl (fetchState returns null).
        final degradedSession = ControllableAuxSession(
          state: const TermState(muxer: 'rex'),
        )..failFetchState = true;
        final repo = FakeTerminalRepository.callback((_, _, callIndex) async {
          return callIndex == 0 ? initialSession : degradedSession;
        });
        final controller = TerminalSessionController(
          host: buildHost('gpu'),
          repository: repo,
          pollingPolicy: const TerminalCtrlPollingPolicy.fixed(
            Duration(hours: 1),
            cpuWarmupDelay: Duration(hours: 1),
          ),
        );
        addTearDown(() {
          if (!stuckSelectGate.isCompleted) stuckSelectGate.complete();
          controller.dispose();
        });

        await controller.connect();
        await pumpEventQueue();
        controller.expectBlockedTab('tab-7');
        unawaited(controller.selectTab('tab-7', silentFailure: true));
        expect(controller.isSwitchingTab, isTrue);
        expect(controller.isExpectedBlockedTab, isTrue);

        initialSession.alive = false;
        await controller.handleAppResumed();
        await pumpEventQueue();

        expect(controller.isSwitchingTab, isFalse);
        expect(controller.isExpectedBlockedTab, isFalse);
      },
    );
  });
}

import 'dart:async';

import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_resume_coordinator.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/test_ssh_key.dart';

RoomIdentity _makeIdentity() {
  final generated = const TestSshKeyService().generateEd25519(
    comment: 'tunn-mobile',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

RoomAgent _agent(String tab, AgentState state) => RoomAgent(
  tab: tab,
  status: AgentStatus(state: state),
);

RoomInfo _room(List<RoomAgent> agents) => RoomInfo(
  room: 'room-1',
  self: 'phone',
  nodes: [
    RoomNode(name: 'workstation-a', status: NodeStatus.online, agents: agents),
  ],
);

NativePushRelayClient _relayClient({
  List<String>? cmds,
  Future<void> Function(String cmd)? onCmd,
}) => NativePushRelayClient(
  invoke:
      ({
        required String relay,
        required String keyPem,
        required String relayHostKey,
        required String cmd,
      }) async {
        cmds?.add(cmd);
        if (onCmd != null) {
          await onCmd(cmd);
        }
        return '{"ok":true,"stdout":""}';
      },
);

class _GatedEndLiveActivityPushService extends FakePushService {
  _GatedEndLiveActivityPushService({super.status, this.endGate});

  Completer<void>? endGate;

  @override
  Future<void> endLiveActivity({bool dismissImmediately = false}) async {
    final gate = endGate;
    if (gate != null) {
      endGate = null;
      await gate.future;
    }
    await super.endLiveActivity(dismissImmediately: dismissImmediately);
  }
}

class _ObservableNativeEnablePushService extends FakePushService {
  _ObservableNativeEnablePushService({
    super.status,
    this.setEnabledGate,
    this.onSetEnabled,
  });

  Completer<void>? setEnabledGate;
  void Function(bool enabled)? onSetEnabled;

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async {
    final gate = setEnabledGate;
    if (gate != null) {
      setEnabledGate = null;
      await gate.future;
    }
    onSetEnabled?.call(enabled);
    await super.setLiveActivityEnabled(enabled);
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('LiveActivityCounts.fromRoom', () {
    test('counts non-idle agents on online nodes only', () {
      final room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            agents: [
              _agent('t1', AgentState.working),
              _agent('t2', AgentState.working),
              _agent('t3', AgentState.blocked),
              _agent('t4', AgentState.error),
              _agent('t5', AgentState.done),
              _agent('t6', AgentState.idle),
            ],
          ),
          RoomNode(
            name: 'workstation-b',
            status: NodeStatus.offline,
            agents: [
              _agent('t7', AgentState.blocked),
              _agent('t8', AgentState.error),
            ],
          ),
        ],
      );

      final counts = LiveActivityCounts.fromRoom(room);
      expect(
        counts,
        const LiveActivityCounts(working: 2, blocked: 1, error: 1, done: 1),
      );
      expect(counts.isActive, isTrue);
    });

    test('isActive is false when only idle or done agents exist', () {
      final room = _room([
        _agent('t1', AgentState.idle),
        _agent('t2', AgentState.done),
      ]);

      final counts = LiveActivityCounts.fromRoom(room);
      expect(counts, const LiveActivityCounts(done: 1));
      expect(counts.isActive, isFalse);
    });
  });

  group('NativePushRelayClient.registerLiveActivity', () {
    late RoomIdentity identity;
    const relay = RelayConfig();

    setUp(() {
      identity = _makeIdentity();
    });

    NativePushRelayClient makeClient(List<String> cmds) =>
        _relayClient(cmds: cmds);

    test('builds push live --enabled=false command', () async {
      final cmds = <String>[];
      final client = makeClient(cmds);

      await client.registerLiveActivity(
        identity: identity,
        relay: relay,
        enabled: false,
      );

      expect(cmds, ['push live --enabled=false']);
    });

    test('builds full iOS command with start and update hex tokens', () async {
      final cmds = <String>[];
      final client = makeClient(cmds);

      await client.registerLiveActivity(
        identity: identity,
        relay: relay,
        enabled: true,
        platform: 'ios',
        env: 'sandbox',
        startToken: 'AABB0011',
        updateToken: 'CCDD2233',
      );

      expect(cmds, [
        'push live --enabled=true --platform ios --env sandbox '
            '--start-token aabb0011 --update-token ccdd2233 --armed=false',
      ]);
    });

    test(
      'emits --armed=true for iOS when armed and omits it for Android',
      () async {
        final cmds = <String>[];
        final client = makeClient(cmds);

        await client.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          platform: 'ios',
          env: 'prod',
          startToken: 'deadbeef',
          armed: true,
        );
        await client.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          platform: 'android',
          env: 'prod',
          armed: true,
        );

        expect(cmds, [
          'push live --enabled=true --platform ios --env prod '
              '--start-token deadbeef --armed=true',
          'push live --enabled=true --platform android --env prod',
        ]);
      },
    );

    test('builds clear-update-token flag and omits update-token', () async {
      final cmds = <String>[];
      final client = makeClient(cmds);

      await client.registerLiveActivity(
        identity: identity,
        relay: relay,
        enabled: true,
        platform: 'ios',
        env: 'prod',
        startToken: 'deadbeef',
        updateToken: 'ignored',
        clearUpdateToken: true,
      );

      expect(cmds, [
        'push live --enabled=true --platform ios --env prod '
            '--start-token deadbeef --clear-update-token --armed=false',
      ]);
    });

    test('builds Android command without iOS tokens', () async {
      final cmds = <String>[];
      final client = makeClient(cmds);

      await client.registerLiveActivity(
        identity: identity,
        relay: relay,
        enabled: true,
        platform: 'android',
        env: 'prod',
      );

      expect(cmds, ['push live --enabled=true --platform android --env prod']);
    });

    test('rejects invalid platform, env, or non-hex tokens', () async {
      final client = makeClient(<String>[]);

      await expectLater(
        () => client.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          platform: 'web',
        ),
        throwsA(isA<AppFailure>()),
      );
      await expectLater(
        () => client.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          env: 'staging',
        ),
        throwsA(isA<AppFailure>()),
      );
      await expectLater(
        () => client.registerLiveActivity(
          identity: identity,
          relay: relay,
          enabled: true,
          startToken: 'not-hex!!',
        ),
        throwsA(isA<AppFailure>()),
      );
    });
  });

  group('LiveActivityController', () {
    late RoomIdentity identity;
    late InMemoryRoomRepository repo;
    late FakeRoomClient roomClient;
    late RoomController roomController;
    late FakePushService pushService;
    late List<String> relayCmds;
    late NativePushRelayClient relayClient;
    late MemoryKvStore kvStore;
    late LiveActivityController controller;

    setUp(() async {
      identity = _makeIdentity();
      repo = InMemoryRoomRepository(identity: identity, paired: true);
      roomClient = FakeRoomClient(
        info: _room([
          _agent('t1', AgentState.working),
          _agent('t2', AgentState.blocked),
        ]),
      );
      roomController = RoomController(repo, roomClient);
      pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'sandbox',
        ),
      );
      relayCmds = <String>[];
      relayClient = _relayClient(cmds: relayCmds);
      kvStore = MemoryKvStore();
      controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        preferences: KvLiveActivityPreferences(kvStore),
      );
    });

    tearDown(() {
      controller.dispose();
      roomController.dispose();
      pushService.dispose();
    });

    test(
      'defaults to enabled before and after load, syncs relay & active counts, and persists explicit opt-out across restarts',
      () async {
        expect(controller.isEnabled, isTrue);

        await roomController.init();
        await controller.load();

        expect(controller.isSupported, isTrue);
        expect(controller.isEnabled, isTrue);
        expect(await kvStore.read(liveActivityEnabledKvKey), isNull);
        expect(pushService.liveActivityEnabledCalls, [true]);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox --armed=false',
        ]);
        expect(pushService.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1, blocked: 1),
        ]);

        // Toggling OFF persists 'false', ends activity immediately, and disables native & relay.
        await controller.setEnabled(false);

        expect(controller.isEnabled, isFalse);
        expect(await kvStore.read(liveActivityEnabledKvKey), 'false');
        expect(pushService.endedLiveActivities, [true]);
        expect(pushService.liveActivityEnabledCalls.last, isFalse);
        expect(relayCmds.last, 'push live --enabled=false');

        // Restarting with persisted 'false' stays OFF and sends no relay enable.
        final restartedPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );
        final restartedCmds = <String>[];
        final restarted = LiveActivityController(
          pushService: restartedPush,
          relayClient: _relayClient(cmds: restartedCmds),
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(() {
          restarted.dispose();
          restartedPush.dispose();
        });

        await restarted.load();
        expect(restarted.isEnabled, isFalse);
        expect(restartedPush.liveActivityEnabledCalls, [false]);
        expect(restartedPush.syncedLiveActivityCounts, isEmpty);
        expect(restartedCmds, isEmpty);

        // Re-enabling persists 'true', re-arms native, and syncs relay & counts.
        await restarted.setEnabled(true);
        expect(restarted.isEnabled, isTrue);
        expect(await kvStore.read(liveActivityEnabledKvKey), 'true');
        expect(restartedPush.liveActivityEnabledCalls.last, isTrue);
        expect(restartedCmds, [
          'push live --enabled=true --platform ios --env sandbox --armed=false',
        ]);
        expect(restartedPush.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1, blocked: 1),
        ]);
      },
    );

    test(
      'unpaired cold-start keeps native disabled while unpaired, then auto-arms on pairing (iOS & Android)',
      () async {
        for (final platform in ['ios', 'android']) {
          final unpairedRepo = InMemoryRoomRepository(
            identity: identity,
            paired: false,
          );
          final unpairedRoom = RoomController(unpairedRepo, roomClient);
          final localPush = FakePushService(
            status: PushStatus(
              status: PushAuthorizationStatus.authorized,
              platform: platform,
              env: 'sandbox',
            ),
          );
          final localCmds = <String>[];
          final localController = LiveActivityController(
            pushService: localPush,
            relayClient: _relayClient(cmds: localCmds),
            roomController: unpairedRoom,
            preferences: KvLiveActivityPreferences(MemoryKvStore()),
          );
          addTearDown(() {
            localController.dispose();
            unpairedRoom.dispose();
            localPush.dispose();
          });

          await unpairedRoom.init();
          expect(unpairedRoom.status, RoomStatus.needsSetup);
          await localController.load();

          // Preference defaults ON, but native stays disabled while unpaired.
          expect(localController.isEnabled, isTrue);
          expect(localPush.liveActivityEnabledCalls, [false]);
          expect(localPush.syncedLiveActivityCounts, isEmpty);
          expect(localCmds, isEmpty);

          // Connecting / pairing automatically re-arms native, registers relay, and syncs counts.
          await unpairedRoom.connect();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);

          expect(unpairedRoom.status, RoomStatus.ready);
          expect(localPush.liveActivityEnabledCalls, [false, true]);
          expect(localCmds, hasLength(1));
          expect(
            localCmds.single,
            contains('push live --enabled=true --platform $platform'),
          );
          expect(localPush.syncedLiveActivityCounts, [
            const LiveActivityCounts(working: 1, blocked: 1),
          ]);
        }
      },
    );

    test(
      'deduplicates unchanged room counts and ends softly on active -> 0',
      () async {
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);

        expect(pushService.syncedLiveActivityCounts, hasLength(1));

        // Identical room snapshot should not re-sync native.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.syncedLiveActivityCounts, hasLength(1));

        // Changing counts syncs once.
        roomClient.info = _room([_agent('t1', AgentState.working)]);
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1, blocked: 1),
          const LiveActivityCounts(working: 1),
        ]);

        // Transitioning active -> 0 calls endLiveActivity(dismissImmediately: false).
        roomClient.info = _room([_agent('t1', AgentState.done)]);
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, [false]);
      },
    );

    test(
      'syncs ActivityKit start, update, and clear_update tokens when enabled',
      () async {
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);
        relayCmds.clear();

        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox --start-token aa11bb22 --armed=false',
        ]);

        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.update,
            token: 'cc33dd44',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(
          relayCmds.last,
          'push live --enabled=true --platform ios --env sandbox '
          '--start-token aa11bb22 --update-token cc33dd44 --armed=false',
        );

        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.clearUpdate,
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(
          relayCmds.last,
          'push live --enabled=true --platform ios --env sandbox '
          '--start-token aa11bb22 --clear-update-token --armed=false',
        );
      },
    );

    test(
      'handleForegroundResume sends clearUpdateToken on iOS only when idle and updateToken is null',
      () async {
        roomClient.info = _room([_agent('t1', AgentState.done)]);
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);

        // Seed a start token, with no active update token on iOS.
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();

        // 1. iOS non-stale idle with _updateToken == null -> sends --clear-update-token,
        // and does NOT call endLiveActivity.
        pushService.endedLiveActivities.clear();
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --clear-update-token --armed=false',
        ]);
        expect(pushService.endedLiveActivities, isEmpty);

        // 2. iOS with _updateToken != null -> sends --update-token (no --clear-update-token),
        // and calls endLiveActivity(dismissImmediately: false) to clean up orphaned activity.
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.update,
            token: 'cc33dd44',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();
        pushService.endedLiveActivities.clear();

        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --update-token cc33dd44 --armed=false',
        ]);
        expect(pushService.endedLiveActivities, [false]);

        // 3. Android -> never sends --clear-update-token, and runs pending idle
        // cleanup once (no updateToken required on Android).
        final androidPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );
        final androidController = LiveActivityController(
          pushService: androidPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          androidController.dispose();
          androidPush.dispose();
        });

        await androidController.load();
        await androidController.setEnabled(true);
        relayCmds.clear();
        androidPush.endedLiveActivities.clear();

        await androidController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform android --env prod',
        ]);
        expect(androidPush.endedLiveActivities, [false]);
      },
    );

    test(
      'handleForegroundResume defers clearUpdateToken when stale and skips it if fresh snapshot is active',
      () async {
        final activeRoom = _room([_agent('t1', AgentState.working)]);
        final idleRoom = _room([_agent('t1', AgentState.done)]);

        roomClient.info = activeRoom;
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);

        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();
        pushService.syncedLiveActivityCounts.clear();

        // Case 1: Stale -> active (even with unchanged counts from before backgrounding).
        controller.markRoomSnapshotStale();
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);

        // Must NOT send --clear-update-token while snapshot is stale.
        expect(relayCmds, isEmpty);
        expect(pushService.syncedLiveActivityCounts, isEmpty);

        // Fresh active snapshot arrives -> syncs local Live Activity, still no --clear-update-token.
        roomClient.info = activeRoom;
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);

        expect(relayCmds, isEmpty);
        expect(pushService.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1),
        ]);

        // Case 2: Stale -> idle.
        controller.markRoomSnapshotStale();
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, isEmpty);

        // Fresh idle snapshot arrives -> now sends --clear-update-token once.
        roomClient.info = idleRoom;
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);

        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --clear-update-token --armed=false',
        ]);

        // Subsequent idle refresh does NOT re-send --clear-update-token.
        relayCmds.clear();
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(
          relayCmds.where((cmd) => cmd.contains('--clear-update-token')),
          isEmpty,
        );

        // Case 3: Non-stale -> idle immediately sends --clear-update-token.
        relayCmds.clear();
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --clear-update-token --armed=false',
        ]);

        // Case 4: Non-stale -> active does NOT send --clear-update-token.
        roomClient.info = activeRoom;
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();
        pushService.syncedLiveActivityCounts.clear();

        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, isEmpty);
        expect(pushService.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1),
        ]);
      },
    );

    test(
      'handleForegroundResume waits for fresh live snapshot after markRoomSnapshotStale before idle cleanup',
      () async {
        final idleRoom = _room([_agent('t1', AgentState.done)]);
        final activeRoom = _room([_agent('t1', AgentState.working)]);
        roomClient.info = idleRoom;
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);

        // Simulate an iOS activity started in the background while the app held an idle snapshot.
        controller.markRoomSnapshotStale();
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.update,
            token: 'cc33dd44',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        pushService.endedLiveActivities.clear();
        pushService.syncedLiveActivityCounts.clear();

        // Resume before fresh RoomInfo arrives -> MUST NOT end the activity against the stale idle snapshot.
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, isEmpty);
        expect(pushService.syncedLiveActivityCounts, isEmpty);

        // Fresh live snapshot arrives active -> syncs active counts without ending.
        roomClient.info = activeRoom;
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, isEmpty);
        expect(pushService.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1),
        ]);

        // Drop back to idle, then repeat resume with a genuinely idle fresh snapshot.
        roomClient.info = idleRoom;
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, [false]);
        pushService.endedLiveActivities.clear();

        controller.markRoomSnapshotStale();
        await controller.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, isEmpty);

        // Fresh live snapshot confirms room is still idle -> cleans up orphaned iOS activity once.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, [false]);
      },
    );

    test(
      'cold launch cleans up orphaned iOS activity once roomController.init delivers idle live snapshot',
      () async {
        await kvStore.write(liveActivityEnabledKvKey, 'true');
        roomClient.info = _room([_agent('t1', AgentState.done)]);

        // load() completes BEFORE roomController.init() has delivered any live snapshot.
        await controller.load();
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.update,
            token: 'dd44ee55',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, isEmpty);

        // Once init() delivers the idle live snapshot, the pending cleanup runs.
        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.endedLiveActivities, [false]);
      },
    );

    test(
      'Android handleForegroundResume runs pending idle cleanup once on fresh idle snapshot without updateToken',
      () async {
        final idleRoom = _room([_agent('t1', AgentState.done)]);
        roomClient.info = idleRoom;
        await roomController.init();

        final androidPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );
        final androidController = LiveActivityController(
          pushService: androidPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          androidController.dispose();
          androidPush.dispose();
        });

        await androidController.load();
        await androidController.setEnabled(true);
        androidPush.endedLiveActivities.clear();

        // Mark snapshot stale before resuming so cleanup waits for a fresh live snapshot.
        androidController.markRoomSnapshotStale();
        await androidController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, isEmpty);

        // Fresh idle snapshot arrives -> calls endLiveActivity(dismissImmediately: false) once.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);

        // Second idle sync does NOT call endLiveActivity again (_pendingIdleCleanup cleared).
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);
      },
    );

    test(
      'Android cold launch runs pending idle cleanup once when load completes before roomController.init',
      () async {
        final androidKv = MemoryKvStore();
        await androidKv.write(liveActivityEnabledKvKey, 'true');
        roomClient.info = _room([_agent('t1', AgentState.done)]);

        final androidPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );
        final androidController = LiveActivityController(
          pushService: androidPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(androidKv),
        );
        addTearDown(() {
          androidController.dispose();
          androidPush.dispose();
        });

        // load() completes before roomController.init() has delivered a live snapshot.
        await androidController.load();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, isEmpty);

        // First fresh idle snapshot triggers pending idle cleanup once.
        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);

        // Subsequent idle refresh does NOT call endLiveActivity again.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);
      },
    );

    test(
      'Android cold launch runs pending idle cleanup once when roomController.init completes before load',
      () async {
        final androidKv = MemoryKvStore();
        await androidKv.write(liveActivityEnabledKvKey, 'true');
        roomClient.info = _room([_agent('t1', AgentState.done)]);

        final androidPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );
        final androidController = LiveActivityController(
          pushService: androidPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(androidKv),
        );
        addTearDown(() {
          androidController.dispose();
          androidPush.dispose();
        });

        await roomController.init();
        await androidController.load();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);

        // Subsequent idle refresh does NOT call endLiveActivity again.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(androidPush.endedLiveActivities, [false]);
      },
    );

    test(
      'serializes concurrent relay sync when update token arrives during foreground clearUpdateToken',
      () async {
        final startedCmds = <String>[];
        final completedCmds = <String>[];
        var inFlightCount = 0;
        var maxConcurrent = 0;
        Completer<void>? clearGate;

        final gatedRelayClient = _relayClient(
          onCmd: (cmd) async {
            inFlightCount += 1;
            if (inFlightCount > maxConcurrent) {
              maxConcurrent = inFlightCount;
            }
            startedCmds.add(cmd);
            try {
              final gate = clearGate;
              if (gate != null && cmd.contains('--clear-update-token')) {
                clearGate = null;
                await gate.future;
              }
              completedCmds.add(cmd);
            } finally {
              inFlightCount -= 1;
            }
          },
        );

        final serialController = LiveActivityController(
          pushService: pushService,
          relayClient: gatedRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(serialController.dispose);

        roomClient.info = _room([_agent('t1', AgentState.done)]);
        await roomController.init();
        await serialController.load();
        await serialController.setEnabled(true);

        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        startedCmds.clear();
        completedCmds.clear();
        maxConcurrent = 0;

        // Hold the foreground-resume clearUpdateToken RPC in flight.
        final gate = Completer<void>();
        clearGate = gate;
        final resumeFuture = serialController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);

        expect(startedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --clear-update-token --armed=false',
        ]);

        // While clearUpdateToken is in flight, an update token arrives.
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.update,
            token: 'ee55ff66',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        // Must NOT start the update RPC concurrently with clearUpdateToken.
        expect(startedCmds, hasLength(1));
        expect(maxConcurrent, 1);

        // Release clearUpdateToken; the queued update RPC runs next in strict order.
        gate.complete();
        await resumeFuture;
        await Future<void>.delayed(Duration.zero);

        expect(maxConcurrent, 1);
        expect(completedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --clear-update-token --armed=false',
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --update-token ee55ff66 --armed=false',
        ]);
      },
    );

    test(
      'handleClearIdentity preserves pref, ends activity, disables native & relay, and same-session re-pair re-arms when default-ON',
      () async {
        for (final platform in ['ios', 'android']) {
          final localKv = MemoryKvStore();
          final localRepo = InMemoryRoomRepository(
            identity: identity,
            paired: true,
          );
          final localRoomClient = FakeRoomClient(
            info: _room([
              _agent('t1', AgentState.working),
              _agent('t2', AgentState.blocked),
            ]),
          );
          final localRoom = RoomController(localRepo, localRoomClient);
          final localPush = FakePushService(
            status: PushStatus(
              status: PushAuthorizationStatus.authorized,
              platform: platform,
              env: 'sandbox',
            ),
          );
          final localCmds = <String>[];
          final localController = LiveActivityController(
            pushService: localPush,
            relayClient: _relayClient(cmds: localCmds),
            roomController: localRoom,
            preferences: KvLiveActivityPreferences(localKv),
          );
          localRoom.setOnUnpair(localController.handleClearIdentity);
          addTearDown(() {
            localController.dispose();
            localRoom.dispose();
            localPush.dispose();
          });

          await localRoom.init();
          await localController.load();
          expect(localController.isEnabled, isTrue);
          expect(localPush.liveActivityEnabledCalls, [true]);
          localCmds.clear();
          localPush.endedLiveActivities.clear();
          localPush.syncedLiveActivityCounts.clear();

          // Unpair ends active Live Activity, disables native, disables old relay,
          // and preserves the user's preference.
          await localRoom.disconnect();
          await Future<void>.delayed(Duration.zero);

          expect(localController.isEnabled, isTrue);
          expect(await localKv.read(liveActivityEnabledKvKey), isNull);
          expect(localPush.endedLiveActivities, [true]);
          expect(localPush.liveActivityEnabledCalls.last, isFalse);
          expect(localCmds, ['push live --enabled=false']);

          // Same-session re-pair automatically re-arms native, registers relay, and syncs counts.
          localRoomClient.info = RoomInfo(
            room: 'room-2',
            self: 'phone',
            nodes: [
              RoomNode(
                name: 'workstation-b',
                status: NodeStatus.online,
                agents: [_agent('t9', AgentState.error)],
              ),
            ],
          );
          await localRoom.connect();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);

          expect(localController.isEnabled, isTrue);
          expect(localPush.liveActivityEnabledCalls, [true, false, true]);
          expect(localCmds, hasLength(2));
          expect(localCmds.first, 'push live --enabled=false');
          expect(
            localCmds.last,
            contains('push live --enabled=true --platform $platform'),
          );
          expect(localPush.syncedLiveActivityCounts, [
            const LiveActivityCounts(error: 1),
          ]);
        }
      },
    );

    test(
      'explicitly-OFF user who unpairs and re-pairs stays OFF and never re-enables native or relay',
      () async {
        final localKv = MemoryKvStore();
        final localRepo = InMemoryRoomRepository(
          identity: identity,
          paired: true,
        );
        final localRoomClient = FakeRoomClient(
          info: _room([_agent('t1', AgentState.working)]),
        );
        final localRoom = RoomController(localRepo, localRoomClient);
        final localPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );
        final localCmds = <String>[];
        final localController = LiveActivityController(
          pushService: localPush,
          relayClient: _relayClient(cmds: localCmds),
          roomController: localRoom,
          preferences: KvLiveActivityPreferences(localKv),
        );
        localRoom.setOnUnpair(localController.handleClearIdentity);
        addTearDown(() {
          localController.dispose();
          localRoom.dispose();
          localPush.dispose();
        });

        await localRoom.init();
        await localController.load();
        await localController.setEnabled(false);
        expect(await localKv.read(liveActivityEnabledKvKey), 'false');

        localPush.liveActivityEnabledCalls.clear();
        localPush.syncedLiveActivityCounts.clear();
        localCmds.clear();

        await localRoom.disconnect();
        await Future<void>.delayed(Duration.zero);
        expect(localController.isEnabled, isFalse);
        expect(await localKv.read(liveActivityEnabledKvKey), 'false');
        expect(localCmds, ['push live --enabled=false']);

        localPush.liveActivityEnabledCalls.clear();
        localCmds.clear();

        // Re-pair into a new room: must stay OFF and never re-arm native or relay.
        localRoomClient.info = RoomInfo(
          room: 'room-2',
          self: 'phone',
          nodes: [
            RoomNode(
              name: 'workstation-b',
              status: NodeStatus.online,
              agents: [_agent('t9', AgentState.blocked)],
            ),
          ],
        );
        await localRoom.connect();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(localController.isEnabled, isFalse);
        expect(await localKv.read(liveActivityEnabledKvKey), 'false');
        expect(localPush.liveActivityEnabledCalls, isEmpty);
        expect(localPush.syncedLiveActivityCounts, isEmpty);
        expect(localCmds, isEmpty);
      },
    );

    test('routes initial and warm deep links once handler attaches', () async {
      pushService.initialDeepLink = tunnInboxDeepLink;
      await controller.load();
      await Future<void>.delayed(Duration.zero);

      final received = <String>[];
      controller.attachDeepLinkHandler(received.add);
      expect(received, [tunnInboxDeepLink]);

      pushService.deepLinkController.add('tunn://inbox');
      await Future<void>.delayed(Duration.zero);
      expect(received, [tunnInboxDeepLink, 'tunn://inbox']);

      expect(isInboxDeepLink('tunn://inbox'), isTrue);
      expect(isInboxDeepLink('TUNN://INBOX'), isTrue);
      expect(isInboxDeepLink('https://tunn.sh'), isFalse);
    });

    test('isPairingDeepLink accepts only the app.tunn.sh pairing link', () {
      expect(isPairingDeepLink('https://app.tunn.sh/#t=abc'), isTrue);
      expect(isPairingDeepLink('https://app.tunn.sh#t=abc'), isTrue);
      expect(isPairingDeepLink('https://app.tunn.sh/app#t=abc'), isFalse);
      expect(isPairingDeepLink('https://app.tunn.sh/other#t=abc'), isFalse);
      expect(isPairingDeepLink('https://tunn.sh/app#t=abc'), isFalse);
      expect(isPairingDeepLink('https://evil.example/#t=abc'), isFalse);
      expect(isPairingDeepLink('tunn://inbox'), isFalse);
    });

    test(
      'concurrent load() calls share one in-flight future and do not clobber setEnabled',
      () async {
        final gatedPush = FakePushService(
          status: const PushStatus(status: PushAuthorizationStatus.authorized),
        );
        final supportGate = Completer<bool>();
        gatedPush.isSupportedGate = supportGate;

        final gatedController = LiveActivityController(
          pushService: gatedPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(() {
          gatedController.dispose();
          gatedPush.dispose();
        });

        await roomController.init();

        final loadA = gatedController.load();
        final loadB = gatedController.load();
        await Future<void>.delayed(Duration.zero);

        expect(gatedPush.isSupportedCalls, 1);

        // User toggles disabled while initial load() is still awaiting native support.
        final toggleFuture = gatedController.setEnabled(false);
        supportGate.complete(true);
        await Future.wait([loadA, loadB, toggleFuture]);

        expect(gatedPush.isSupportedCalls, 1);
        expect(gatedController.isEnabled, isFalse);
        expect(gatedPush.liveActivityEnabledCalls, [false]);
        expect(relayCmds, ['push live --enabled=false']);
      },
    );

    test(
      'handleBackground arms iOS push-to-start once and handleForegroundResume disarms it; Android is untouched',
      () async {
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();

        // Backgrounding sends --armed=true once (second call deduped by sync key).
        await controller.handleBackground();
        await controller.handleBackground();
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=true',
        ]);

        // Foreground resume sends --armed=false.
        relayCmds.clear();
        await controller.handleForegroundResume();
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);

        // Android handleBackground sends no relay command and never emits --armed.
        final androidPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );
        final androidController = LiveActivityController(
          pushService: androidPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          androidController.dispose();
          androidPush.dispose();
        });

        await androidController.load();
        await androidController.setEnabled(true);
        relayCmds.clear();

        await androidController.handleBackground();
        expect(relayCmds, isEmpty);
      },
    );

    test(
      'handleForegroundResume still sends --armed=false when background arm relay call failed',
      () async {
        var failArmedTrue = false;
        final attemptedCmds = <String>[];
        final flakyRelayClient = _relayClient(
          cmds: attemptedCmds,
          onCmd: (cmd) async {
            if (failArmedTrue && cmd.contains('--armed=true')) {
              throw const AppFailure('suspended before reply');
            }
          },
        );
        final flakyController = LiveActivityController(
          pushService: pushService,
          relayClient: flakyRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(flakyController.dispose);

        await roomController.init();
        await flakyController.load();
        await flakyController.setEnabled(true);
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        attemptedCmds.clear();

        // Background arm fails after reaching the relay (e.g. iOS suspends
        // before the SSH reply), leaving _lastRelaySyncKey at ...|false.
        failArmedTrue = true;
        await flakyController.handleBackground();
        expect(attemptedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=true',
        ]);

        // Foreground resume MUST still send --armed=false rather than deduping
        // against the stale ...|false sync key.
        attemptedCmds.clear();
        failArmedTrue = false;
        await flakyController.handleForegroundResume();
        expect(attemptedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);
      },
    );

    test(
      'handleForegroundResume gates local syncLiveActivity until relay disarm completes even when room refresh lands first',
      () async {
        final activeRoom = _room([_agent('t1', AgentState.working)]);
        final gatedPush = FakePushService(
          status: const PushStatus(status: PushAuthorizationStatus.authorized),
        );
        Completer<void>? disarmGate;
        final startedCmds = <String>[];
        final gatedRelayClient = _relayClient(
          cmds: startedCmds,
          onCmd: (cmd) async {
            final gate = disarmGate;
            if (gate != null && cmd.contains('--armed=false')) {
              disarmGate = null;
              await gate.future;
            }
          },
        );
        final gatedController = LiveActivityController(
          pushService: gatedPush,
          relayClient: gatedRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          gatedController.dispose();
          gatedPush.dispose();
        });

        roomClient.info = activeRoom;
        await roomController.init();
        await gatedController.load();
        await gatedController.setEnabled(true);
        gatedPush.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        gatedController.markRoomSnapshotStale();
        await gatedController.handleBackground();
        startedCmds.clear();
        gatedPush.syncedLiveActivityCounts.clear();

        // Hold the resume disarm in flight while roomController.refreshSilently()
        // lands with an active room snapshot.
        final statusGate = Completer<PushStatus>();
        gatedPush.getStatusGate = statusGate;
        final relayDisarmGate = Completer<void>();
        disarmGate = relayDisarmGate;

        final resumeFuture = gatedController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);

        // Room refresh lands while _refreshPlatformStatus() is still awaiting.
        await roomController.refreshSilently();
        await Future<void>.delayed(Duration.zero);
        expect(gatedPush.syncedLiveActivityCounts, isEmpty);

        // Complete status check; relay disarm is now in flight and held.
        statusGate.complete(
          const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'ios',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(startedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);
        expect(gatedPush.syncedLiveActivityCounts, isEmpty);

        // Even another room refresh while the disarm RPC is in flight must not
        // trigger syncLiveActivity before the disarm finishes.
        await roomController.refreshSilently();
        await Future<void>.delayed(Duration.zero);
        expect(gatedPush.syncedLiveActivityCounts, isEmpty);

        // Release disarm -> local syncLiveActivity runs right after.
        relayDisarmGate.complete();
        await resumeFuture;
        await Future<void>.delayed(Duration.zero);
        expect(gatedPush.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1),
        ]);
      },
    );

    test(
      'cold launch serializes initial iOS relay disarm before local syncLiveActivity when load completes before roomController.init',
      () async {
        final coldKv = MemoryKvStore();
        await coldKv.write(liveActivityEnabledKvKey, 'true');
        roomClient.info = _room([
          _agent('t1', AgentState.working),
          _agent('t2', AgentState.blocked),
        ]);

        final coldPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );
        final disarmGate = Completer<void>();
        final startedCmds = <String>[];
        final gatedRelayClient = _relayClient(
          cmds: startedCmds,
          onCmd: (cmd) async {
            if (cmd.contains('--armed=false') && !disarmGate.isCompleted) {
              await disarmGate.future;
            }
          },
        );
        final coldController = LiveActivityController(
          pushService: coldPush,
          relayClient: gatedRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(coldKv),
        );
        addTearDown(() {
          coldController.dispose();
          coldPush.dispose();
        });

        // load() completes before roomController.init() makes _isPaired true.
        await coldController.load();
        coldPush.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(startedCmds, isEmpty);
        expect(coldPush.syncedLiveActivityCounts, isEmpty);

        // roomController.init() finishes pairing and delivers an active snapshot.
        // The initial iOS disarm RPC must start first and gate syncLiveActivity.
        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(startedCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);
        expect(coldPush.syncedLiveActivityCounts, isEmpty);

        // Even another room refresh while the initial disarm is in flight must
        // not call syncLiveActivity before --armed=false finishes.
        await roomController.refreshSilently();
        await Future<void>.delayed(Duration.zero);
        expect(coldPush.syncedLiveActivityCounts, isEmpty);

        // Once disarm completes, local syncLiveActivity runs immediately after.
        disarmGate.complete();
        await Future<void>.delayed(Duration.zero);
        expect(coldPush.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1, blocked: 1),
        ]);
      },
    );

    test(
      'AppResumeCoordinator arms on background and disarms on resume even without AppShell attached',
      () async {
        await roomController.init();
        await controller.load();
        await controller.setEnabled(true);
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        relayCmds.clear();

        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        final coordinator = AppResumeCoordinator(
          roomController: roomController,
          workspaceController: workspace,
          liveActivityController: controller,
          initialState: AppLifecycleState.resumed,
        );
        addTearDown(() {
          coordinator.dispose();
          workspace.dispose();
        });

        // No attachShell() call (AppShell is not attached yet).
        coordinator.handleLifecycleState(AppLifecycleState.paused);
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=true',
        ]);

        relayCmds.clear();
        coordinator.handleLifecycleState(AppLifecycleState.resumed);
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);
      },
    );

    test(
      'setEnabled(true) racing with handleClearIdentity never re-enables native or relay',
      () async {
        final gatedPush = FakePushService(
          status: const PushStatus(status: PushAuthorizationStatus.authorized),
        );
        final gatedController = LiveActivityController(
          pushService: gatedPush,
          relayClient: relayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(() {
          gatedController.dispose();
          gatedPush.dispose();
        });

        await kvStore.write(liveActivityEnabledKvKey, 'false');
        await roomController.init();
        await gatedController.load();
        gatedPush.liveActivityEnabledCalls.clear();
        gatedPush.endedLiveActivities.clear();
        relayCmds.clear();

        // Pause setEnabled(true) inside _refreshPlatformStatus().
        final statusGate = Completer<PushStatus>();
        gatedPush.getStatusGate = statusGate;

        final enableFuture = gatedController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(gatedController.isUpdating, isTrue);

        // Unpair interrupts the in-flight setEnabled(true) while preserving pref.
        await gatedController.handleClearIdentity(identity, repo.relay);
        expect(gatedController.isEnabled, isTrue);
        expect(gatedController.isUpdating, isFalse);

        // Resume the stale getStatus() call from setEnabled(true).
        statusGate.complete(
          const PushStatus(status: PushAuthorizationStatus.authorized),
        );
        await enableFuture;

        expect(gatedController.isEnabled, isTrue);
        expect(gatedController.isUpdating, isFalse);
        // Native must NEVER receive setLiveActivityEnabled(true) or active counts.
        expect(gatedPush.liveActivityEnabledCalls, [false]);
        expect(gatedPush.syncedLiveActivityCounts, isEmpty);
        expect(gatedPush.endedLiveActivities, [true]);
        expect(relayCmds, ['push live --enabled=false']);
      },
    );

    test(
      'setEnabled(false) serializes after in-flight enable RPC and prevents stale _lastRelaySyncKey poisoning',
      () async {
        final events = <String>[];
        var inFlight = 0;
        var maxConcurrent = 0;
        final firstEnableGate = Completer<void>();
        Completer<void>? enableGate = firstEnableGate;
        var failNextEnable = false;

        final serialRelayClient = _relayClient(
          onCmd: (cmd) async {
            final isEnable = cmd.contains('--enabled=true');
            final label = isEnable ? 'enable' : 'disable';
            inFlight += 1;
            if (inFlight > maxConcurrent) maxConcurrent = inFlight;
            events.add('$label:start');
            try {
              if (isEnable && enableGate != null) {
                final gate = enableGate!;
                enableGate = null;
                await gate.future;
              } else if (isEnable && failNextEnable) {
                failNextEnable = false;
                throw StateError('transient relay failure');
              }
            } finally {
              events.add('$label:end');
              inFlight -= 1;
            }
          },
        );
        final serialController = LiveActivityController(
          pushService: pushService,
          relayClient: serialRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(serialController.dispose);

        await kvStore.write(liveActivityEnabledKvKey, 'false');
        await roomController.init();
        await serialController.load();

        final enableFuture = serialController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['enable:start']);
        expect(inFlight, 1);

        final disableFuture = serialController.setEnabled(false);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['enable:start']);
        expect(maxConcurrent, 1);

        firstEnableGate.complete();
        await Future.wait([enableFuture, disableFuture]);

        expect(maxConcurrent, 1);
        expect(events, [
          'enable:start',
          'enable:end',
          'disable:start',
          'disable:end',
        ]);
        expect(serialController.isEnabled, isFalse);
        expect(serialController.isUpdating, isFalse);

        // Fail the first forced re-enable to also verify tail resilience, then
        // trigger a non-forced room refresh sync. If the stale enable above had
        // poisoned _lastRelaySyncKey, the non-forced refresh would skip syncing.
        events.clear();
        failNextEnable = true;
        await serialController.setEnabled(true);
        expect(events, ['enable:start', 'enable:end']);
        expect(serialController.isEnabled, isTrue);

        events.clear();
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(events, ['enable:start', 'enable:end']);
        expect(maxConcurrent, 1);
      },
    );

    test(
      'rapid setEnabled(false) -> setEnabled(true) while disable RPC is in flight keeps maxConcurrent == 1 and finishes enabled',
      () async {
        final events = <String>[];
        var inFlight = 0;
        var maxConcurrent = 0;
        Completer<void>? disableGate;

        final serialRelayClient = _relayClient(
          onCmd: (cmd) async {
            final isEnable = cmd.contains('--enabled=true');
            final label = isEnable ? 'enable' : 'disable';
            inFlight += 1;
            if (inFlight > maxConcurrent) maxConcurrent = inFlight;
            events.add('$label:start');
            try {
              if (!isEnable && disableGate != null) {
                final gate = disableGate!;
                disableGate = null;
                await gate.future;
              }
            } finally {
              events.add('$label:end');
              inFlight -= 1;
            }
          },
        );
        final serialController = LiveActivityController(
          pushService: pushService,
          relayClient: serialRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(serialController.dispose);

        await roomController.init();
        await serialController.load();
        await serialController.setEnabled(true);
        events.clear();

        final gate = Completer<void>();
        disableGate = gate;

        final disableFuture = serialController.setEnabled(false);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['disable:start']);
        expect(inFlight, 1);

        final reEnableFuture = serialController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['disable:start']);
        expect(maxConcurrent, 1);

        gate.complete();
        await Future.wait([disableFuture, reEnableFuture]);

        expect(maxConcurrent, 1);
        expect(events, [
          'disable:start',
          'disable:end',
          'enable:start',
          'enable:end',
        ]);
        expect(serialController.isEnabled, isTrue);
        expect(serialController.isUpdating, isFalse);
      },
    );

    test(
      'rapid setEnabled(false) -> setEnabled(true) while enable RPC is in flight skips superseded disable and finishes enabled',
      () async {
        final events = <String>[];
        var inFlight = 0;
        var maxConcurrent = 0;
        final enableGate = Completer<void>();
        var gatedOnce = false;

        final serialRelayClient = _relayClient(
          onCmd: (cmd) async {
            final isEnable = cmd.contains('--enabled=true');
            final label = isEnable ? 'enable' : 'disable';
            inFlight += 1;
            if (inFlight > maxConcurrent) maxConcurrent = inFlight;
            events.add('$label:start');
            try {
              if (isEnable && !gatedOnce) {
                gatedOnce = true;
                await enableGate.future;
              }
            } finally {
              events.add('$label:end');
              inFlight -= 1;
            }
          },
        );
        final serialController = LiveActivityController(
          pushService: pushService,
          relayClient: serialRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(kvStore),
        );
        addTearDown(serialController.dispose);

        await kvStore.write(liveActivityEnabledKvKey, 'false');
        await roomController.init();
        await serialController.load();

        final enable1 = serialController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['enable:start']);

        final disable = serialController.setEnabled(false);
        final enable2 = serialController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['enable:start']);
        expect(maxConcurrent, 1);

        enableGate.complete();
        await Future.wait([enable1, disable, enable2]);

        expect(maxConcurrent, 1);
        expect(events, [
          'enable:start',
          'enable:end',
          'enable:start',
          'enable:end',
        ]);
        expect(serialController.isEnabled, isTrue);
        expect(serialController.isUpdating, isFalse);
      },
    );

    test(
      'handleClearIdentity strictly orders enabled:false after in-flight enable RPC even when enable throws',
      () async {
        for (final shouldFailEnable in [false, true]) {
          final events = <String>[];
          var inFlight = 0;
          var maxConcurrent = 0;
          final enableGate = Completer<void>();
          var gatedOnce = false;

          final serialRelayClient = _relayClient(
            onCmd: (cmd) async {
              final isEnable = cmd.contains('--enabled=true');
              final label = isEnable ? 'enable' : 'disable';
              inFlight += 1;
              if (inFlight > maxConcurrent) maxConcurrent = inFlight;
              events.add('$label:start');
              try {
                if (isEnable && !gatedOnce) {
                  gatedOnce = true;
                  await enableGate.future;
                }
              } finally {
                events.add('$label:end');
                inFlight -= 1;
              }
            },
          );
          final localKv = MemoryKvStore();
          await localKv.write(liveActivityEnabledKvKey, 'false');
          final serialController = LiveActivityController(
            pushService: pushService,
            relayClient: serialRelayClient,
            roomController: roomController,
            preferences: KvLiveActivityPreferences(localKv),
          );
          addTearDown(serialController.dispose);

          await roomController.init();
          await serialController.load();

          final enableFuture = serialController.setEnabled(true);
          await Future<void>.delayed(Duration.zero);
          expect(events, ['enable:start']);

          final clearFuture = serialController.handleClearIdentity(
            identity,
            repo.relay,
          );
          await Future<void>.delayed(Duration.zero);
          expect(events, ['enable:start']);
          expect(maxConcurrent, 1);

          if (shouldFailEnable) {
            enableGate.completeError(StateError('enable failed'));
          } else {
            enableGate.complete();
          }
          await Future.wait([enableFuture, clearFuture]);

          expect(maxConcurrent, 1);
          expect(events, [
            'enable:start',
            'enable:end',
            'disable:start',
            'disable:end',
          ]);
          expect(serialController.isEnabled, isTrue);
          expect(serialController.isUpdating, isFalse);
        }
      },
    );

    test(
      'handleClearIdentity enqueues push live --enabled=false ahead of a new room enable while endLiveActivity is still pending',
      () async {
        final events = <String>[];
        var inFlight = 0;
        var maxConcurrent = 0;
        final disableGate = Completer<void>();
        final localCleanupGate = Completer<void>();

        final serialRelayClient = _relayClient(
          onCmd: (cmd) async {
            final isDisable = cmd.contains('--enabled=false');
            final label = isDisable ? 'disable' : 'enable';
            inFlight += 1;
            if (inFlight > maxConcurrent) maxConcurrent = inFlight;
            events.add('$label:start');
            try {
              if (isDisable) {
                await disableGate.future;
              }
            } finally {
              events.add('$label:end');
              inFlight -= 1;
            }
          },
        );

        final localKv = MemoryKvStore();
        await localKv.write(liveActivityEnabledKvKey, 'false');
        final localPushService = _GatedEndLiveActivityPushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
          endGate: localCleanupGate,
        );
        addTearDown(localPushService.dispose);

        final serialController = LiveActivityController(
          pushService: localPushService,
          relayClient: serialRelayClient,
          roomController: roomController,
          preferences: KvLiveActivityPreferences(localKv),
        );
        addTearDown(serialController.dispose);

        await roomController.init();
        await serialController.load();

        // Start unpair cleanup; endLiveActivity suspends on localCleanupGate,
        // yet the outgoing room's `enabled=false` RPC must already be
        // enqueued synchronously on `_relayRpcTail`.
        final clearFuture = serialController.handleClearIdentity(
          identity,
          repo.relay,
        );
        await Future<void>.delayed(Duration.zero);
        expect(events, [
          'disable:start',
        ], reason: 'disable RPC must start while endLiveActivity is pending');

        // While local cleanup AND the old disable RPC are still pending, the
        // new room enables Live Activity. Its `enabled=true` RPC must queue
        // strictly behind the old room's `enabled=false`.
        final enableFuture = serialController.setEnabled(true);
        await Future<void>.delayed(Duration.zero);
        expect(events, ['disable:start']);
        expect(maxConcurrent, 1);

        disableGate.complete();
        localCleanupGate.complete();
        await Future.wait([clearFuture, enableFuture]);

        expect(maxConcurrent, 1);
        expect(events, [
          'disable:start',
          'disable:end',
          'enable:start',
          'enable:end',
        ], reason: 'old disable must finish strictly before new enable');
        expect(serialController.isEnabled, isTrue);
        expect(serialController.isUpdating, isFalse);
        expect(localPushService.liveActivityEnabledCalls.last, isTrue);
      },
    );

    test(
      'paired default-ON cold start skips native disable during RoomStatus.loading and arms on ready (iOS & Android)',
      () async {
        for (final platform in ['ios', 'android']) {
          final localRepo = InMemoryRoomRepository(
            identity: identity,
            paired: true,
          );
          final localRoom = RoomController(localRepo, roomClient);
          final localPush = FakePushService(
            status: PushStatus(
              status: PushAuthorizationStatus.authorized,
              platform: platform,
              env: 'sandbox',
            ),
          );
          final localCmds = <String>[];
          final localController = LiveActivityController(
            pushService: localPush,
            relayClient: _relayClient(cmds: localCmds),
            roomController: localRoom,
            preferences: KvLiveActivityPreferences(MemoryKvStore()),
          );
          addTearDown(() {
            localController.dispose();
            localRoom.dispose();
            localPush.dispose();
          });

          expect(localRoom.status, RoomStatus.loading);
          await localController.load();

          // Must NOT call setLiveActivityEnabled(false) while room is still loading.
          expect(localController.isEnabled, isTrue);
          expect(localPush.liveActivityEnabledCalls, isEmpty);
          expect(localPush.syncedLiveActivityCounts, isEmpty);
          expect(localCmds, isEmpty);

          await localRoom.init();
          await Future<void>.delayed(Duration.zero);
          await Future<void>.delayed(Duration.zero);

          expect(localRoom.status, RoomStatus.ready);
          expect(localPush.liveActivityEnabledCalls, [true]);
          expect(localCmds, hasLength(1));
          expect(
            localCmds.single,
            contains('push live --enabled=true --platform $platform'),
          );
          expect(localPush.syncedLiveActivityCounts, [
            const LiveActivityCounts(working: 1, blocked: 1),
          ]);
        }
      },
    );

    test(
      'unpaired default-ON cold start defers native disable during RoomStatus.loading, disables on needsSetup, and arms on pairing',
      () async {
        final unpairedRepo = InMemoryRoomRepository(
          identity: identity,
          paired: false,
        );
        final unpairedRoom = RoomController(unpairedRepo, roomClient);
        final localPush = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );
        final localCmds = <String>[];
        final localController = LiveActivityController(
          pushService: localPush,
          relayClient: _relayClient(cmds: localCmds),
          roomController: unpairedRoom,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          localController.dispose();
          unpairedRoom.dispose();
          localPush.dispose();
        });

        expect(unpairedRoom.status, RoomStatus.loading);
        await localController.load();
        expect(localPush.liveActivityEnabledCalls, isEmpty);
        expect(localCmds, isEmpty);

        await unpairedRoom.init();
        await Future<void>.delayed(Duration.zero);
        expect(unpairedRoom.status, RoomStatus.needsSetup);
        expect(localPush.liveActivityEnabledCalls, [false]);
        expect(localCmds, isEmpty);

        await unpairedRoom.connect();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(unpairedRoom.status, RoomStatus.ready);
        expect(localPush.liveActivityEnabledCalls, [false, true]);
        expect(localCmds, [
          'push live --enabled=true --platform ios --env sandbox --armed=false',
        ]);
        expect(localPush.syncedLiveActivityCounts, [
          const LiveActivityCounts(working: 1, blocked: 1),
        ]);
      },
    );

    test(
      'explicitly-OFF cold start immediately disables native during RoomStatus.loading and stays disabled on ready',
      () async {
        await kvStore.write(liveActivityEnabledKvKey, 'false');
        expect(roomController.status, RoomStatus.loading);

        await controller.load();
        expect(controller.isEnabled, isFalse);
        expect(pushService.liveActivityEnabledCalls, [false]);
        expect(relayCmds, isEmpty);

        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(roomController.status, RoomStatus.ready);
        expect(pushService.liveActivityEnabledCalls, [false]);
        expect(relayCmds, isEmpty);
        expect(pushService.syncedLiveActivityCounts, isEmpty);
      },
    );

    test(
      'needsSetup arriving while setLiveActivityEnabled(true) is in flight still serializes native disable afterwards',
      () async {
        final enableGate = Completer<void>();
        final localPush = _ObservableNativeEnablePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
          setEnabledGate: enableGate,
        );
        final localController = LiveActivityController(
          pushService: localPush,
          relayClient: _relayClient(cmds: relayCmds),
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          localController.dispose();
          localPush.dispose();
        });

        expect(roomController.status, RoomStatus.loading);
        await localController.load();
        expect(localPush.liveActivityEnabledCalls, isEmpty);

        // Room reaches ready and starts an in-flight setLiveActivityEnabled(true).
        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(localPush.liveActivityEnabledCalls, isEmpty);

        // Before the native enable op completes, room transitions to needsSetup.
        await roomController.disconnect();
        expect(roomController.status, RoomStatus.needsSetup);

        enableGate.complete();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(localPush.liveActivityEnabledCalls, [true, false]);
      },
    );

    test(
      'pre-load iOS token event does not sync relay for explicitly-OFF user',
      () async {
        await kvStore.write(liveActivityEnabledKvKey, 'false');
        await roomController.init();
        expect(roomController.status, RoomStatus.ready);

        // Token event arrives before load() finishes reading persisted OFF pref.
        pushService.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(relayCmds, isEmpty);

        await controller.load();
        await Future<void>.delayed(Duration.zero);

        expect(controller.isEnabled, isFalse);
        expect(pushService.liveActivityEnabledCalls, [false]);
        expect(relayCmds, isEmpty);
      },
    );

    test(
      'pre-load iOS token event waits for load(), arms native first, then syncs captured token for default-ON user',
      () async {
        final order = <String>[];
        final localPush = _ObservableNativeEnablePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
          onSetEnabled: (enabled) => order.add('native:$enabled'),
        );
        final localCmds = <String>[];
        final localController = LiveActivityController(
          pushService: localPush,
          relayClient: _relayClient(
            cmds: localCmds,
            onCmd: (_) async => order.add('relay'),
          ),
          roomController: roomController,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(() {
          localController.dispose();
          localPush.dispose();
        });

        await roomController.init();
        expect(roomController.status, RoomStatus.ready);

        // Token event arrives before load() completes.
        localPush.liveActivityTokenController.add(
          const LiveActivityTokenEvent(
            kind: LiveActivityTokenKind.start,
            token: 'aa11bb22',
            env: 'sandbox',
          ),
        );
        await Future<void>.delayed(Duration.zero);
        expect(localCmds, isEmpty);
        expect(localPush.liveActivityEnabledCalls, isEmpty);

        await localController.load();
        await Future<void>.delayed(Duration.zero);

        expect(localPush.liveActivityEnabledCalls, [true]);
        expect(localCmds, [
          'push live --enabled=true --platform ios --env sandbox '
              '--start-token aa11bb22 --armed=false',
        ]);
        expect(order, ['native:true', 'relay']);
      },
    );
  });
}

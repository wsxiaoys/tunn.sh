import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/platform/push_bridge.g.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/data/pigeon_push_service.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/test_doubles.dart';
import 'push_controller_test.dart';

class _MutableRoomClient implements RoomClient {
  _MutableRoomClient(this.room);

  RoomInfo room;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => room;
}

class _GatedPushService extends FakePushService {
  _GatedPushService({super.status});

  int isSupportedCalls = 0;
  Completer<bool>? isSupportedGate;
  Completer<PushStatus>? getStatusGate;

  @override
  Future<bool> isLiveActivitySupported() async {
    isSupportedCalls += 1;
    final gate = isSupportedGate;
    if (gate != null) {
      isSupportedGate = null;
      return gate.future;
    }
    return super.isLiveActivitySupported();
  }

  @override
  Future<PushStatus> getStatus() async {
    final gate = getStatusGate;
    if (gate != null) {
      getStatusGate = null;
      return gate.future;
    }
    return super.getStatus();
  }
}

RoomIdentity _makeIdentity() {
  final generated = const Dartssh2SshKeyService().generateEd25519(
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
            online: true,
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
            online: false,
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
      final room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [
              _agent('t1', AgentState.idle),
              _agent('t2', AgentState.done),
            ],
          ),
        ],
      );

      final counts = LiveActivityCounts.fromRoom(room);
      expect(counts, const LiveActivityCounts(done: 1));
      expect(counts.isActive, isFalse);
    });
  });

  group('NativePushRelayClient.registerLiveActivity', () {
    late RoomIdentity identity;
    const relay = RelayConfig(host: 'tunn.sh', port: 22);

    setUp(() {
      identity = _makeIdentity();
    });

    test('builds push live --enabled=false command', () async {
      final cmds = <String>[];
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              cmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );

      await client.registerLiveActivity(
        identity: identity,
        relay: relay,
        enabled: false,
      );

      expect(cmds, ['push live --enabled=false']);
    });

    test('builds full iOS command with start and update hex tokens', () async {
      final cmds = <String>[];
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              cmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );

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
            '--start-token aabb0011 --update-token ccdd2233',
      ]);
    });

    test('builds clear-update-token flag and omits update-token', () async {
      final cmds = <String>[];
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              cmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );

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
            '--start-token deadbeef --clear-update-token',
      ]);
    });

    test('builds Android command without iOS tokens', () async {
      final cmds = <String>[];
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              cmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );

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
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async => '{"ok":true,"stdout":""}',
      );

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
    late _MutableRoomClient roomClient;
    late RoomController roomController;
    late FakePushService pushService;
    late List<String> relayCmds;
    late NativePushRelayClient relayClient;
    late MemoryKvStore kvStore;
    late LiveActivityController controller;

    setUp(() async {
      identity = _makeIdentity();
      repo = InMemoryRoomRepository(
        identity: identity,
        relay: const RelayConfig(host: 'tunn.sh', port: 22),
        paired: true,
      );
      roomClient = _MutableRoomClient(
        RoomInfo(
          room: 'room-1',
          self: 'phone',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              online: true,
              agents: [
                _agent('t1', AgentState.working),
                _agent('t2', AgentState.blocked),
              ],
            ),
          ],
        ),
      );
      roomController = RoomController(repo, roomClient);
      pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'sandbox',
        ),
        liveActivitySupported: true,
      );
      relayCmds = <String>[];
      relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              relayCmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );
      kvStore = MemoryKvStore();
      controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: kvStore,
      );
    });

    tearDown(() {
      controller.dispose();
      roomController.dispose();
      pushService.dispose();
    });

    test('defaults to disabled and sends no relay command until opted in', () async {
      await roomController.init();
      await controller.load();

      expect(controller.isSupported, isTrue);
      expect(controller.isEnabled, isFalse);
      expect(pushService.liveActivityEnabledCalls, [false]);
      expect(pushService.syncedLiveActivityCounts, isEmpty);
      expect(relayCmds, isEmpty);
    });

    test('opt-in persists, syncs relay & active counts; opt-out ends immediately', () async {
      await roomController.init();
      await controller.load();

      await controller.setEnabled(true);

      expect(controller.isEnabled, isTrue);
      expect(await kvStore.read(liveActivityEnabledKvKey), 'true');
      expect(pushService.liveActivityEnabledCalls.last, isTrue);
      expect(relayCmds, [
        'push live --enabled=true --platform ios --env sandbox',
      ]);
      expect(pushService.syncedLiveActivityCounts, [
        const LiveActivityCounts(working: 1, blocked: 1),
      ]);

      await controller.setEnabled(false);

      expect(controller.isEnabled, isFalse);
      expect(await kvStore.read(liveActivityEnabledKvKey), 'false');
      expect(pushService.endedLiveActivities, [true]);
      expect(pushService.liveActivityEnabledCalls.last, isFalse);
      expect(relayCmds.last, 'push live --enabled=false');
    });

    test('deduplicates unchanged room counts and ends softly on active -> 0', () async {
      await roomController.init();
      await controller.load();
      await controller.setEnabled(true);

      expect(pushService.syncedLiveActivityCounts, hasLength(1));

      // Identical room snapshot should not re-sync native.
      await roomController.refresh();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.syncedLiveActivityCounts, hasLength(1));

      // Changing counts syncs once.
      roomClient.room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.working)],
          ),
        ],
      );
      await roomController.refresh();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.syncedLiveActivityCounts, [
        const LiveActivityCounts(working: 1, blocked: 1),
        const LiveActivityCounts(working: 1),
      ]);

      // Transitioning active -> 0 calls endLiveActivity(dismissImmediately: false).
      roomClient.room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.done)],
          ),
        ],
      );
      await roomController.refresh();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.endedLiveActivities, [false]);
    });

    test('syncs ActivityKit start, update, and clear_update tokens when enabled', () async {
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
        'push live --enabled=true --platform ios --env sandbox --start-token aa11bb22',
      ]);

      pushService.liveActivityTokenController.add(
        const LiveActivityTokenEvent(
          kind: LiveActivityTokenKind.update,
          token: 'cc33dd44',
          env: 'sandbox',
        ),
      );
      await Future<void>.delayed(Duration.zero);

      expect(relayCmds.last,
          'push live --enabled=true --platform ios --env sandbox '
          '--start-token aa11bb22 --update-token cc33dd44');

      pushService.liveActivityTokenController.add(
        const LiveActivityTokenEvent(
          kind: LiveActivityTokenKind.clearUpdate,
          env: 'sandbox',
        ),
      );
      await Future<void>.delayed(Duration.zero);

      expect(relayCmds.last,
          'push live --enabled=true --platform ios --env sandbox '
          '--start-token aa11bb22 --clear-update-token');
    });

    test('handleForegroundResume sends clearUpdateToken on iOS only when updateToken is null', () async {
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

      // 1. iOS with _updateToken == null -> sends --clear-update-token.
      await controller.handleForegroundResume();
      expect(relayCmds, [
        'push live --enabled=true --platform ios --env sandbox '
            '--start-token aa11bb22 --clear-update-token',
      ]);

      // 2. iOS with _updateToken != null -> sends --update-token (no --clear-update-token).
      pushService.liveActivityTokenController.add(
        const LiveActivityTokenEvent(
          kind: LiveActivityTokenKind.update,
          token: 'cc33dd44',
          env: 'sandbox',
        ),
      );
      await Future<void>.delayed(Duration.zero);
      relayCmds.clear();

      await controller.handleForegroundResume();
      expect(relayCmds, [
        'push live --enabled=true --platform ios --env sandbox '
            '--start-token aa11bb22 --update-token cc33dd44',
      ]);

      // 3. Android -> never sends --clear-update-token even with no update token.
      final androidPush = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'android',
          env: 'prod',
        ),
        liveActivitySupported: true,
      );
      final androidController = LiveActivityController(
        pushService: androidPush,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: MemoryKvStore(),
      );
      addTearDown(() {
        androidController.dispose();
        androidPush.dispose();
      });

      await androidController.load();
      await androidController.setEnabled(true);
      relayCmds.clear();

      await androidController.handleForegroundResume();
      expect(relayCmds, [
        'push live --enabled=true --platform android --env prod',
      ]);
    });

    test('handleForegroundResume cleans up orphaned iOS activity when idle with updateToken', () async {
      // Room is already idle (no active agents) before foreground resume.
      roomClient.room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.done)],
          ),
        ],
      );
      await roomController.init();
      await controller.load();
      await controller.setEnabled(true);

      // 1. iOS idle with _updateToken == null -> does NOT call endLiveActivity.
      pushService.endedLiveActivities.clear();
      await controller.handleForegroundResume();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.endedLiveActivities, isEmpty);

      // 2. iOS idle with _updateToken != null (e.g. background push-to-start) ->
      // calls endLiveActivity(dismissImmediately: false) on foreground resume.
      pushService.liveActivityTokenController.add(
        const LiveActivityTokenEvent(
          kind: LiveActivityTokenKind.update,
          token: 'cc33dd44',
          env: 'sandbox',
        ),
      );
      await Future<void>.delayed(Duration.zero);
      pushService.endedLiveActivities.clear();

      await controller.handleForegroundResume();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.endedLiveActivities, [false]);

      // 3. Android idle -> never calls endLiveActivity on foreground resume when not previously active.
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
        kvStore: MemoryKvStore(),
      );
      addTearDown(() {
        androidController.dispose();
        androidPush.dispose();
      });

      await androidController.load();
      await androidController.setEnabled(true);
      androidPush.endedLiveActivities.clear();

      await androidController.handleForegroundResume();
      await Future<void>.delayed(Duration.zero);
      expect(androidPush.endedLiveActivities, isEmpty);
    });

    test('handleForegroundResume waits for fresh live snapshot after markRoomSnapshotStale before idle cleanup', () async {
      final idleRoom = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.done)],
          ),
        ],
      );
      final activeRoom = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.working)],
          ),
        ],
      );
      roomClient.room = idleRoom;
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
      roomClient.room = activeRoom;
      await roomController.refresh();
      await Future<void>.delayed(Duration.zero);
      expect(pushService.endedLiveActivities, isEmpty);
      expect(pushService.syncedLiveActivityCounts, [
        const LiveActivityCounts(working: 1),
      ]);

      // Drop back to idle, then repeat resume with a genuinely idle fresh snapshot.
      roomClient.room = idleRoom;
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
    });

    test('cold launch cleans up orphaned iOS activity once roomController.init delivers idle live snapshot', () async {
      await kvStore.write(liveActivityEnabledKvKey, 'true');
      roomClient.room = RoomInfo(
        room: 'room-1',
        self: 'phone',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            agents: [_agent('t1', AgentState.done)],
          ),
        ],
      );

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
    });

    test('serializes concurrent relay sync when update token arrives during foreground clearUpdateToken', () async {
      final startedCmds = <String>[];
      final completedCmds = <String>[];
      var inFlightCount = 0;
      var maxConcurrent = 0;
      Completer<void>? clearGate;

      final gatedRelayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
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
                return '{"ok":true,"stdout":""}';
              } finally {
                inFlightCount -= 1;
              }
            },
      );

      final serialController = LiveActivityController(
        pushService: pushService,
        relayClient: gatedRelayClient,
        roomController: roomController,
        kvStore: MemoryKvStore(),
      );
      addTearDown(serialController.dispose);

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
            '--start-token aa11bb22 --clear-update-token',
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

      expect(maxConcurrent, 1);
      expect(completedCmds, [
        'push live --enabled=true --platform ios --env sandbox '
            '--start-token aa11bb22 --clear-update-token',
        'push live --enabled=true --platform ios --env sandbox '
            '--start-token aa11bb22 --update-token ee55ff66',
      ]);
    });

    test('handleClearIdentity resets pref, ends activity, and disables on relay', () async {
      await roomController.init();
      await controller.load();
      await controller.setEnabled(true);
      relayCmds.clear();

      await controller.handleClearIdentity(identity, repo.relay);

      expect(controller.isEnabled, isFalse);
      expect(await kvStore.read(liveActivityEnabledKvKey), isNull);
      expect(pushService.endedLiveActivities, [true]);
      expect(pushService.liveActivityEnabledCalls.last, isFalse);
      expect(relayCmds, ['push live --enabled=false']);
    });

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

    test('concurrent load() calls share one in-flight future and do not clobber setEnabled', () async {
      final gatedPush = _GatedPushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'prod',
        ),
      );
      final supportGate = Completer<bool>();
      gatedPush.isSupportedGate = supportGate;

      final gatedController = LiveActivityController(
        pushService: gatedPush,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: kvStore,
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

      // User toggles enabled while initial load() is still awaiting native support.
      final toggleFuture = gatedController.setEnabled(true);
      supportGate.complete(true);
      await Future.wait([loadA, loadB, toggleFuture]);

      expect(gatedPush.isSupportedCalls, 1);
      expect(gatedController.isEnabled, isTrue);
      expect(gatedPush.liveActivityEnabledCalls, [true]);
      expect(relayCmds, ['push live --enabled=true --platform ios --env prod']);
    });

    test('setEnabled(true) racing with handleClearIdentity never re-enables native or relay', () async {
      final gatedPush = _GatedPushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'prod',
        ),
      );
      final gatedController = LiveActivityController(
        pushService: gatedPush,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: kvStore,
      );
      addTearDown(() {
        gatedController.dispose();
        gatedPush.dispose();
      });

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

      // Unpair interrupts the in-flight setEnabled(true).
      await gatedController.handleClearIdentity(identity, repo.relay);
      expect(gatedController.isEnabled, isFalse);
      expect(gatedController.isUpdating, isFalse);

      // Resume the stale getStatus() call from setEnabled(true).
      statusGate.complete(
        const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'prod',
        ),
      );
      await enableFuture;

      expect(gatedController.isEnabled, isFalse);
      expect(gatedController.isUpdating, isFalse);
      // Native must NEVER receive setLiveActivityEnabled(true) or active counts.
      expect(gatedPush.liveActivityEnabledCalls, [false]);
      expect(gatedPush.syncedLiveActivityCounts, isEmpty);
      expect(gatedPush.endedLiveActivities, [true]);
      expect(relayCmds, ['push live --enabled=false']);
    });
  });

  group('PigeonPushService Live Activity bridge', () {
    const suffix = 'live_activity_test';
    final messenger =
        TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
    late PigeonPushService service;
    late List<(String method, List<Object?>? args)> calls;

    String hostChannel(String method) =>
        'dev.flutter.pigeon.tunn_app.TunnPushHostApi.$method.$suffix';

    String flutterChannel(String method) =>
        'dev.flutter.pigeon.tunn_app.TunnPushFlutterApi.$method.$suffix';

    setUp(() {
      calls = <(String, List<Object?>?)>[];
      const methods = <String>[
        'isLiveActivitySupported',
        'setLiveActivityEnabled',
        'syncLiveActivity',
        'endLiveActivity',
        'getInitialDeepLink',
      ];
      for (final method in methods) {
        messenger.setMockMessageHandler(hostChannel(method), (message) async {
          final decoded = message == null
              ? null
              : TunnPushHostApi.pigeonChannelCodec.decodeMessage(message)
                    as List<Object?>?;
          calls.add((method, decoded));
          final Object? reply = switch (method) {
            'isLiveActivitySupported' => true,
            'getInitialDeepLink' => 'tunn://inbox',
            _ => null,
          };
          return TunnPushHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            reply,
          ]);
        });
      }
      service = PigeonPushService(messageChannelSuffix: suffix);
    });

    tearDown(() {
      service.dispose();
      const methods = <String>[
        'isLiveActivitySupported',
        'setLiveActivityEnabled',
        'syncLiveActivity',
        'endLiveActivity',
        'getInitialDeepLink',
      ];
      for (final method in methods) {
        messenger.setMockMessageHandler(hostChannel(method), null);
      }
    });

    test('invokes live activity methods and parses native callbacks', () async {
      expect(await service.isLiveActivitySupported(), isTrue);
      await service.setLiveActivityEnabled(true);
      await service.syncLiveActivity(
        const LiveActivityCounts(working: 2, blocked: 1, error: 0, done: 3),
      );
      await service.endLiveActivity(dismissImmediately: true);
      expect(await service.getInitialDeepLink(), 'tunn://inbox');

      expect(calls.map((c) => c.$1).toList(), [
        'isLiveActivitySupported',
        'setLiveActivityEnabled',
        'syncLiveActivity',
        'endLiveActivity',
        'getInitialDeepLink',
      ]);
      expect(calls[1].$2, [true]);
      expect(calls[2].$2, [
        BridgeLiveActivityCounts(working: 2, blocked: 1, error: 0, done: 3),
      ]);
      expect(calls[3].$2, [true]);

      final tokenFuture = service.onLiveActivityToken.first;
      final deepLinkFuture = service.onDeepLink.first;

      await messenger.handlePlatformMessage(
        flutterChannel('onLiveActivityToken'),
        TunnPushFlutterApi.pigeonChannelCodec.encodeMessage(<Object?>[
          BridgeLiveActivityTokenEvent(
            kind: BridgeLiveActivityTokenKind.start,
            token: 'DEADBEEF',
            env: 'sandbox',
          ),
        ]),
        (_) {},
      );
      await messenger.handlePlatformMessage(
        flutterChannel('onDeepLink'),
        TunnPushFlutterApi.pigeonChannelCodec.encodeMessage(<Object?>[
          'tunn://inbox',
        ]),
        (_) {},
      );

      expect(
        await tokenFuture,
        const LiveActivityTokenEvent(
          kind: LiveActivityTokenKind.start,
          token: 'deadbeef',
          env: 'sandbox',
        ),
      );
      expect(await deepLinkFuture, 'tunn://inbox');
    });
  });
}

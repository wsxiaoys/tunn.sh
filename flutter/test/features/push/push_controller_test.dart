import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/domain/agent_status.dart';
import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/domain/alert_id.dart';
import 'package:conduit/core/platform/push_bridge.g.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/push/data/native_push_relay_client.dart';
import 'package:conduit/features/push/data/pigeon_push_service.dart';
import 'package:conduit/features/push/domain/push_keychain_material.dart';
import 'package:conduit/features/push/domain/push_models.dart';
import 'package:conduit/features/push/domain/push_service.dart';
import 'package:conduit/features/push/presentation/push_controller.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_agents_codec.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:crypto/crypto.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:pinenacl/x25519.dart' as x25519;

import '../../support/test_doubles.dart';

class FakePushService implements PushService {
  FakePushService({
    this.status = const PushStatus(
      status: PushAuthorizationStatus.notDetermined,
      env: 'sandbox',
    ),
    this.permissionResult = const PushPermissionResult(
      granted: true,
      status: PushAuthorizationStatus.authorized,
    ),
    this.initialNotification,
    this.initialDeepLink,
    this.liveActivitySupported = true,
    List<DeliveredPushAlert>? deliveredAlerts,
    List<PushAlertDismissEvent>? dismissedAlerts,
  }) : queuedDeliveredAlerts = List<DeliveredPushAlert>.from(
         deliveredAlerts ?? const <DeliveredPushAlert>[],
       ),
       queuedDismissedAlerts = List<PushAlertDismissEvent>.from(
         dismissedAlerts ?? const <PushAlertDismissEvent>[],
       );

  PushStatus status;
  PushPermissionResult permissionResult;
  PushTapPayload? initialNotification;
  String? initialDeepLink;
  bool liveActivitySupported;
  List<DeliveredPushAlert> queuedDeliveredAlerts;
  List<PushAlertDismissEvent> queuedDismissedAlerts;
  bool syncShouldSucceed = true;
  bool drainDismissedShouldThrow = false;

  final StreamController<PushTokenEvent> tokenController =
      StreamController<PushTokenEvent>.broadcast();
  final StreamController<PushTapPayload> tapController =
      StreamController<PushTapPayload>.broadcast();
  final StreamController<PushAlertDismissEvent> dismissController =
      StreamController<PushAlertDismissEvent>.broadcast();
  final StreamController<LiveActivityTokenEvent> liveActivityTokenController =
      StreamController<LiveActivityTokenEvent>.broadcast();
  final StreamController<String> deepLinkController =
      StreamController<String>.broadcast();

  int requestPermissionCalls = 0;
  int getStatusCalls = 0;
  int getInitialNotificationCalls = 0;
  int getInitialDeepLinkCalls = 0;
  int clearSharedKeychainCalls = 0;
  int clearBadgeCalls = 0;
  int openSettingsCalls = 0;
  int drainDeliveredAlertsCalls = 0;
  int drainDismissedAlertsCalls = 0;
  final List<bool> liveActivityEnabledCalls = [];
  final List<LiveActivityCounts> syncedLiveActivityCounts = [];
  final List<bool> endedLiveActivities = [];
  final List<Map<String, Object?>> keychainSyncs = [];
  final List<Map<String, String?>> clearedDeliveries = [];
  final List<Map<String, Object?>> reconciledDeliveries = [];

  @override
  Stream<PushTokenEvent> get onToken => tokenController.stream;

  @override
  Stream<PushTapPayload> get onNotificationTap => tapController.stream;

  @override
  Stream<PushAlertDismissEvent> get onAlertDismiss => dismissController.stream;

  @override
  Stream<LiveActivityTokenEvent> get onLiveActivityToken =>
      liveActivityTokenController.stream;

  @override
  Stream<String> get onDeepLink => deepLinkController.stream;

  @override
  Future<PushPermissionResult> requestPermission() async {
    requestPermissionCalls += 1;
    status = PushStatus(
      status: permissionResult.status,
      env: status.env,
      token: status.token,
    );
    return permissionResult;
  }

  @override
  Future<PushStatus> getStatus() async {
    getStatusCalls += 1;
    return status;
  }

  @override
  Future<PushTapPayload?> getInitialNotification() async {
    getInitialNotificationCalls += 1;
    final pending = initialNotification;
    initialNotification = null;
    return pending;
  }

  @override
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
  }) async {
    keychainSyncs.add({
      'x25519_priv': x25519PrivHex,
      'room_id': roomId,
      'nodes': Map<String, String>.from(nodes),
    });
    return syncShouldSucceed;
  }

  @override
  Future<bool> clearSharedPushKeychain() async {
    clearSharedKeychainCalls += 1;
    return true;
  }

  @override
  Future<void> clearDeliveredNotifications({String? node, String? tab}) async {
    clearedDeliveries.add({'node': node, 'tab': tab});
  }

  @override
  Future<void> clearBadge() async {
    clearBadgeCalls += 1;
  }

  @override
  Future<bool> openSystemSettings() async {
    openSettingsCalls += 1;
    return true;
  }

  @override
  Future<List<DeliveredPushAlert>> drainDeliveredAlerts() async {
    drainDeliveredAlertsCalls += 1;
    final out = List<DeliveredPushAlert>.from(queuedDeliveredAlerts);
    queuedDeliveredAlerts.clear();
    return out;
  }

  @override
  Future<List<PushAlertDismissEvent>> drainDismissedAlerts() async {
    drainDismissedAlertsCalls += 1;
    if (drainDismissedShouldThrow) {
      throw StateError('drainDismissed failed');
    }
    final out = List<PushAlertDismissEvent>.from(queuedDismissedAlerts);
    queuedDismissedAlerts.clear();
    return out;
  }

  @override
  Future<void> reconcileDeliveredNotifications({
    required String roomId,
    required Set<String> onlineNodes,
    required Set<String> activeAlertIds,
  }) async {
    reconciledDeliveries.add({
      'room': roomId,
      'online_nodes': Set<String>.from(onlineNodes),
      'active_alert_ids': Set<String>.from(activeAlertIds),
    });
  }

  @override
  Future<bool> isLiveActivitySupported() async => liveActivitySupported;

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async {
    liveActivityEnabledCalls.add(enabled);
  }

  @override
  Future<void> syncLiveActivity(LiveActivityCounts counts) async {
    syncedLiveActivityCounts.add(counts);
  }

  @override
  Future<void> endLiveActivity({bool dismissImmediately = false}) async {
    endedLiveActivities.add(dismissImmediately);
  }

  @override
  Future<String?> getInitialDeepLink() async {
    getInitialDeepLinkCalls += 1;
    final pending = initialDeepLink;
    initialDeepLink = null;
    return pending;
  }

  @override
  void dispose() {
    unawaited(tokenController.close());
    unawaited(tapController.close());
    unawaited(dismissController.close());
    unawaited(liveActivityTokenController.close());
    unawaited(deepLinkController.close());
  }
}

class _StaticRoomClient implements RoomClient {
  _StaticRoomClient(this.room);

  RoomInfo room;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => room;
}

String _sampleEd25519HostKey(List<int> pub32) {
  final wire = BytesBuilder()
    ..add([0, 0, 0, 11])
    ..add(ascii.encode('ssh-ed25519'))
    ..add([0, 0, 0, 32])
    ..add(pub32);
  return 'ssh-ed25519 ${base64Encode(wire.toBytes())}';
}

RoomIdentity _realEd25519Identity() {
  final generated = const Dartssh2SshKeyService().generateEd25519(
    comment: 'tunn-ios',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

void main() {
  group('PushController & NativePushRelayClient', () {
    test(
      'onToken while paired sends push register argv with no preceding enable step',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              online: true,
              hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0xab)),
            ),
          ],
        );
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );
        final execCalls = <Map<String, String>>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add({
                  'relay': relay,
                  'user': user,
                  'keyPem': keyPem,
                  'relayHostKey': relayHostKey,
                  'cmd': cmd,
                });
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        pushService.tokenController.add(
          const PushTokenEvent(token: 'deadbeef01234567', env: 'sandbox'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(execCalls, hasLength(1));
        expect(
          execCalls.single['cmd'],
          'push register --platform ios --env sandbox --token deadbeef01234567',
        );
        expect(execCalls.single['relay'], 'tunn.sh:22');
        expect(execCalls.single['user'], 'tunn.sh');
        expect(execCalls.single['keyPem'], identity.privateKeyPem);
      },
    );

    test(
      'clearIdentity runs push unregister and clearSharedPushKeychain immediately',
      () async {
        final secureStorage = InMemorySecureStorage();
        final kvStore = MemoryKvStore();
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushService = FakePushService();
        late final PushController pushController;
        final repository = SecureRoomRepository(
          secureStorage,
          kvStore,
          const Dartssh2SshKeyService(),
          onClearIdentity: (identity, relay) =>
              pushController.handleClearIdentity(identity, relay),
        );
        final roomController = RoomController(
          repository,
          _StaticRoomClient(
            const RoomInfo(room: 'room-1', self: 'ios', nodes: []),
          ),
        );
        pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        await repository.createIdentity();
        await repository.saveRelay(const RelayConfig(host: 'tunn.sh', port: 22));
        await repository.savePaired(true);

        await repository.clearIdentity();

        expect(pushService.clearSharedKeychainCalls, 1);
        expect(execCalls, ['push unregister']);
        expect(await repository.loadIdentity(), isNull);
        expect(await repository.loadPaired(), isFalse);
      },
    );

    test(
      'denied authorization calls no push register and exposes showDeniedHint',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final roomController = RoomController(
          repo,
          _StaticRoomClient(
            const RoomInfo(room: 'room-1', self: 'ios', nodes: []),
          ),
        );
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.denied,
            env: 'prod',
            token: 'aabbccdd',
          ),
        );
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Even if a stray token event fires while denied, never register.
        pushService.tokenController.add(
          const PushTokenEvent(token: 'aabbccdd', env: 'prod'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(pushService.requestPermissionCalls, 0);
        expect(execCalls, isEmpty);
        expect(pushController.showDeniedHint, isTrue);

        pushController.dismissDeniedHint();
        expect(pushController.showDeniedHint, isFalse);
      },
    );

    test(
      'never prompts before pairing; prompts once when pairing completes',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: false,
        );
        final roomController = RoomController(
          repo,
          _StaticRoomClient(
            const RoomInfo(room: 'room-1', self: 'ios', nodes: []),
          ),
        );
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.notDetermined,
            env: 'prod',
          ),
          permissionResult: const PushPermissionResult(
            granted: true,
            status: PushAuthorizationStatus.authorized,
          ),
        );
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async => '{"ok":true,"stdout":""}',
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Unpaired cold launch: never prompt.
        expect(roomController.status, RoomStatus.needsSetup);
        expect(pushService.requestPermissionCalls, 0);

        // Pairing completes -> connect() transitions to ready -> asks once.
        await roomController.connect();
        await Future<void>.delayed(Duration.zero);

        expect(roomController.status, RoomStatus.ready);
        expect(pushService.requestPermissionCalls, 1);
      },
    );

    test(
      'syncSharedPushKeychain derives unclamped SHA512(seed)[0:32] and node host keys',
      () async {
        final identity = _realEd25519Identity();
        final seed = identitySeed32(identity)!;
        final expectedX25519Hex = bytesToLowerHexForTest(
          Uint8List.fromList(sha512.convert(seed).bytes.sublist(0, 32)),
        );
        final hostPub = List<int>.generate(32, (i) => i + 1);
        final expectedHostHex = bytesToLowerHexForTest(
          Uint8List.fromList(hostPub),
        );

        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = RoomInfo(
          room: 'hazy-gecko-59',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              online: true,
              hostKey: _sampleEd25519HostKey(hostPub),
            ),
          ],
        );
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'prod',
          ),
        );
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async => '{"ok":true,"stdout":""}',
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(pushService.keychainSyncs, hasLength(1));
        expect(pushService.keychainSyncs.single['x25519_priv'], expectedX25519Hex);
        expect(pushService.keychainSyncs.single['room_id'], 'hazy-gecko-59');
        expect(pushService.keychainSyncs.single['nodes'], {
          'gpu': expectedHostHex,
        });
      },
    );

    test(
      'registration failure is logged and retried on next room event',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = const RoomInfo(room: 'room-1', self: 'ios', nodes: []);
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'prod',
            token: 'cafe0123',
          ),
        );
        var attempts = 0;
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                attempts += 1;
                if (attempts == 1) {
                  return '{"ok":false,"error":"temporary relay error"}';
                }
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 1);

        // Next room update retries automatically.
        roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 2);

        // Once succeeded, subsequent unchanged room updates do not re-register.
        roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 2);
      },
    );

    test(
      'initial denial followed by Settings re-enable re-requests APNs registration on foreground resume',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = const RoomInfo(room: 'room-1', self: 'ios', nodes: []);
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.notDetermined,
            env: 'sandbox',
          ),
          permissionResult: const PushPermissionResult(
            granted: false,
            status: PushAuthorizationStatus.denied,
          ),
        );
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(pushService.requestPermissionCalls, 1);
        expect(pushController.authorizationStatus, PushAuthorizationStatus.denied);
        expect(execCalls, isEmpty);

        // User enables notifications in iOS Settings and returns to the app:
        // status is now authorized, but APNs has not delivered a token yet.
        pushService.status = const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'sandbox',
          token: null,
        );
        pushService.permissionResult = const PushPermissionResult(
          granted: true,
          status: PushAuthorizationStatus.authorized,
        );

        await pushController.handleForegroundResume();

        expect(pushService.requestPermissionCalls, 2);

        // Native requestPermission() triggers registerForRemoteNotifications()
        // which delivers the APNs token via onToken.
        pushService.tokenController.add(
          const PushTokenEvent(token: 'feedface12345678', env: 'sandbox'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(execCalls, [
          'push register --platform ios --env sandbox --token feedface12345678',
        ]);
      },
    );

    test(
      'reconciles delivered notifications for verified online nodes, deduplicates digest, and defers foreground resume reconciliation until fresh room arrives',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        const sinceBlk = '2026-12-06T12:00:00Z';
        const sinceErr = '2026-12-06T12:01:00Z';
        final roomClient = _StaticRoomClient(
          RoomInfo(
            room: 'room-reconcile',
            self: 'ios',
            nodes: [
              RoomNode(
                name: 'node-online',
                online: true,
                hasVerifiedAgentsSnapshot: true,
                hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0x11)),
                agents: const [
                  RoomAgent(
                    tab: 'tab-blk',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      kind: AgentBlockedKind.permission,
                      since: sinceBlk,
                    ),
                  ),
                  RoomAgent(
                    tab: 'tab-err',
                    status: AgentStatus(
                      state: AgentState.error,
                      since: sinceErr,
                    ),
                  ),
                  RoomAgent(
                    tab: 'tab-work',
                    status: AgentStatus(
                      state: AgentState.working,
                      since: '2026-12-06T12:02:00Z',
                    ),
                  ),
                  RoomAgent(
                    tab: 'tab-done',
                    status: AgentStatus(
                      state: AgentState.done,
                      since: '2026-12-06T12:03:00Z',
                    ),
                  ),
                  RoomAgent(
                    tab: 'tab-nosince',
                    status: AgentStatus(state: AgentState.blocked),
                  ),
                ],
              ),
              RoomNode(
                name: 'node-offline',
                online: false,
                hasVerifiedAgentsSnapshot: true,
                hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0x22)),
                agents: const [
                  RoomAgent(
                    tab: 'tab-off',
                    status: AgentStatus(
                      state: AgentState.blocked,
                      since: '2026-12-06T12:00:00Z',
                    ),
                  ),
                ],
              ),
            ],
          ),
        );
        final roomController = RoomController(repo, roomClient);
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'aabbccdd',
          ),
        );
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async => '{"ok":true,"stdout":""}',
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        final wantBlkId = computeAlertEnvelopeId(
          roomId: 'room-reconcile',
          nodeName: 'node-online',
          tab: 'tab-blk',
          state: 'blocked',
          since: sinceBlk,
        );
        final wantErrId = computeAlertEnvelopeId(
          roomId: 'room-reconcile',
          nodeName: 'node-online',
          tab: 'tab-err',
          state: 'error',
          since: sinceErr,
        );

        expect(pushService.reconciledDeliveries, hasLength(1));
        expect(pushService.reconciledDeliveries.single['room'], 'room-reconcile');
        expect(
          pushService.reconciledDeliveries.single['online_nodes'],
          {'node-online'},
        );
        expect(
          pushService.reconciledDeliveries.single['active_alert_ids'],
          {wantBlkId, wantErrId},
        );

        // Identical refresh does not re-invoke reconcileDeliveredNotifications.
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.reconciledDeliveries, hasLength(1));

        // Foreground resume resets the digest WITHOUT eagerly reconciling the
        // stale pre-background RoomInfo snapshot.
        await pushController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.reconciledDeliveries, hasLength(1));

        // Once the fresh room arrives via refreshSilently()/refresh(), reconciliation runs.
        await roomController.refreshSilently();
        await Future<void>.delayed(Duration.zero);
        expect(pushService.reconciledDeliveries, hasLength(2));

        // Forwarding onAlertDismiss & drainDismissedAlerts error resilience.
        final received = <PushAlertDismissEvent>[];
        final sub = pushController.onAlertDismiss.listen(received.add);
        addTearDown(sub.cancel);
        final ev = PushAlertDismissEvent(
          id: wantBlkId,
          room: 'room-reconcile',
          node: 'node-online',
        );
        pushService.dismissController.add(ev);
        await Future<void>.delayed(Duration.zero);
        expect(received, [ev]);

        pushService.drainDismissedShouldThrow = true;
        expect(await pushController.drainDismissedAlerts(), isEmpty);
      },
    );

    test(
      'excludes online nodes with absent or unverified agentsBlob from reconcileDeliveredNotifications',
      () async {
        final identity = _realEd25519Identity();
        final recipSeed = identitySeed32(identity)!;
        final recipPriv = x25519.PrivateKey.fromSeed(recipSeed);

        final hostSeedVerified = Uint8List.fromList(
          List<int>.generate(32, (i) => i + 1),
        );
        final hostSigningVerified = ed.SigningKey.fromSeed(hostSeedVerified);
        final hostPubVerified = Uint8List.fromList(
          hostSigningVerified.verifyKey.asTypedList,
        );
        final hostKeyVerified = _sampleEd25519HostKey(hostPubVerified);

        // Seal a genuinely valid empty-agents blob for node-verified.
        final dek = Uint8List.fromList(List<int>.generate(32, (i) => i + 40));
        final sealedDek = x25519.SealedBox(recipPriv.publicKey).encrypt(dek);
        final encrypted = x25519.SecretBox(dek).encrypt(
          Uint8List.fromList(utf8.encode('{"agents":[]}')),
        );
        final ct = base64Encode(encrypted.asTypedList);
        final sig = base64Encode(
          hostSigningVerified
              .sign(Uint8List.fromList(utf8.encode('room-verify:$ct')))
              .signature
              .asTypedList,
        );
        final validBlob = RoomAgentsBlob(
          ct: ct,
          sig: sig,
          keys: {identity.fingerprintSha256: base64Encode(sealedDek)},
        );
        final tamperedBlob = RoomAgentsBlob(
          ct: ct,
          sig: base64Encode(Uint8List(64)),
          keys: {identity.fingerprintSha256: base64Encode(sealedDek)},
        );

        final rawRoom = RoomInfo(
          room: 'room-verify',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'node-no-blob',
              online: true,
              hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0x33)),
            ),
            RoomNode(
              name: 'node-tampered-blob',
              online: true,
              hostKey: hostKeyVerified,
              agentsBlob: tamperedBlob,
            ),
            RoomNode(
              name: 'node-verified-empty',
              online: true,
              hostKey: hostKeyVerified,
              agentsBlob: validBlob,
            ),
          ],
        );
        final decodedRoom = rawRoom.withDecodedAgents(identity);
        expect(
          decodedRoom.nodes
              .firstWhere((n) => n.name == 'node-no-blob')
              .hasVerifiedAgentsSnapshot,
          isFalse,
        );
        expect(
          decodedRoom.nodes
              .firstWhere((n) => n.name == 'node-tampered-blob')
              .hasVerifiedAgentsSnapshot,
          isFalse,
        );
        expect(
          decodedRoom.nodes
              .firstWhere((n) => n.name == 'node-verified-empty')
              .hasVerifiedAgentsSnapshot,
          isTrue,
        );

        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final roomController = RoomController(
          repo,
          _StaticRoomClient(rawRoom),
        );
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'aabbccdd',
          ),
        );
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async => '{"ok":true,"stdout":""}',
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(pushService.reconciledDeliveries, hasLength(1));
        expect(
          pushService.reconciledDeliveries.single['online_nodes'],
          {'node-verified-empty'},
        );
        expect(
          pushService.reconciledDeliveries.single['active_alert_ids'],
          isEmpty,
        );
      },
    );

    test('PigeonPushService wire contract for dismiss and reconcile', () async {
      TestWidgetsFlutterBinding.ensureInitialized();
      const suffix = 'push_test_dismiss';
      final messenger =
          TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger;
      final recordedCalls = <(String method, List<Object?>? args)>[];

      String hostChannel(String method) =>
          'dev.flutter.pigeon.conduit.TunnPushHostApi.$method.$suffix';
      String flutterChannel(String method) =>
          'dev.flutter.pigeon.conduit.TunnPushFlutterApi.$method.$suffix';

      messenger.setMockMessageHandler(
        hostChannel('drainDismissedAlerts'),
        (message) async {
          recordedCalls.add(('drainDismissedAlerts', null));
          return TunnPushHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            <Object?>[
              BridgePushAlertDismissEvent(
                id: 'id-1',
                room: 'room-1',
                node: 'workstation-a',
                dismissedAt: '2026-12-06T12:00:00Z',
              ),
              BridgePushAlertDismissEvent(
                id: '',
                room: '',
                node: '',
                dismissedAt: '',
              ), // empty entry ignored
            ],
          ]);
        },
      );
      messenger.setMockMessageHandler(
        hostChannel('reconcileDeliveredNotifications'),
        (message) async {
          final decoded = TunnPushHostApi.pigeonChannelCodec.decodeMessage(
            message,
          ) as List<Object?>?;
          recordedCalls.add(('reconcileDeliveredNotifications', decoded));
          return TunnPushHostApi.pigeonChannelCodec.encodeMessage(<Object?>[
            null,
          ]);
        },
      );
      addTearDown(() {
        messenger.setMockMessageHandler(
          hostChannel('drainDismissedAlerts'),
          null,
        );
        messenger.setMockMessageHandler(
          hostChannel('reconcileDeliveredNotifications'),
          null,
        );
      });

      final service = PigeonPushService(messageChannelSuffix: suffix);
      addTearDown(service.dispose);

      // 1a. onAlertDismiss returns false when no Dart listener is attached
      //     (so native keeps the record in PushDismissedQueueStore).
      final encoded = TunnPushFlutterApi.pigeonChannelCodec.encodeMessage(
        <Object?>[
          BridgePushAlertDismissEvent(
            id: 'id-live',
            room: 'room-1',
            node: 'workstation-a',
            dismissedAt: '2026-12-06T12:05:00Z',
          ),
        ],
      );
      ByteData? unsubscribedReply;
      await messenger.handlePlatformMessage(
        flutterChannel('onAlertDismiss'),
        encoded,
        (reply) {
          unsubscribedReply = reply;
        },
      );
      expect(
        TunnPushFlutterApi.pigeonChannelCodec.decodeMessage(unsubscribedReply!),
        [false],
      );

      // 1b. Native -> Dart onAlertDismiss event returns true when listened.
      final liveEvents = <PushAlertDismissEvent>[];
      final sub = service.onAlertDismiss.listen(liveEvents.add);
      addTearDown(sub.cancel);
      ByteData? subscribedReply;
      await messenger.handlePlatformMessage(
        flutterChannel('onAlertDismiss'),
        encoded,
        (reply) {
          subscribedReply = reply;
        },
      );
      await Future<void>.delayed(Duration.zero);
      expect(
        TunnPushFlutterApi.pigeonChannelCodec.decodeMessage(subscribedReply!),
        [true],
      );
      expect(liveEvents, [
        PushAlertDismissEvent(
          id: 'id-live',
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: DateTime.utc(2026, 12, 6, 12, 5),
        ),
      ]);

      // 2. drainDismissedAlerts parses valid records and drops empty ones.
      final drained = await service.drainDismissedAlerts();
      expect(drained, [
        PushAlertDismissEvent(
          id: 'id-1',
          room: 'room-1',
          node: 'workstation-a',
          dismissedAt: DateTime.utc(2026, 12, 6, 12),
        ),
      ]);

      // 3. reconcileDeliveredNotifications skips empty room/nodes and sorts valid args.
      await service.reconcileDeliveredNotifications(
        roomId: '',
        onlineNodes: const {'n1'},
        activeAlertIds: const {},
      );
      await service.reconcileDeliveredNotifications(
        roomId: 'room-1',
        onlineNodes: const {},
        activeAlertIds: const {},
      );
      await service.reconcileDeliveredNotifications(
        roomId: 'room-1',
        onlineNodes: const {'node-b', 'node-a'},
        activeAlertIds: const {'id-z', 'id-a'},
      );
      final reconcileCalls = recordedCalls
          .where((c) => c.$1 == 'reconcileDeliveredNotifications')
          .toList();
      expect(reconcileCalls, hasLength(1));
      expect(reconcileCalls.single.$2, [
        'room-1',
        ['node-a', 'node-b'],
        ['id-a', 'id-z'],
      ]);
    });

    test(
      'registers Android FCM token preserving case, colons, hyphens, and underscores',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = const RoomInfo(
          room: 'room-1',
          self: 'android',
          nodes: [],
        );
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
            env: 'prod',
          ),
        );
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        const fcmToken = 'cX9_aB-12:APA91bF0_XyZ-9876543210_MixedCase';
        pushService.tokenController.add(
          const PushTokenEvent(
            token: fcmToken,
            env: 'prod',
            platform: 'android',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(execCalls, [
          'push register --platform android --env prod --token $fcmToken',
        ]);
      },
    );

    test(
      'registers Android cached token reported by getStatus and re-registers when platform changes',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = const RoomInfo(
          room: 'room-1',
          self: 'android',
          nodes: [],
        );
        final roomController = RoomController(repo, _StaticRoomClient(room));
        const sharedHexToken = 'deadbeef01234567';
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
            env: 'prod',
            token: sharedHexToken,
          ),
        );
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(execCalls, [
          'push register --platform android --env prod --token $sharedHexToken',
        ]);

        // Same token & env but different platform must not be deduplicated.
        pushService.tokenController.add(
          const PushTokenEvent(
            token: sharedHexToken,
            env: 'prod',
            platform: 'ios',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(execCalls, [
          'push register --platform android --env prod --token $sharedHexToken',
          'push register --platform ios --env prod --token $sharedHexToken',
        ]);
      },
    );

    test(
      'unknown authorization (e.g. unconfigured Firebase) is a silent no-op without prompting, registering, or showing denied hint',
      () async {
        final identity = _realEd25519Identity();
        final repo = InMemoryRoomRepository(
          identity: identity,
          relay: const RelayConfig(host: 'tunn.sh', port: 22),
          paired: true,
        );
        final room = const RoomInfo(
          room: 'room-1',
          self: 'android',
          nodes: [],
        );
        final roomController = RoomController(repo, _StaticRoomClient(room));
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.unknown,
            platform: 'android',
            env: 'prod',
          ),
        );
        final execCalls = <String>[];
        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String user,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                execCalls.add(cmd);
                return '{"ok":true,"stdout":""}';
              },
        );
        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Room ticks and foreground resumes stay silent no-ops.
        roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        await pushController.handleForegroundResume();

        expect(pushController.authorizationStatus, PushAuthorizationStatus.unknown);
        expect(pushController.showDeniedHint, isFalse);
        expect(pushService.requestPermissionCalls, 0);
        expect(execCalls, isEmpty);
      },
    );
  });

  group('PigeonPushService model normalization', () {
    test('mapPushStatus defaults empty platform/env and preserves android', () {
      final emptyPlatform = PigeonPushService.mapPushStatus(
        BridgePushStatus(
          status: BridgePushAuthorizationStatus.authorized,
          platform: '',
          env: '',
          token: 'deadbeef',
        ),
      );
      expect(emptyPlatform.platform, 'ios');
      expect(emptyPlatform.env, 'prod');
      expect(emptyPlatform.token, 'deadbeef');

      final android = PigeonPushService.mapPushStatus(
        BridgePushStatus(
          status: BridgePushAuthorizationStatus.authorized,
          platform: 'android',
          env: 'prod',
          token: 'dE1_fG-2:APA91bXYZ',
        ),
      );
      expect(android.status, PushAuthorizationStatus.authorized);
      expect(android.platform, 'android');
      expect(android.env, 'prod');
      expect(android.token, 'dE1_fG-2:APA91bXYZ');

      final emptyToken = PigeonPushService.mapPushStatus(
        BridgePushStatus(
          status: BridgePushAuthorizationStatus.unknown,
          platform: 'ios',
          env: 'sandbox',
          token: '',
        ),
      );
      expect(emptyToken.status, PushAuthorizationStatus.unknown);
      expect(emptyToken.token, isNull);
    });

    test(
      'mapPushTokenEvent defaults empty platform/env, preserves android, and includes platform in equality',
      () {
        final emptyPlatform = PigeonPushService.mapPushTokenEvent(
          BridgePushTokenEvent(
            token: 'deadbeef',
            env: '',
            platform: '',
          ),
        );
        expect(emptyPlatform, isNotNull);
        expect(emptyPlatform!.platform, 'ios');
        expect(emptyPlatform.env, 'prod');
        expect(emptyPlatform.token, 'deadbeef');

        final emptyToken = PigeonPushService.mapPushTokenEvent(
          BridgePushTokenEvent(token: '', env: 'prod', platform: 'ios'),
        );
        expect(emptyToken, isNull);

        final android = PigeonPushService.mapPushTokenEvent(
          BridgePushTokenEvent(
            token: 'cX9_aB-12:APA91bMixed',
            env: 'prod',
            platform: 'android',
          ),
        );
        expect(android, isNotNull);
        expect(android!.platform, 'android');
        expect(android.token, 'cX9_aB-12:APA91bMixed');

        const iosEvent = PushTokenEvent(
          token: 'deadbeef',
          env: 'prod',
          platform: 'ios',
        );
        const androidEvent = PushTokenEvent(
          token: 'deadbeef',
          env: 'prod',
          platform: 'android',
        );
        const androidEventCopy = PushTokenEvent(
          token: 'deadbeef',
          env: 'prod',
          platform: 'android',
        );
        expect(iosEvent, isNot(equals(androidEvent)));
        expect(androidEvent, equals(androidEventCopy));
        expect(androidEvent.hashCode, equals(androidEventCopy.hashCode));
      },
    );
  });

  group('NativePushRelayClient validation', () {
    const relay = RelayConfig(host: 'tunn.sh', port: 22);

    test('builds Android push register command and preserves FCM token case', () async {
      final identity = _realEd25519Identity();
      final execCmds = <String>[];
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              execCmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );

      const fcmToken = 'fCm_Token-01:APA91bAbCdEfGhIjKlMnOpQrStUvWxYz_09-';
      await client.registerToken(
        relay: relay,
        identity: identity,
        platform: 'android',
        env: 'prod',
        token: fcmToken,
      );

      expect(execCmds, [
        'push register --platform android --env prod --token $fcmToken',
      ]);

      // Max length 512 is accepted.
      final maxToken = 'A' * 512;
      await client.registerToken(
        relay: relay,
        identity: identity,
        platform: 'android',
        env: 'prod',
        token: maxToken,
      );
      expect(execCmds.last, 'push register --platform android --env prod --token $maxToken');
    });

    test('rejects invalid Android tokens, unsupported platforms, and invalid env', () async {
      final identity = _realEd25519Identity();
      var invokeCount = 0;
      final client = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              invokeCount += 1;
              return '{"ok":true,"stdout":""}';
            },
      );

      final invalidAndroidTokens = [
        '',
        '   ',
        'token with space',
        'token\twith\ttab',
        'token\nwith\nnewline',
        'bad!char@token',
        'a' * 513,
      ];
      for (final badToken in invalidAndroidTokens) {
        await expectLater(
          client.registerToken(
            relay: relay,
            identity: identity,
            platform: 'android',
            env: 'prod',
            token: badToken,
          ),
          throwsA(isA<AppFailure>()),
          reason: 'Expected Android token "$badToken" to be rejected',
        );
      }

      for (final badPlatform in ['', '   ', 'macos', 'web', 'ANDROID']) {
        await expectLater(
          client.registerToken(
            relay: relay,
            identity: identity,
            platform: badPlatform,
            env: 'prod',
            token: 'deadbeef',
          ),
          throwsA(isA<AppFailure>()),
          reason: 'Expected platform "$badPlatform" to be rejected',
        );
      }

      await expectLater(
        client.registerToken(
          relay: relay,
          identity: identity,
          platform: 'android',
          env: 'staging',
          token: 'valid_Token:123',
        ),
        throwsA(isA<AppFailure>()),
      );

      await expectLater(
        client.registerToken(
          relay: relay,
          identity: identity,
          platform: 'ios',
          env: 'prod',
          token: 'not-hex-token:123',
        ),
        throwsA(isA<AppFailure>()),
      );

      expect(invokeCount, 0);
    });
  });
}

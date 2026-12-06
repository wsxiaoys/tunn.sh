import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/push/data/native_push_relay_client.dart';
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
import 'package:flutter_test/flutter_test.dart';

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
    List<DeliveredPushAlert>? deliveredAlerts,
  }) : queuedDeliveredAlerts = List<DeliveredPushAlert>.from(
         deliveredAlerts ?? const <DeliveredPushAlert>[],
       );

  PushStatus status;
  PushPermissionResult permissionResult;
  PushTapPayload? initialNotification;
  List<DeliveredPushAlert> queuedDeliveredAlerts;
  bool syncShouldSucceed = true;

  final StreamController<PushTokenEvent> tokenController =
      StreamController<PushTokenEvent>.broadcast();
  final StreamController<PushTapPayload> tapController =
      StreamController<PushTapPayload>.broadcast();

  int requestPermissionCalls = 0;
  int getStatusCalls = 0;
  int getInitialNotificationCalls = 0;
  int clearSharedKeychainCalls = 0;
  int clearBadgeCalls = 0;
  int openSettingsCalls = 0;
  int drainDeliveredAlertsCalls = 0;
  final List<Map<String, Object?>> keychainSyncs = [];
  final List<Map<String, String?>> clearedDeliveries = [];

  @override
  Stream<PushTokenEvent> get onToken => tokenController.stream;

  @override
  Stream<PushTapPayload> get onNotificationTap => tapController.stream;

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
  void dispose() {
    unawaited(tokenController.close());
    unawaited(tapController.close());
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
  });
}

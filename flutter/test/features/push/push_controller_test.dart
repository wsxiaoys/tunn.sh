import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/alert_id.dart';
import 'package:tunn_app/core/platform/push_bridge.g.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/data/pigeon_push_service.dart';
import 'package:tunn_app/features/push/domain/push_keychain_material.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/test_ssh_key.dart';

String _sampleEd25519HostKey(List<int> pub32) {
  final wire = BytesBuilder()
    ..add([0, 0, 0, 11])
    ..add(ascii.encode('ssh-ed25519'))
    ..add([0, 0, 0, 32])
    ..add(pub32);
  return 'ssh-ed25519 ${base64Encode(wire.toBytes())}';
}

RoomIdentity _realEd25519Identity() {
  final generated = const TestSshKeyService().generateEd25519(
    comment: 'tunn-ios',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

class _ThrowingPushHostApi extends TunnPushHostApi {
  _ThrowingPushHostApi(this.errorToThrow);

  final Object errorToThrow;
  final List<String> calls = <String>[];

  Never _fail(String method) {
    calls.add(method);
    throw errorToThrow;
  }

  @override
  Future<BridgePushPermissionResult> requestPermission() async =>
      _fail('requestPermission');

  @override
  Future<BridgePushStatus> getStatus() async => _fail('getStatus');

  @override
  Future<BridgePushTapPayload?> getInitialNotification() async =>
      _fail('getInitialNotification');

  @override
  Future<bool> syncSharedPushKeychain(
    BridgeSharedPushKeychain keychain,
  ) async => _fail('syncSharedPushKeychain');

  @override
  Future<bool> clearSharedPushKeychain() async =>
      _fail('clearSharedPushKeychain');

  @override
  Future<List<BridgeDeliveredPushAlert>> drainDeliveredAlerts() async =>
      _fail('drainDeliveredAlerts');

  @override
  Future<List<BridgePushAlertDismissEvent>> drainDismissedAlerts() async =>
      _fail('drainDismissedAlerts');

  @override
  Future<void> clearDeliveredNotifications(String? node, String? tab) async =>
      _fail('clearDeliveredNotifications');

  @override
  Future<void> reconcileDeliveredNotifications(
    String roomId,
    List<String> onlineNodes,
    List<String> activeAlertIds,
  ) async => _fail('reconcileDeliveredNotifications');

  @override
  Future<void> clearBadge() async => _fail('clearBadge');

  @override
  Future<bool> openSettings() async => _fail('openSettings');

  @override
  Future<bool> isLiveActivitySupported() async =>
      _fail('isLiveActivitySupported');

  @override
  Future<void> setLiveActivityEnabled(bool enabled) async =>
      _fail('setLiveActivityEnabled');

  @override
  Future<void> syncLiveActivity(BridgeLiveActivityCounts counts) async =>
      _fail('syncLiveActivity');

  @override
  Future<void> endLiveActivity(bool dismissImmediately) async =>
      _fail('endLiveActivity');

  @override
  Future<String?> getInitialDeepLink() async => _fail('getInitialDeepLink');
}

class _GatedKeychainPushService extends FakePushService {
  _GatedKeychainPushService({
    super.status,
    this.onSyncKeychain,
    this.onClearKeychain,
  });

  Future<bool> Function()? onSyncKeychain;
  Future<bool> Function()? onClearKeychain;

  @override
  Future<bool> syncSharedPushKeychain({
    required String x25519PrivHex,
    required String roomId,
    required Map<String, String> nodes,
    String? hwKeyId,
  }) async {
    keychainSyncs.add({
      'x25519_priv': x25519PrivHex,
      if (hwKeyId != null && hwKeyId.isNotEmpty) 'hw_key_id': hwKeyId,
      'room_id': roomId,
      'nodes': Map<String, String>.from(nodes),
    });
    if (onSyncKeychain != null) {
      return onSyncKeychain!();
    }
    return syncShouldSucceed;
  }

  @override
  Future<bool> clearSharedPushKeychain() async {
    clearSharedKeychainCalls += 1;
    if (onClearKeychain != null) {
      return onClearKeychain!();
    }
    return true;
  }
}

void main() {
  group('PushController & NativePushRelayClient', () {
    ({
      RoomIdentity identity,
      InMemoryRoomRepository repo,
      RoomController roomController,
      FakePushService pushService,
      PushController pushController,
      List<String> execCmds,
      List<Map<String, String>> execCalls,
    })
    createPushHarness({
      RoomIdentity? identity,
      RoomInfo room = const RoomInfo(room: 'room-1', self: 'ios', nodes: []),
      bool paired = true,
      PushStatus status = const PushStatus(
        status: PushAuthorizationStatus.authorized,
      ),
      PushPermissionResult permissionResult = const PushPermissionResult(
        granted: true,
        status: PushAuthorizationStatus.authorized,
      ),
      Future<String> Function(String cmd)? onRelayExec,
    }) {
      final id = identity ?? _realEd25519Identity();
      final repo = InMemoryRoomRepository(identity: id, paired: paired);
      final roomController = RoomController(
        repo,
        FakeRoomClient(info: room),
        agentsDecoder: const FakeRoomAgentsDecoder(),
      );
      final pushService = FakePushService(
        status: status,
        permissionResult: permissionResult,
      );
      final execCmds = <String>[];
      final execCalls = <Map<String, String>>[];
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              execCmds.add(cmd);
              execCalls.add({
                'relay': relay,
                'keyPem': keyPem,
                'relayHostKey': relayHostKey,
                'cmd': cmd,
              });
              return onRelayExec != null
                  ? onRelayExec(cmd)
                  : '{"ok":true,"stdout":""}';
            },
      );
      final pushController = PushController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        agentsDecoder: const FakeRoomAgentsDecoder(),
      );
      addTearDown(() {
        pushController.dispose();
        roomController.dispose();
        pushService.dispose();
      });
      return (
        identity: id,
        repo: repo,
        roomController: roomController,
        pushService: pushService,
        pushController: pushController,
        execCmds: execCmds,
        execCalls: execCalls,
      );
    }

    test(
      'onToken while paired sends push register argv with no preceding enable step',
      () async {
        final h = createPushHarness(
          room: RoomInfo(
            room: 'room-1',
            self: 'ios',
            nodes: [
              RoomNode(
                name: 'gpu',
                status: NodeStatus.online,
                hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0xab)),
              ),
            ],
          ),
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        h.pushService.tokenController.add(
          const PushTokenEvent(token: 'deadbeef01234567', env: 'sandbox'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.execCalls, hasLength(1));
        expect(
          h.execCalls.single['cmd'],
          'push register --platform ios --env sandbox --token deadbeef01234567',
        );
        expect(h.execCalls.single['relay'], 'tunn.sh:22');
        expect(h.execCalls.single['keyPem'], h.identity.privateKeyPem);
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
          const TestSshKeyService(),
          onClearIdentity: (identity, relay) =>
              pushController.handleClearIdentity(identity, relay),
        );
        final roomController = RoomController(
          repository,
          FakeRoomClient(
            info: const RoomInfo(room: 'room-1', self: 'ios', nodes: []),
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
        await repository.saveRelay(const RelayConfig());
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
        final h = createPushHarness(
          status: const PushStatus(
            status: PushAuthorizationStatus.denied,
            token: 'aabbccdd',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Even if a stray token event fires while denied, never register.
        h.pushService.tokenController.add(
          const PushTokenEvent(token: 'aabbccdd', env: 'prod'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.pushService.requestPermissionCalls, 0);
        expect(h.execCmds, isEmpty);
        expect(h.pushController.showDeniedHint, isTrue);

        h.pushController.dismissDeniedHint();
        expect(h.pushController.showDeniedHint, isFalse);
      },
    );

    test(
      'never prompts before pairing; prompts once when pairing completes',
      () async {
        final h = createPushHarness(
          paired: false,
          status: const PushStatus(
            status: PushAuthorizationStatus.notDetermined,
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Unpaired cold launch: never prompt.
        expect(h.roomController.status, RoomStatus.needsSetup);
        expect(h.pushService.requestPermissionCalls, 0);

        // Pairing completes -> connect() transitions to ready -> asks once.
        await h.roomController.connect();
        await Future<void>.delayed(Duration.zero);

        expect(h.roomController.status, RoomStatus.ready);
        expect(h.pushService.requestPermissionCalls, 1);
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

        final h = createPushHarness(
          identity: identity,
          room: RoomInfo(
            room: 'hazy-gecko-59',
            self: 'ios',
            nodes: [
              RoomNode(
                name: 'gpu',
                status: NodeStatus.online,
                hostKey: _sampleEd25519HostKey(hostPub),
              ),
            ],
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(h.pushService.keychainSyncs, hasLength(1));
        expect(
          h.pushService.keychainSyncs.single['x25519_priv'],
          expectedX25519Hex,
        );
        expect(h.pushService.keychainSyncs.single['room_id'], 'hazy-gecko-59');
        expect(h.pushService.keychainSyncs.single['nodes'], {
          'gpu': expectedHostHex,
        });
      },
    );

    test(
      'registration failure is logged and retried on next room event',
      () async {
        const room = RoomInfo(room: 'room-1', self: 'ios', nodes: []);
        var attempts = 0;
        final h = createPushHarness(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            token: 'cafe0123',
          ),
          onRelayExec: (_) async {
            attempts += 1;
            return attempts == 1
                ? '{"ok":false,"error":"temporary relay error"}'
                : '{"ok":true,"stdout":""}';
          },
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 1);

        // Next room update retries automatically.
        h.roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 2);

        // Once succeeded, subsequent unchanged room updates do not re-register.
        h.roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        expect(attempts, 2);
      },
    );

    test(
      'initial denial followed by Settings re-enable re-requests APNs registration on foreground resume',
      () async {
        final h = createPushHarness(
          status: const PushStatus(
            status: PushAuthorizationStatus.notDetermined,
            env: 'sandbox',
          ),
          permissionResult: const PushPermissionResult(
            granted: false,
            status: PushAuthorizationStatus.denied,
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(h.pushService.requestPermissionCalls, 1);
        expect(
          h.pushController.authorizationStatus,
          PushAuthorizationStatus.denied,
        );
        expect(h.execCmds, isEmpty);

        // User enables notifications in iOS Settings and returns to the app:
        // status is now authorized, but APNs has not delivered a token yet.
        h.pushService.status = const PushStatus(
          status: PushAuthorizationStatus.authorized,
          env: 'sandbox',
        );
        h.pushService.permissionResult = const PushPermissionResult(
          granted: true,
          status: PushAuthorizationStatus.authorized,
        );

        await h.pushController.handleForegroundResume();

        expect(h.pushService.requestPermissionCalls, 2);

        // Native requestPermission() triggers registerForRemoteNotifications()
        // which delivers the APNs token via onToken.
        h.pushService.tokenController.add(
          const PushTokenEvent(token: 'feedface12345678', env: 'sandbox'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.execCmds, [
          'push register --platform ios --env sandbox --token feedface12345678',
        ]);
      },
    );

    test(
      'reconciles delivered notifications for verified online nodes, deduplicates digest, and defers foreground resume reconciliation until fresh room arrives',
      () async {
        const sinceBlk = '2026-12-06T12:00:00Z';
        const sinceErr = '2026-12-06T12:01:00Z';
        final h = createPushHarness(
          room: RoomInfo(
            room: 'room-reconcile',
            self: 'ios',
            nodes: [
              RoomNode(
                name: 'node-online',
                status: NodeStatus.online,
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
                status: NodeStatus.offline,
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
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'aabbccdd',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        final wantBlkId = computePushId(
          roomId: 'room-reconcile',
          nodeName: 'node-online',
          tab: 'tab-blk',
          state: 'blocked',
          since: sinceBlk,
        );
        final wantErrId = computePushId(
          roomId: 'room-reconcile',
          nodeName: 'node-online',
          tab: 'tab-err',
          state: 'error',
          since: sinceErr,
        );

        expect(h.pushService.reconciledDeliveries, hasLength(1));
        expect(
          h.pushService.reconciledDeliveries.single['room'],
          'room-reconcile',
        );
        expect(h.pushService.reconciledDeliveries.single['online_nodes'], {
          'node-online',
        });
        expect(h.pushService.reconciledDeliveries.single['active_alert_ids'], {
          wantBlkId,
          wantErrId,
        });

        // Identical refresh does not re-invoke reconcileDeliveredNotifications.
        await h.roomController.refresh();
        await Future<void>.delayed(Duration.zero);
        expect(h.pushService.reconciledDeliveries, hasLength(1));

        // Foreground resume resets the digest WITHOUT eagerly reconciling the
        // stale pre-background RoomInfo snapshot.
        await h.pushController.handleForegroundResume();
        await Future<void>.delayed(Duration.zero);
        expect(h.pushService.reconciledDeliveries, hasLength(1));

        // Once the fresh room arrives via refreshSilently()/refresh(), reconciliation runs.
        await h.roomController.refreshSilently();
        await Future<void>.delayed(Duration.zero);
        expect(h.pushService.reconciledDeliveries, hasLength(2));

        // Forwarding onAlertDismiss & drainDismissedAlerts error resilience.
        final received = <PushAlertDismissEvent>[];
        final sub = h.pushController.onAlertDismiss.listen(received.add);
        addTearDown(sub.cancel);
        final ev = PushAlertDismissEvent(
          id: wantBlkId,
          room: 'room-reconcile',
          node: 'node-online',
        );
        h.pushService.dismissController.add(ev);
        await Future<void>.delayed(Duration.zero);
        expect(received, [ev]);

        h.pushService.drainDismissedShouldThrow = true;
        expect(await h.pushController.drainDismissedAlerts(), isEmpty);
      },
    );

    test(
      'excludes online nodes with absent or unverified presence from reconcileDeliveredNotifications',
      () async {
        final identity = _realEd25519Identity();
        final hostKeyVerified = _sampleEd25519HostKey(
          List<int>.generate(32, (i) => i + 1),
        );

        final validCt = base64Encode(utf8.encode('{"agents":[]}'));
        final validBlob = PresenceBlob(
          ct: validCt,
          sig: 'fake-sig:room-verify',
          keys: {identity.fingerprintSha256: 'fake-wrapped-dek'},
        );
        final tamperedBlob = PresenceBlob(
          ct: validCt,
          sig: 'tampered-sig',
          keys: {identity.fingerprintSha256: 'fake-wrapped-dek'},
        );

        final rawRoom = RoomInfo(
          room: 'room-verify',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'node-no-blob',
              status: NodeStatus.online,
              hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0x33)),
            ),
            RoomNode(
              name: 'node-tampered-blob',
              status: NodeStatus.online,
              hostKey: hostKeyVerified,
              presence: {'agents': tamperedBlob},
            ),
            RoomNode(
              name: 'node-verified-empty',
              status: NodeStatus.online,
              hostKey: hostKeyVerified,
              presence: {'agents': validBlob},
            ),
          ],
        );
        final decodedRoom = rawRoom.withDecodedAgents(
          identity,
          decoder: const FakeRoomAgentsDecoder(),
        );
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

        final h = createPushHarness(
          identity: identity,
          room: rawRoom,
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'aabbccdd',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(h.pushService.reconciledDeliveries, hasLength(1));
        expect(h.pushService.reconciledDeliveries.single['online_nodes'], {
          'node-verified-empty',
        });
        expect(
          h.pushService.reconciledDeliveries.single['active_alert_ids'],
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
          'dev.flutter.pigeon.tunn_app.TunnPushHostApi.$method.$suffix';
      String flutterChannel(String method) =>
          'dev.flutter.pigeon.tunn_app.TunnPushFlutterApi.$method.$suffix';

      messenger.setMockMessageHandler(hostChannel('drainDismissedAlerts'), (
        message,
      ) async {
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
      });
      messenger.setMockMessageHandler(
        hostChannel('reconcileDeliveredNotifications'),
        (message) async {
          final decoded =
              TunnPushHostApi.pigeonChannelCodec.decodeMessage(message)
                  as List<Object?>?;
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
      final encoded = TunnPushFlutterApi.pigeonChannelCodec
          .encodeMessage(<Object?>[
            BridgePushAlertDismissEvent(
              id: 'id-live',
              room: 'room-1',
              node: 'workstation-a',
              dismissedAt: '2026-12-06T12:05:00Z',
            ),
          ]);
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
        final h = createPushHarness(
          room: const RoomInfo(room: 'room-1', self: 'android', nodes: []),
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        const fcmToken = 'cX9_aB-12:APA91bF0_XyZ-9876543210_MixedCase';
        h.pushService.tokenController.add(
          const PushTokenEvent(
            token: fcmToken,
            env: 'prod',
            platform: 'android',
          ),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.execCmds, [
          'push register --platform android --env prod --token $fcmToken',
        ]);
      },
    );

    test(
      'registers Android cached token reported by getStatus and re-registers when platform changes',
      () async {
        const sharedHexToken = 'deadbeef01234567';
        final h = createPushHarness(
          room: const RoomInfo(room: 'room-1', self: 'android', nodes: []),
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            platform: 'android',
            token: sharedHexToken,
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(h.execCmds, [
          'push register --platform android --env prod --token $sharedHexToken',
        ]);

        // Same token & env but different platform must not be deduplicated.
        h.pushService.tokenController.add(
          const PushTokenEvent(token: sharedHexToken, env: 'prod'),
        );
        await Future<void>.delayed(Duration.zero);

        expect(h.execCmds, [
          'push register --platform android --env prod --token $sharedHexToken',
          'push register --platform ios --env prod --token $sharedHexToken',
        ]);
      },
    );

    test(
      'unknown authorization (e.g. unconfigured Firebase) is a silent no-op without prompting, registering, or showing denied hint',
      () async {
        const room = RoomInfo(room: 'room-1', self: 'android', nodes: []);
        final h = createPushHarness(
          room: room,
          status: const PushStatus(
            status: PushAuthorizationStatus.unknown,
            platform: 'android',
          ),
        );

        h.pushController.start();
        await h.roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Room ticks and foreground resumes stay silent no-ops.
        h.roomController.applyWatchedRoom(room);
        await Future<void>.delayed(Duration.zero);
        await h.pushController.handleForegroundResume();

        expect(
          h.pushController.authorizationStatus,
          PushAuthorizationStatus.unknown,
        );
        expect(h.pushController.showDeniedHint, isFalse);
        expect(h.pushService.requestPermissionCalls, 0);
        expect(h.execCmds, isEmpty);
      },
    );

    test(
      'handleClearIdentity serializes clearSharedPushKeychain and unregister after in-flight sync/register without poisoning dedup keys',
      () async {
        final identity = _realEd25519Identity();
        final room = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0xab)),
            ),
          ],
        );
        final repo = InMemoryRoomRepository(identity: identity, paired: true);
        final roomController = RoomController(
          repo,
          FakeRoomClient(info: room),
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );

        final keychainEvents = <String>[];
        var keychainInFlight = 0;
        var maxKeychainConcurrent = 0;
        final firstSyncGate = Completer<bool>();
        Completer<bool>? syncGate = firstSyncGate;

        final pushService = _GatedKeychainPushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'deadbeef01234567',
          ),
          onSyncKeychain: () async {
            keychainInFlight += 1;
            if (keychainInFlight > maxKeychainConcurrent) {
              maxKeychainConcurrent = keychainInFlight;
            }
            keychainEvents.add('sync:start');
            try {
              final gate = syncGate;
              if (gate != null) {
                syncGate = null;
                return await gate.future;
              }
              return true;
            } finally {
              keychainEvents.add('sync:end');
              keychainInFlight -= 1;
            }
          },
          onClearKeychain: () async {
            keychainInFlight += 1;
            if (keychainInFlight > maxKeychainConcurrent) {
              maxKeychainConcurrent = keychainInFlight;
            }
            keychainEvents.add('clear:start');
            try {
              return true;
            } finally {
              keychainEvents.add('clear:end');
              keychainInFlight -= 1;
            }
          },
        );

        final relayEvents = <String>[];
        var relayInFlight = 0;
        var maxRelayConcurrent = 0;
        final firstRegisterGate = Completer<void>();
        Completer<void>? registerGate = firstRegisterGate;

        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                final label = cmd.startsWith('push register')
                    ? 'register'
                    : 'unregister';
                relayInFlight += 1;
                if (relayInFlight > maxRelayConcurrent) {
                  maxRelayConcurrent = relayInFlight;
                }
                relayEvents.add('$label:start');
                try {
                  if (label == 'register' && registerGate != null) {
                    final gate = registerGate!;
                    registerGate = null;
                    await gate.future;
                  }
                  return '{"ok":true,"stdout":""}';
                } finally {
                  relayEvents.add('$label:end');
                  relayInFlight -= 1;
                }
              },
        );

        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(keychainEvents, ['sync:start']);
        expect(relayEvents, ['register:start']);
        expect(keychainInFlight, 1);
        expect(relayInFlight, 1);

        final clearFuture = pushController.handleClearIdentity(
          identity,
          repo.relay,
        );
        await Future<void>.delayed(Duration.zero);

        // Neither clearSharedPushKeychain nor unregister may overlap the
        // in-flight sync/register RPCs.
        expect(keychainEvents, ['sync:start']);
        expect(relayEvents, ['register:start']);
        expect(maxKeychainConcurrent, 1);
        expect(maxRelayConcurrent, 1);

        firstSyncGate.complete(true);
        firstRegisterGate.complete();
        await clearFuture;

        expect(maxKeychainConcurrent, 1);
        expect(keychainEvents, [
          'sync:start',
          'sync:end',
          'clear:start',
          'clear:end',
        ]);
        expect(maxRelayConcurrent, 1);
        expect(relayEvents, [
          'register:start',
          'register:end',
          'unregister:start',
          'unregister:end',
        ]);

        // Re-pairing with the exact same room/identity/token must trigger a
        // fresh Keychain sync and a fresh token registration (neither dedup key
        // was poisoned by the stale completions above).
        await roomController.refresh();
        await Future<void>.delayed(Duration.zero);

        expect(keychainEvents, [
          'sync:start',
          'sync:end',
          'clear:start',
          'clear:end',
          'sync:start',
          'sync:end',
        ]);
        expect(relayEvents, [
          'register:start',
          'register:end',
          'unregister:start',
          'unregister:end',
          'register:start',
          'register:end',
        ]);
        expect(maxKeychainConcurrent, 1);
        expect(maxRelayConcurrent, 1);
      },
    );

    test(
      'failing in-flight syncSharedPushKeychain and registerToken never poison subsequent clearSharedPushKeychain or unregister',
      () async {
        final identity = _realEd25519Identity();
        final room = RoomInfo(
          room: 'room-1',
          self: 'ios',
          nodes: [
            RoomNode(
              name: 'gpu',
              status: NodeStatus.online,
              hostKey: _sampleEd25519HostKey(List<int>.filled(32, 0xab)),
            ),
          ],
        );
        final repo = InMemoryRoomRepository(identity: identity, paired: true);
        final roomController = RoomController(
          repo,
          FakeRoomClient(info: room),
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );

        final keychainEvents = <String>[];
        var keychainInFlight = 0;
        var maxKeychainConcurrent = 0;
        final syncGate = Completer<bool>();

        final pushService = _GatedKeychainPushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            env: 'sandbox',
            token: 'deadbeef01234567',
          ),
          onSyncKeychain: () async {
            keychainInFlight += 1;
            if (keychainInFlight > maxKeychainConcurrent) {
              maxKeychainConcurrent = keychainInFlight;
            }
            keychainEvents.add('sync:start');
            try {
              return await syncGate.future;
            } finally {
              keychainEvents.add('sync:end');
              keychainInFlight -= 1;
            }
          },
          onClearKeychain: () async {
            keychainInFlight += 1;
            if (keychainInFlight > maxKeychainConcurrent) {
              maxKeychainConcurrent = keychainInFlight;
            }
            keychainEvents.add('clear:start');
            try {
              return true;
            } finally {
              keychainEvents.add('clear:end');
              keychainInFlight -= 1;
            }
          },
        );

        final relayEvents = <String>[];
        var relayInFlight = 0;
        var maxRelayConcurrent = 0;
        final registerGate = Completer<void>();

        final relayClient = NativePushRelayClient(
          invoke:
              ({
                required String relay,
                required String keyPem,
                required String relayHostKey,
                required String cmd,
              }) async {
                final label = cmd.startsWith('push register')
                    ? 'register'
                    : 'unregister';
                relayInFlight += 1;
                if (relayInFlight > maxRelayConcurrent) {
                  maxRelayConcurrent = relayInFlight;
                }
                relayEvents.add('$label:start');
                try {
                  if (label == 'register') {
                    await registerGate.future;
                  }
                  return '{"ok":true,"stdout":""}';
                } finally {
                  relayEvents.add('$label:end');
                  relayInFlight -= 1;
                }
              },
        );

        final pushController = PushController(
          pushService: pushService,
          relayClient: relayClient,
          roomController: roomController,
          agentsDecoder: const FakeRoomAgentsDecoder(),
        );
        addTearDown(() {
          pushController.dispose();
          roomController.dispose();
          pushService.dispose();
        });

        pushController.start();
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        expect(keychainEvents, ['sync:start']);
        expect(relayEvents, ['register:start']);

        final clearFuture = pushController.handleClearIdentity(
          identity,
          repo.relay,
        );
        await Future<void>.delayed(Duration.zero);

        syncGate.completeError(StateError('keychain failure'));
        registerGate.completeError(StateError('relay failure'));
        await clearFuture;

        expect(maxKeychainConcurrent, 1);
        expect(keychainEvents, [
          'sync:start',
          'sync:end',
          'clear:start',
          'clear:end',
        ]);
        expect(maxRelayConcurrent, 1);
        expect(relayEvents, [
          'register:start',
          'register:end',
          'unregister:start',
          'unregister:end',
        ]);
      },
    );
  });

  group('NativePushRelayClient validation', () {
    const relay = RelayConfig();

    test(
      'builds Android push register command and preserves FCM token case',
      () async {
        final identity = _realEd25519Identity();
        final execCmds = <String>[];
        final client = NativePushRelayClient(
          invoke:
              ({
                required String relay,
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
        expect(
          execCmds.last,
          'push register --platform android --env prod --token $maxToken',
        );
      },
    );

    test(
      'rejects invalid Android tokens, unsupported platforms, and invalid env',
      () async {
        final identity = _realEd25519Identity();
        var invokeCount = 0;
        final client = NativePushRelayClient(
          invoke:
              ({
                required String relay,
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
            env: 'prod',
            token: 'not-hex-token:123',
          ),
          throwsA(isA<AppFailure>()),
        );

        expect(invokeCount, 0);
      },
    );

    test('forwards onDeliveredAlert stream from PushService', () async {
      final pushService = FakePushService();
      final roomController = RoomController(
        InMemoryRoomRepository(paired: true),
        FakeRoomClient(),
      );
      final relayClient = NativePushRelayClient();
      final controller = PushController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
      );
      addTearDown(() {
        controller.dispose();
        roomController.dispose();
        pushService.dispose();
      });

      var events = 0;
      final sub = controller.onDeliveredAlert.listen((_) => events += 1);
      addTearDown(sub.cancel);

      pushService.deliveredAlertController.add(null);
      await Future<void>.delayed(Duration.zero);
      expect(events, 1);
    });
  });

  test(
    'PigeonPushService normalizes push status, push token, and live activity token events',
    () {
      final defaultStatus = PigeonPushService.mapPushStatus(
        BridgePushStatus(
          status: BridgePushAuthorizationStatus.authorized,
          platform: '',
          env: '',
          token: 'deadbeef',
        ),
      );
      expect(
        (defaultStatus.platform, defaultStatus.env, defaultStatus.token),
        ('ios', 'prod', 'deadbeef'),
      );
      expect(
        PigeonPushService.mapPushStatus(
          BridgePushStatus(
            status: BridgePushAuthorizationStatus.unknown,
            platform: 'android',
            env: 'prod',
            token: '',
          ),
        ).token,
        isNull,
      );

      final defaultTok = PigeonPushService.mapPushTokenEvent(
        BridgePushTokenEvent(token: 'deadbeef', env: '', platform: ''),
      );
      expect(
        (defaultTok?.platform, defaultTok?.env, defaultTok?.token),
        ('ios', 'prod', 'deadbeef'),
      );
      expect(
        PigeonPushService.mapPushTokenEvent(
          BridgePushTokenEvent(token: '', env: 'prod', platform: 'ios'),
        ),
        isNull,
      );

      final liveStart = PigeonPushService.mapLiveActivityTokenEvent(
        BridgeLiveActivityTokenEvent(
          kind: BridgeLiveActivityTokenKind.start,
          token: '  DEADBEEF  ',
          env: '',
        ),
      );
      expect(
        (liveStart?.kind, liveStart?.token, liveStart?.env),
        (LiveActivityTokenKind.start, 'deadbeef', 'prod'),
      );
      expect(
        PigeonPushService.mapLiveActivityTokenEvent(
          BridgeLiveActivityTokenEvent(
            kind: BridgeLiveActivityTokenKind.update,
            token: '   ',
            env: 'prod',
          ),
        ),
        isNull,
      );
      final clearUpdate = PigeonPushService.mapLiveActivityTokenEvent(
        BridgeLiveActivityTokenEvent(
          kind: BridgeLiveActivityTokenKind.clearUpdate,
          env: 'sandbox',
        ),
      );
      expect(
        (clearUpdate?.kind, clearUpdate?.token, clearUpdate?.env),
        (LiveActivityTokenKind.clearUpdate, null, 'sandbox'),
      );
    },
  );

  group('PigeonPushService host-API fallbacks', () {
    for (final (label, error, suffix) in [
      (
        'MissingPluginException',
        MissingPluginException('No implementation found'),
        'test_push_missing_plugin',
      ),
      (
        'PlatformException',
        PlatformException(code: 'push_error', message: 'native failure'),
        'test_push_platform_error',
      ),
    ]) {
      test('returns fallback defaults on $label', () async {
        TestWidgetsFlutterBinding.ensureInitialized();
        final hostApi = _ThrowingPushHostApi(error);
        final service = PigeonPushService(
          hostApi: hostApi,
          messageChannelSuffix: suffix,
        );
        addTearDown(service.dispose);

        final permission = await service.requestPermission();
        expect(permission.granted, isFalse);
        expect(permission.status, PushAuthorizationStatus.unknown);

        final status = await service.getStatus();
        expect(status.status, PushAuthorizationStatus.unknown);
        expect(status.platform, 'ios');
        expect(status.env, 'prod');
        expect(status.token, isNull);

        expect(await service.getInitialNotification(), isNull);
        expect(
          await service.syncSharedPushKeychain(
            x25519PrivHex: 'aa' * 32,
            roomId: 'room-1',
            nodes: const {'workstation-a': 'ssh-ed25519 AAAA'},
            hwKeyId: 'hw-1',
          ),
          isFalse,
        );
        expect(await service.clearSharedPushKeychain(), isFalse);
        await service.clearDeliveredNotifications(
          node: 'workstation-a',
          tab: 'tab-1',
        );
        await service.clearBadge();
        expect(await service.openSystemSettings(), isFalse);
        expect(await service.drainDeliveredAlerts(), isEmpty);
        expect(await service.drainDismissedAlerts(), isEmpty);
        await service.reconcileDeliveredNotifications(
          roomId: '',
          onlineNodes: const {'workstation-a'},
          activeAlertIds: const {'alert-1'},
        );
        await service.reconcileDeliveredNotifications(
          roomId: 'room-1',
          onlineNodes: const {'workstation-a'},
          activeAlertIds: const {'alert-1'},
        );
        expect(await service.isLiveActivitySupported(), isFalse);
        await service.setLiveActivityEnabled(true);
        await service.syncLiveActivity(
          const LiveActivityCounts(working: 1, done: 2),
        );
        await service.endLiveActivity(dismissImmediately: true);
        expect(await service.getInitialDeepLink(), isNull);

        expect(hostApi.calls, const [
          'requestPermission',
          'getStatus',
          'getInitialNotification',
          'syncSharedPushKeychain',
          'clearSharedPushKeychain',
          'clearDeliveredNotifications',
          'clearBadge',
          'openSettings',
          'drainDeliveredAlerts',
          'drainDismissedAlerts',
          'reconcileDeliveredNotifications',
          'isLiveActivitySupported',
          'setLiveActivityEnabled',
          'syncLiveActivity',
          'endLiveActivity',
          'getInitialDeepLink',
        ]);
      });
    }
  });
}

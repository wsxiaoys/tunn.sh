import 'dart:async';
import 'dart:convert';
import 'dart:ffi';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_keychain_material.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/push/presentation/push_controller.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/hardware_key_doubles.dart';
import '../../support/mock_room_management_service.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/test_ssh_key.dart';
import '../../support/vpn_doubles.dart';

class _TrackingSshKeyService extends TestSshKeyService {
  int generateCount = 0;

  @override
  generateEd25519({String comment = '', String passphrase = ''}) {
    generateCount += 1;
    return super.generateEd25519(comment: comment, passphrase: passphrase);
  }
}

class _DynamicRoomClient implements RoomClient {
  _DynamicRoomClient(this._handler);

  final Future<RoomInfo> Function(RelayConfig relay, RoomIdentity identity)
  _handler;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) => _handler(relay, identity);
}

class _RecordingPushRelayClient implements PushRelayClient {
  final List<Map<String, Object?>> registerCalls = <Map<String, Object?>>[];

  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {
    registerCalls.add({
      'fingerprint': identity.fingerprintSha256,
      'platform': platform,
      'env': env,
      'token': token,
    });
  }

  @override
  Future<void> unregister({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {}

  @override
  Future<void> registerLiveActivity({
    required RoomIdentity identity,
    required RelayConfig relay,
    required bool enabled,
    String? platform,
    String? env,
    String? startToken,
    String? updateToken,
    bool clearUpdateToken = false,
    bool armed = false,
  }) async {}
}

class _FailingSaveRoomRepository extends InMemoryRoomRepository {
  _FailingSaveRoomRepository({super.identity, super.paired});

  @override
  Future<void> saveIdentity(RoomIdentity nextIdentity) async {
    throw const AppFailure('Keychain write failed.');
  }
}

class _ControlledRoomManagementService extends MockRoomManagementService {
  _ControlledRoomManagementService({
    super.initialDevices,
    this.failAddSshKey = false,
    this.failRevokeNames = const <String>{},
  });

  bool failAddSshKey;
  Set<String> failRevokeNames;
  final List<String> calls = <String>[];

  static final RegExp validRelayName = RegExp(
    r'^[a-z0-9]([a-z0-9-]{0,30}[a-z0-9])?$',
  );

  @override
  Future<RoomDevice> addSshKey({
    required String publicKey,
    required String name,
  }) async {
    calls.add('add:$name');
    if (!validRelayName.hasMatch(name)) {
      throw AppFailure('ErrBadName: invalid device name "$name"');
    }
    if (failAddSshKey) {
      throw const AppFailure('device add rejected by relay');
    }
    return super.addSshKey(publicKey: publicKey, name: name);
  }

  @override
  Future<void> revokeDevice(String name) async {
    calls.add('revoke:$name');
    if (failRevokeNames.contains(name)) {
      throw AppFailure('revoke failed for $name');
    }
    return super.revokeDevice(name);
  }

  @override
  Future<void> renameDevice({
    required String oldName,
    required String newName,
  }) async {
    calls.add('rename:$oldName->$newName');
    return super.renameDevice(oldName: oldName, newName: newName);
  }
}

RoomIdentity _softwareIdentity() => const RoomIdentity(
  privateKeyPem: testEd25519PrivateKeyPem,
  publicKeyOpenSsh: testEd25519PublicKeyOpenSsh,
  fingerprintSha256: testEd25519FingerprintSha256,
  comment: 'tunn-ios',
);

RoomIdentity _hardwareIdentity({
  String keyId = 'tunn-device-hw-1',
  String backing = 'secure_enclave',
}) => RoomIdentity(
  publicKeyOpenSsh: testP256PublicKeyOpenSsh,
  fingerprintSha256: testP256FingerprintSha256,
  comment: 'tunn-ios',
  hardwareKeyId: keyId,
  hardwareBacking: backing,
);

void main() {
  group('RoomIdentity hardware model', () {
    test('serializes hardware identity with empty privateKeyPem and round-trips', () {
      final identity = _hardwareIdentity(backing: 'strongbox');
      expect(identity.isHardwareBacked, isTrue);
      expect(identity.hasSigningMaterial, isTrue);
      expect(identity.privateKeyPem, isEmpty);
      expect(identity.keyBackingLabel, 'StrongBox (P-256)');

      final json = identity.toJson();
      expect(json['privateKeyPem'], '');
      expect(json['hardwareKeyId'], 'tunn-device-hw-1');
      expect(json['hardwareBacking'], 'strongbox');

      final restored = RoomIdentity.fromJson(json);
      expect(restored, isNotNull);
      expect(restored!.isHardwareBacked, isTrue);
      expect(restored.privateKeyPem, isEmpty);
      expect(restored.hardwareKeyId, 'tunn-device-hw-1');
      expect(restored.hardwareBacking, 'strongbox');
      expect(restored.publicKeyOpenSsh, testP256PublicKeyOpenSsh);

      final spec = jsonDecode(restored.libtunnKeySpec) as Map<String, Object?>;
      expect(spec, {
        'hw_key_id': 'tunn-device-hw-1',
        'hw_public_key_openssh': testP256PublicKeyOpenSsh,
      });
    });

    test('preserves backward compatibility for legacy software JSON and enforces invariant', () {
      final legacy = RoomIdentity.fromJson({
        'privateKeyPem': testEd25519PrivateKeyPem,
        'publicKeyOpenSsh': testEd25519PublicKeyOpenSsh,
        'fingerprintSha256': testEd25519FingerprintSha256,
        'comment': 'tunn-ios',
      });
      expect(legacy, isNotNull);
      expect(legacy!.isHardwareBacked, isFalse);
      expect(legacy.keyBackingLabel, 'Software (Ed25519)');
      expect(legacy.libtunnKeySpec, testEd25519PrivateKeyPem);

      // Missing both privateKeyPem and hardwareKeyId -> invalid.
      expect(
        RoomIdentity.fromJson({
          'privateKeyPem': '',
          'publicKeyOpenSsh': testP256PublicKeyOpenSsh,
        }),
        isNull,
      );
      expect(
        RoomIdentity.fromJson({
          'privateKeyPem': '   ',
          'hardwareKeyId': '   ',
          'publicKeyOpenSsh': testP256PublicKeyOpenSsh,
        }),
        isNull,
      );
    });

    test('formats every hardware backing display label', () {
      expect(
        _hardwareIdentity().keyBackingLabel,
        'Secure Enclave (P-256)',
      );
      expect(
        _hardwareIdentity(backing: 'strongbox').keyBackingLabel,
        'StrongBox (P-256)',
      );
      expect(
        _hardwareIdentity(backing: 'tee').keyBackingLabel,
        'TEE Keystore (P-256)',
      );
      expect(_softwareIdentity().keyBackingLabel, 'Software (Ed25519)');
    });
  });

  group('SecureRoomRepository hardware lifecycle', () {
    test('uses hardware key when supported and stores zero privateKeyPem bytes', () async {
      final storage = InMemorySecureStorage();
      final kv = MemoryKvStore();
      final swKeyService = _TrackingSshKeyService();
      final hw = FakeHardwareKeyService();

      final repo = SecureRoomRepository(
        storage,
        kv,
        swKeyService,
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-gen-1',
      );

      final created = await repo.createIdentity();
      expect(created.isHardwareBacked, isTrue);
      expect(created.privateKeyPem, isEmpty);
      expect(created.hardwareKeyId, 'tunn-device-gen-1');
      expect(created.hardwareBacking, 'secure_enclave');
      expect(swKeyService.generateCount, 0);
      expect(hw.generatedKeyIds, ['tunn-device-gen-1']);

      // Verify raw persisted JSON has zero private key PEM material.
      final raw = await storage.read(key: 'tunn.room.identity.v1');
      expect(raw, isNotNull);
      expect(raw, isNot(contains('BEGIN OPENSSH PRIVATE KEY')));
      final decoded = jsonDecode(raw!) as Map<String, Object?>;
      expect(decoded['privateKeyPem'], '');
      expect(decoded['hardwareKeyId'], 'tunn-device-gen-1');

      // Clearing identity deletes the hardware key cleanly.
      await repo.clearIdentity();
      expect(hw.deletedKeyIds, ['tunn-device-gen-1']);
      expect(await repo.loadIdentity(), isNull);
    });

    test('falls back seamlessly to software Ed25519 when hardware keys unsupported', () async {
      final storage = InMemorySecureStorage();
      final kv = MemoryKvStore();
      final swKeyService = _TrackingSshKeyService();
      final hw = FakeHardwareKeyService(supported: false);

      final repo = SecureRoomRepository(
        storage,
        kv,
        swKeyService,
        hardwareKeyService: hw,
      );

      final created = await repo.createIdentity();
      expect(created.isHardwareBacked, isFalse);
      expect(created.privateKeyPem, isNotEmpty);
      expect(swKeyService.generateCount, 1);
      expect(hw.generatedKeyIds, isEmpty);
    });

    test('replaces old hardware key cleanly on createIdentity', () async {
      final storage = InMemorySecureStorage();
      final kv = MemoryKvStore();
      var seq = 0;
      final hw = FakeHardwareKeyService(backing: 'strongbox');
      final repo = SecureRoomRepository(
        storage,
        kv,
        _TrackingSshKeyService(),
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-seq-${++seq}',
      );

      final first = await repo.createIdentity();
      expect(first.hardwareKeyId, 'tunn-device-seq-1');

      final second = await repo.createIdentity();
      expect(second.hardwareKeyId, 'tunn-device-seq-2');
      expect(hw.deletedKeyIds, ['tunn-device-seq-1']);
    });
  });

  group('Sealed Room Agents P-256 decryption & libtunn callers', () {
    test('routes hardware identity through openRoomAgentsBlob with hardware key spec', () {
      final backend = FakeTunnDialBackend(
        '{}',
        openRoomAgentsBlobReply: jsonEncode({
          'ok': true,
          'agents': [
            {'tab': 'main', 'state': 'working', 'title': 'build'},
          ],
        }),
      );
      final decoder = CryptoRoomAgentsDecoder(backend: backend);
      final identity = _hardwareIdentity();
      expect(decoder.identitySeed32(identity), isNull);

      const room = RoomInfo(
        room: 'calm-otter-42',
        self: 'phone-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            hostKey: testEd25519PublicKeyOpenSsh,
            agentsBlob: RoomAgentsBlob(
              ct: 'c2VhbGVk',
              sig: 'c2ln',
              keys: {
                'SHA256:cu/nYeeXTacpwdWMjZQeswzfAQtE7Z5+nPtuCVCEH/o': 'd3JhcA==',
              },
            ),
          ),
        ],
      );

      final decoded = room.withDecodedAgents(identity, decoder: decoder);
      expect(decoded.nodes.single.hasVerifiedAgentsSnapshot, isTrue);
      expect(decoded.nodes.single.agents, hasLength(1));
      expect(decoded.nodes.single.agents.single.tab, 'main');
      expect(decoded.nodes.single.agents.single.state, AgentState.working);

      expect(backend.openRoomAgentsBlobCalls, hasLength(1));
      final call = backend.openRoomAgentsBlobCalls.single;
      expect(call['recipientSeedB64'], identity.libtunnKeySpec);
    });

    test('libtunn clients pass hardware JSON key specifier instead of empty PEM', () async {
      final hwIdentity = _hardwareIdentity();
      final expectedSpec = hwIdentity.libtunnKeySpec;
      const relay = RelayConfig(
        hostKey: testEd25519PublicKeyOpenSsh,
      );

      // 1. NativeRoomClient
      String? roomClientKey;
      final roomClient = NativeRoomClient(
        invoke: ({
          required String relay,
          required String keyPem,
          required String relayHostKey,
        }) async {
          roomClientKey = keyPem;
          return jsonEncode({
            'output': jsonEncode({
              'room': 'calm-otter-42',
              'self': 'phone-1',
              'nodes': <Object>[],
            }),
          });
        },
      );
      await roomClient.fetchRoom(relay: relay, identity: hwIdentity);
      expect(roomClientKey, expectedSpec);

      // 2. NativeRoomWatch
      final dialBackend = FakeTunnDialBackend('{}');
      final watch = NativeRoomWatch(dialBackend, dartApi: nullptr);
      final handle = watch.start(
        relay: relay,
        identity: hwIdentity,
        relayHostKey: relay.hostKey,
      );
      handle.stop();
      expect(dialBackend.roomWatchStarts, hasLength(1));
      expect(dialBackend.roomWatchStarts.single['keyPem'], expectedSpec);

      // 3. NativePairingClient
      final pairingClient = NativePairingClient(dialBackend, dartApi: nullptr);
      final session = pairingClient.start(
        link: PairingLink.parse('https://app.tunn.sh/#t=secret123'),
        identity: hwIdentity,
      );
      session.result.ignore();
      session.cancel();
      expect(dialBackend.pairStarts, hasLength(1));
      expect(dialBackend.pairStarts.single['keyPem'], expectedSpec);

      // 4. NativeRoomManagementService
      String? mgmtKey;
      final mgmt = NativeRoomManagementService(
        readRoom: () => const RoomInfo(
          room: 'calm-otter-42',
          self: 'phone-1',
          nodes: [],
        ),
        readIdentity: () => hwIdentity,
        readRelay: () => relay,
        repository: InMemoryRoomRepository(identity: hwIdentity),
        invoke: ({
          required String relay,
          required String keyPem,
          required String relayHostKey,
          required String cmd,
        }) async {
          mgmtKey = keyPem;
          return jsonEncode({
            'ok': true,
            'stdout': jsonEncode({'room': 'calm-otter-42'}),
          });
        },
      );
      await mgmt.createRoom();
      expect(mgmtKey, expectedSpec);

      // 5. NativePushRelayClient
      String? pushKey;
      final pushRelay = NativePushRelayClient(
        invoke: ({
          required String relay,
          required String keyPem,
          required String relayHostKey,
          required String cmd,
        }) async {
          pushKey = keyPem;
          return jsonEncode({'ok': true, 'stdout': '{}'});
        },
      );
      await pushRelay.unregister(relay: relay, identity: hwIdentity);
      expect(pushKey, expectedSpec);

      // 6. BrowserWorkspaceController (VPN start config + SOCKS proxy)
      final roomController = RoomController(
        InMemoryRoomRepository(identity: hwIdentity, paired: true),
        FakeRoomClient(
          info: const RoomInfo(
            room: 'calm-otter-42',
            self: 'phone-1',
            nodes: [
              RoomNode(
                name: 'workstation-a',
                status: NodeStatus.online,
                hostKey: testEd25519PublicKeyOpenSsh,
              ),
            ],
          ),
        ),
      );
      await roomController.init();
      final socksBackend = FakeSocksBackend();
      final socksProxy = TunnSocksProxy(socksBackend);
      final vpn = FakeSystemVpnService();
      final browser = BrowserWorkspaceController(
        roomController: roomController,
        socksProxy: socksProxy,
        systemVpn: vpn,
      );
      final vpnConfig = browser.buildVpnStartConfig('workstation-a');
      expect(vpnConfig, isNotNull);
      expect(vpnConfig!.keyPem, expectedSpec);
      await browser.ensureProxy();
      expect(socksBackend.starts, hasLength(1));
      expect(socksBackend.starts.single['keyPem'], expectedSpec);
      browser.dispose();
      roomController.dispose();
    });
  });

  group('Push keychain material & PushController hardware key sync', () {
    test('serializes hwKeyId with zero x25519 private bytes for hardware identity', () {
      final identity = _hardwareIdentity(keyId: 'tunn-device-push-1');
      final material = buildSharedPushKeychainMaterial(identity);
      expect(material, isNotNull);
      expect(material!.isHardwareBacked, isTrue);
      expect(material.x25519PrivHex, isEmpty);
      expect(material.hwKeyId, 'tunn-device-push-1');
      expect(
        material.p256PublicKeyUncompressedHex,
        testP256PublicKeyUncompressedHex,
      );

      // Digest distinguishes software vs hardware key material.
      final swDigest = sharedPushKeychainDigest(
        x25519PrivHex: 'aa' * 32,
        roomId: 'calm-otter-42',
        nodes: const {'workstation-a': 'bb'},
      );
      final hwDigest = sharedPushKeychainDigest(
        x25519PrivHex: '',
        hwKeyId: 'tunn-device-push-1',
        roomId: 'calm-otter-42',
        nodes: const {'workstation-a': 'bb'},
      );
      expect(hwDigest, isNot(swDigest));
    });

    test('PushController syncs hwKeyId with empty x25519_priv for hardware identity', () async {
      final hwIdentity = _hardwareIdentity(keyId: 'tunn-device-push-2');
      final repo = InMemoryRoomRepository(identity: hwIdentity, paired: true);
      const room = RoomInfo(
        room: 'calm-otter-42',
        self: 'phone-1',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            hostKey: testEd25519PublicKeyOpenSsh,
          ),
        ],
      );
      final roomController = RoomController(repo, FakeRoomClient(info: room));
      await roomController.init();

      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          token: 'deadbeef01',
        ),
      );
      final relayClient = _RecordingPushRelayClient();
      final pushController = PushController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
      );
      pushController.start();
      await Future<void>.delayed(Duration.zero);
      await Future<void>.delayed(Duration.zero);

      expect(pushService.keychainSyncs, hasLength(1));
      final synced = pushService.keychainSyncs.single;
      expect(synced['x25519_priv'], '');
      expect(synced['hw_key_id'], 'tunn-device-push-2');
      expect(synced['room_id'], 'calm-otter-42');

      pushController.dispose();
      roomController.dispose();
    });
  });

  group('RoomController.upgradeToHardwareKey', () {
    RoomInfo makeRoom({
      required String selfFp,
      String selfName = 'phone-1',
      List<RoomDevice>? extraDevices,
    }) => RoomInfo(
      room: 'calm-otter-42',
      self: selfName,
      nodes: const [
        RoomNode(
          name: 'workstation-a',
          status: NodeStatus.online,
          hostKey: testEd25519PublicKeyOpenSsh,
        ),
      ],
      devices: [
        RoomDevice(
          name: selfName,
          fingerprint: selfFp,
          isSelf: true,
          addedAt: DateTime.utc(2026, 3, 12),
        ),
        ...?extraDevices,
      ],
    );

    test(
      'happy path generates key, enrolls, verifies, swaps storage & push, revokes old key, and restores name',
      () async {
        final swIdentity = _softwareIdentity();
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService();

        final fetchedIdentities = <RoomIdentity>[];
        final roomClient = _DynamicRoomClient((relay, identity) async {
          fetchedIdentities.add(identity);
          return makeRoom(selfFp: identity.fingerprintSha256);
        });
        final roomController = RoomController(
          repo,
          roomClient,
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-upgraded-1',
        );
        await roomController.init();
        expect(roomController.canUpgradeToHardwareKey, isTrue);

        // Attach PushController to verify push keychain & token re-sync on swap.
        final pushService = FakePushService(
          status: const PushStatus(
            status: PushAuthorizationStatus.authorized,
            token: 'abcdef01',
          ),
        );
        final pushRelay = _RecordingPushRelayClient();
        final pushController = PushController(
          pushService: pushService,
          relayClient: pushRelay,
          roomController: roomController,
          agentsDecoder: const CryptoRoomAgentsDecoder(),
        );
        pushController.start();
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);
        expect(pushService.keychainSyncs, hasLength(1));
        expect(pushService.keychainSyncs.last['x25519_priv'], isNotEmpty);
        expect(
          pushService.keychainSyncs.last.containsKey('hw_key_id'),
          isFalse,
        );

        final mgmt = _ControlledRoomManagementService(
          initialDevices: roomController.room!.devices,
        );

        final result = await roomController.upgradeToHardwareKey(
          managementService: mgmt,
        );
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(result.succeeded, isTrue);
        expect(result.warning, isNull);
        expect(result.backingLabel, 'Secure Enclave (P-256)');

        // Persisted & live identities are hardware-backed with zero PEM bytes.
        expect(roomController.identity!.isHardwareBacked, isTrue);
        expect(roomController.identity!.privateKeyPem, isEmpty);
        expect(roomController.identity!.hardwareKeyId, 'tunn-device-upgraded-1');
        expect(repo.identity!.isHardwareBacked, isTrue);
        expect(repo.identity!.privateKeyPem, isEmpty);
        expect(roomController.canUpgradeToHardwareKey, isFalse);

        // Verified with the new hardware identity before swapping.
        expect(
          fetchedIdentities.any(
            (id) => id.hardwareKeyId == 'tunn-device-upgraded-1',
          ),
          isTrue,
        );

        // Enrolled under temporary name, revoked old software device, renamed back.
        expect(mgmt.calls, [
          'add:phone-1-hw',
          'revoke:phone-1',
          'rename:phone-1-hw->phone-1',
        ]);
        expect(hw.deletedKeyIds, isEmpty);

        // Push keychain was updated to hw_key_id with empty x25519_priv, and
        // push token was re-registered under the new hardware fingerprint.
        expect(pushService.keychainSyncs.length, greaterThanOrEqualTo(2));
        expect(pushService.keychainSyncs.last['x25519_priv'], '');
        expect(
          pushService.keychainSyncs.last['hw_key_id'],
          'tunn-device-upgraded-1',
        );
        expect(
          pushRelay.registerCalls.last['fingerprint'],
          testP256FingerprintSha256,
        );

        pushController.dispose();
        roomController.dispose();
      },
    );

    test('rolls back and deletes unused hardware key when Step 2 (device add) fails', () async {
      final swIdentity = _softwareIdentity();
      final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
      final hw = FakeHardwareKeyService();
      final roomController = RoomController(
        repo,
        FakeRoomClient(info: makeRoom(selfFp: swIdentity.fingerprintSha256)),
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-step2-fail',
      );
      await roomController.init();

      final mgmt = _ControlledRoomManagementService(
        initialDevices: roomController.room!.devices,
        failAddSshKey: true,
      );

      final result = await roomController.upgradeToHardwareKey(
        managementService: mgmt,
      );

      expect(result.succeeded, isFalse);
      expect(result.errorMessage, contains('device add rejected'));
      expect(hw.deletedKeyIds, ['tunn-device-step2-fail']);
      expect(roomController.identity!.isHardwareBacked, isFalse);
      expect(roomController.identity!.privateKeyPem, testEd25519PrivateKeyPem);
      expect(repo.identity!.privateKeyPem, testEd25519PrivateKeyPem);
      expect(mgmt.calls, ['add:phone-1-hw']);

      roomController.dispose();
    });

    test('rolls back enrolled device and deletes hardware key when Step 3 (verify) fails', () async {
      final swIdentity = _softwareIdentity();
      final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
      final hw = FakeHardwareKeyService();
      final roomClient = _DynamicRoomClient((relay, identity) async {
        if (identity.isHardwareBacked) {
          throw const AppFailure('handshake rejected with hardware key');
        }
        return makeRoom(selfFp: identity.fingerprintSha256);
      });
      final roomController = RoomController(
        repo,
        roomClient,
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-step3-fail',
      );
      await roomController.init();

      final mgmt = _ControlledRoomManagementService(
        initialDevices: roomController.room!.devices,
      );

      final result = await roomController.upgradeToHardwareKey(
        managementService: mgmt,
      );

      expect(result.succeeded, isFalse);
      expect(result.errorMessage, contains('handshake rejected'));
      expect(mgmt.calls, ['add:phone-1-hw', 'revoke:phone-1-hw']);
      expect(hw.deletedKeyIds, ['tunn-device-step3-fail']);
      expect(roomController.identity!.isHardwareBacked, isFalse);
      expect(roomController.identity!.privateKeyPem, testEd25519PrivateKeyPem);
      expect(repo.identity!.privateKeyPem, testEd25519PrivateKeyPem);

      roomController.dispose();
    });

    test('rolls back enrolled device and deletes hardware key when Step 4 persistence fails', () async {
      final swIdentity = _softwareIdentity();
      final repo = _FailingSaveRoomRepository(identity: swIdentity, paired: true);
      final hw = FakeHardwareKeyService();
      final roomController = RoomController(
        repo,
        _DynamicRoomClient(
          (relay, identity) async =>
              makeRoom(selfFp: identity.fingerprintSha256),
        ),
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-step4-save-fail',
      );
      await roomController.init();

      final mgmt = _ControlledRoomManagementService(
        initialDevices: roomController.room!.devices,
      );

      final result = await roomController.upgradeToHardwareKey(
        managementService: mgmt,
      );

      expect(result.succeeded, isFalse);
      expect(mgmt.calls, ['add:phone-1-hw', 'revoke:phone-1-hw']);
      expect(hw.deletedKeyIds, ['tunn-device-step4-save-fail']);
      expect(roomController.identity!.isHardwareBacked, isFalse);

      roomController.dispose();
    });

    test('keeps verified hardware key active with warning if old device revoke fails', () async {
      final swIdentity = _softwareIdentity();
      final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
      final hw = FakeHardwareKeyService(backing: 'strongbox');
      final roomController = RoomController(
        repo,
        _DynamicRoomClient(
          (relay, identity) async =>
              makeRoom(selfFp: identity.fingerprintSha256),
        ),
        hardwareKeyService: hw,
        generateKeyId: () => 'tunn-device-revoke-warn',
      );
      await roomController.init();

      final mgmt = _ControlledRoomManagementService(
        initialDevices: roomController.room!.devices,
        failRevokeNames: const {'phone-1'},
      );

      final result = await roomController.upgradeToHardwareKey(
        managementService: mgmt,
      );

      expect(result.succeeded, isTrue);
      expect(result.warning, isNotNull);
      expect(result.warning, contains('StrongBox (P-256)'));
      expect(roomController.identity!.isHardwareBacked, isTrue);
      expect(hw.deletedKeyIds, isEmpty);

      roomController.dispose();
    });

    test(
      'clamps 32-char device names and resolves -hw collisions within naming.MaxName',
      () async {
        // 32-character self device name (exact relay naming.MaxName limit).
        const selfName32 = 'a2345678901234567890123456789012';
        expect(selfName32.length, 32);
        // Existing device occupying the first clamped candidate (<29 chars>-hw).
        const collidingHwName = 'a2345678901234567890123456789-hw';
        expect(collidingHwName.length, 32);

        final swIdentity = _softwareIdentity();
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService();
        final roomController = RoomController(
          repo,
          _DynamicRoomClient(
            (relay, identity) async => makeRoom(
              selfFp: identity.fingerprintSha256,
              selfName: selfName32,
              extraDevices: [
                RoomDevice(
                  name: collidingHwName,
                  fingerprint: 'SHA256:existing-collision',
                  isSelf: false,
                  addedAt: DateTime.utc(2026, 3, 13),
                ),
              ],
            ),
          ),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-maxname-1',
        );
        await roomController.init();

        final mgmt = _ControlledRoomManagementService(
          initialDevices: roomController.room!.devices,
        );

        final result = await roomController.upgradeToHardwareKey(
          managementService: mgmt,
        );

        expect(result.succeeded, isTrue);
        expect(result.warning, isNull);
        const expectedTempName = 'a23456789012345678901234567-hw-2';
        expect(expectedTempName.length, 32);
        expect(
          _ControlledRoomManagementService.validRelayName.hasMatch(
            expectedTempName,
          ),
          isTrue,
        );
        expect(mgmt.calls, [
          'add:$expectedTempName',
          'revoke:$selfName32',
          'rename:$expectedTempName->$selfName32',
        ]);
        roomController.dispose();

        // Also verify trailing hyphen stripping when 29th char is a dash.
        const hyphenAt29 = 'a234567890123456789012345678-012';
        expect(hyphenAt29.length, 32);
        final repo2 = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw2 = FakeHardwareKeyService();
        final roomController2 = RoomController(
          repo2,
          _DynamicRoomClient(
            (relay, identity) async => makeRoom(
              selfFp: identity.fingerprintSha256,
              selfName: hyphenAt29,
            ),
          ),
          hardwareKeyService: hw2,
          generateKeyId: () => 'tunn-device-maxname-2',
        );
        await roomController2.init();

        final mgmt2 = _ControlledRoomManagementService(
          initialDevices: roomController2.room!.devices,
        );

        final result2 = await roomController2.upgradeToHardwareKey(
          managementService: mgmt2,
        );
        expect(result2.succeeded, isTrue);
        expect(mgmt2.calls, [
          'add:a234567890123456789012345678-hw',
          'revoke:$hyphenAt29',
          'rename:a234567890123456789012345678-hw->$hyphenAt29',
        ]);
        roomController2.dispose();
      },
    );

    test(
      'restarts active System VPN with new hardware libtunnKeySpec on hardware-key upgrade',
      () async {
        final swIdentity = _softwareIdentity();
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService();
        final roomController = RoomController(
          repo,
          _DynamicRoomClient(
            (relay, identity) async =>
                makeRoom(selfFp: identity.fingerprintSha256),
          ),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-vpn-upgrade',
        );
        await roomController.init();

        // System VPN is active without any running SOCKS5 proxy.
        final vpn = FakeSystemVpnService();
        final browser = BrowserWorkspaceController(
          roomController: roomController,
          systemVpn: vpn,
        );
        roomController.addListener(browser.syncRoom);
        addTearDown(() async {
          roomController.removeListener(browser.syncRoom);
          browser.dispose();
          await vpn.close();
          roomController.dispose();
        });

        browser.syncRoom();
        expect(await browser.toggleVpnMode(true), isNull);
        expect(await browser.selectExitNode('workstation-a'), isNull);
        expect(browser.isSystemVpnActive, isTrue);
        expect(browser.exitNodeName, 'workstation-a');
        expect(vpn.startCalls, hasLength(1));
        expect(vpn.startCalls.single.keyPem, swIdentity.libtunnKeySpec);
        expect(vpn.stopCalls, 0);

        final mgmt = _ControlledRoomManagementService(
          initialDevices: roomController.room!.devices,
        );
        final result = await roomController.upgradeToHardwareKey(
          managementService: mgmt,
        );
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(result.succeeded, isTrue);
        expect(roomController.identity!.isHardwareBacked, isTrue);
        expect(vpn.stopCalls, 1);
        expect(vpn.startCalls, hasLength(2));
        expect(
          vpn.startCalls.last.keyPem,
          roomController.identity!.libtunnKeySpec,
        );
        expect(vpn.startCalls.last.keyPem, contains('tunn-device-vpn-upgrade'));
        expect(
          vpn.startCalls.last.keyPem,
          isNot(contains('BEGIN OPENSSH PRIVATE KEY')),
        );
        expect(vpn.startCalls.last.exitNode, 'workstation-a');
        expect(browser.isSystemVpnActive, isTrue);
        expect(browser.exitNodeName, 'workstation-a');
      },
    );

    test(
      'restarts hydrated cold-start System VPN on hardware-key upgrade without spurious initial restart',
      () async {
        final swIdentity = _softwareIdentity();
        final repo = InMemoryRoomRepository(identity: swIdentity, paired: true);
        final hw = FakeHardwareKeyService();
        final roomController = RoomController(
          repo,
          _DynamicRoomClient(
            (relay, identity) async =>
                makeRoom(selfFp: identity.fingerprintSha256),
          ),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-vpn-hydrated',
        );

        final vpn = FakeSystemVpnService(
          currentState: const SystemVpnSnapshot(
            status: SystemVpnStatus.connected,
            profileInstalled: true,
            exitNodeName: 'workstation-a',
            exitStatus: 'direct-wan',
          ),
        );
        final browser = BrowserWorkspaceController(
          roomController: roomController,
          systemVpn: vpn,
        );
        roomController.addListener(browser.syncRoom);
        addTearDown(() async {
          roomController.removeListener(browser.syncRoom);
          browser.dispose();
          await vpn.close();
          roomController.dispose();
        });

        await Future<void>.delayed(Duration.zero);
        await roomController.init();
        await Future<void>.delayed(Duration.zero);

        // Cold-start hydration + initial room sync must not spuriously restart.
        expect(vpn.stopCalls, 0);
        expect(vpn.startCalls, isEmpty);
        expect(browser.isSystemVpnActive, isTrue);

        final mgmt = _ControlledRoomManagementService(
          initialDevices: roomController.room!.devices,
        );
        final result = await roomController.upgradeToHardwareKey(
          managementService: mgmt,
        );
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(result.succeeded, isTrue);
        expect(vpn.stopCalls, 1);
        expect(vpn.startCalls, hasLength(1));
        expect(
          vpn.startCalls.single.keyPem,
          roomController.identity!.libtunnKeySpec,
        );
        expect(vpn.startCalls.single.exitNode, 'workstation-a');
      },
    );

    test(
      'regenerateIdentity awaits onUnpair before deleting the outgoing hardware key',
      () async {
        final storage = InMemorySecureStorage();
        final kv = MemoryKvStore();
        var seq = 0;
        final hw = FakeHardwareKeyService();
        final repo = SecureRoomRepository(
          storage,
          kv,
          _TrackingSshKeyService(),
          hardwareKeyService: hw,
          generateKeyId: () => 'tunn-device-regen-${++seq}',
        );
        final initial = await repo.createIdentity();
        await repo.savePaired(true);

        final unpairGate = Completer<void>();
        var sawHardwareKeyAliveDuringUnpair = false;
        final roomController = RoomController(
          repo,
          FakeRoomClient(info: makeRoom(selfFp: initial.fingerprintSha256)),
          hardwareKeyService: hw,
          onUnpair: (outgoingIdentity, outgoingRelay) async {
            await unpairGate.future;
            sawHardwareKeyAliveDuringUnpair =
                outgoingIdentity?.hardwareKeyId == 'tunn-device-regen-1' &&
                !hw.deletedKeyIds.contains('tunn-device-regen-1');
          },
        );
        await roomController.init();

        final regenFuture = roomController.regenerateIdentity();
        await Future<void>.delayed(Duration.zero);

        // Outgoing hardware key must not be deleted while onUnpair is still running.
        expect(hw.deletedKeyIds, isEmpty);
        unpairGate.complete();
        await regenFuture;

        expect(sawHardwareKeyAliveDuringUnpair, isTrue);
        expect(hw.deletedKeyIds, ['tunn-device-regen-1']);
        expect(roomController.identity!.hardwareKeyId, 'tunn-device-regen-2');
        roomController.dispose();
      },
    );
  });
}

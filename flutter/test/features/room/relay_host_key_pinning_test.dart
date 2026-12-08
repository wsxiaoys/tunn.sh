import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';

class _RecordingDialBackend implements TunnDialBackend {
  _RecordingDialBackend([this.sessionId = 'd1']);

  final String sessionId;
  final List<Map<String, Object?>> starts = <Map<String, Object?>>[];
  final List<String> stops = <String>[];

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    starts.add({
      'relay': relay,
      'target': target,
      'port': port,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'dartPort': dartPort,
      'dartApi': dartApi,
    });
    return jsonEncode({'id': sessionId});
  }

  @override
  int write(String id, Uint8List data) => 0;

  @override
  void stop(String id) => stops.add(id);

  @override
  void probe(String id) {}

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => '{"error":"unused"}';

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) => '{"ok":false,"error":"unused"}';

  @override
  String resetRelay() => '{"ok":true}';

  @override
  String netcheck(String relay) => '{"error":"unused"}';

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) => '{"error":"unused"}';

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) => '{"error":"unused"}';

  @override
  void roomWatchStop(String id) {}
}

class _FakeTunnDial implements TunnDial {
  final List<TunnDialTarget> targets = <TunnDialTarget>[];

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    targets.add(target);
    return _StubSshSocket();
  }
}

class _StubSshSocket implements SSHSocket {
  final _done = Completer<void>();
  final _in = StreamController<Uint8List>();
  final _out = StreamController<List<int>>();

  @override
  Stream<Uint8List> get stream => _in.stream;

  @override
  StreamSink<List<int>> get sink => _out.sink;

  @override
  Future<void> get done => _done.future;

  @override
  Future<void> close() async {
    if (!_done.isCompleted) _done.complete();
  }

  @override
  void destroy() {
    if (!_done.isCompleted) _done.complete();
  }
}

class _RecordingSocksBackend implements TunnSocksBackend {
  final List<Map<String, String>> starts = <Map<String, String>>[];

  @override
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    starts.add({
      'relay': relay,
      'user': user,
      'keyPem': keyPem,
      'relayHostKey': relayHostKey,
      'nodesJson': nodesJson,
    });
    return '{"addr":"127.0.0.1:54321","user":"u","pass":"p"}';
  }

  @override
  String updateNodes(String addr, String nodesJson) => '{"ok":true}';

  @override
  String reset(String addr) => '{"ok":true}';

  @override
  void stop(String addr) {}
}

class _RecordingWatchHandle implements RoomWatchHandle {
  final _controller = StreamController<String>.broadcast();

  @override
  Stream<String> get lines => _controller.stream;

  @override
  void stop() {
    if (!_controller.isClosed) {
      unawaited(_controller.close());
    }
  }
}

class _RecordingWatchSource implements RoomWatchSource {
  final List<String> relayHostKeys = <String>[];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    relayHostKeys.add(relayHostKey);
    return _RecordingWatchHandle();
  }
}

class _StubNetcheckProbe implements NetcheckProbe {
  @override
  Future<NetcheckResult> run(String relay) async => const NetcheckResult(
    nat: 'cone',
    external: '203.0.113.1:1234',
    relayRtt: Duration(milliseconds: 10),
    relayRegion: 'us',
  );
}

class _RecordingPingProbe implements PingProbe {
  final List<String> relayHostKeys = <String>[];

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) async {
    relayHostKeys.add(relayHostKey);
    return const PingResult(
      target: 'gpu',
      callerNat: 'cone',
      nodeNat: 'cone',
      routes: [],
      verdict: 'ok',
    );
  }
}

void main() {
  const pinnedRelayKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRelayKey123';
  const nodeHostKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestNodeKey456';

  group('RelayConfig hostKey persistence', () {
    test('JSON round-trips hostKey and defaults missing hostKey to empty', () {
      const config = RelayConfig(
        host: 'relay.example.com',
        port: 2222,
        hostKey: pinnedRelayKey,
      );
      final encoded = config.toJson();
      expect(encoded['hostKey'], pinnedRelayKey);

      final decoded = RelayConfig.fromJson(encoded);
      expect(decoded, config);
      expect(decoded.hostKey, pinnedRelayKey);

      final legacy = RelayConfig.fromJson({
        'host': 'relay.example.com',
        'port': 2222,
      });
      expect(legacy.hostKey, '');
      expect(legacy.toJson().containsKey('hostKey'), isFalse);
    });

    test('RoomController.setRelay clears hostKey when host or port changes', () async {
      final repo = InMemoryRoomRepository(
        relay: const RelayConfig(
          host: 'tunn.sh',
          port: 22,
          hostKey: pinnedRelayKey,
        ),
        paired: false,
      );
      final controller = RoomController(repo, FakeRoomClient());
      await controller.init();
      expect(controller.relay.hostKey, pinnedRelayKey);

      // Same host & port without explicit hostKey preserves existing pin.
      await controller.setRelay(const RelayConfig(host: 'tunn.sh', port: 22));
      expect(controller.relay.hostKey, pinnedRelayKey);
      expect(repo.relay.hostKey, pinnedRelayKey);

      // Changing host clears the old relay's hostKey for fresh TOFU.
      await controller.setRelay(
        const RelayConfig(host: 'other.example.com', port: 22),
      );
      expect(controller.relay.hostKey, '');
      expect(repo.relay.hostKey, '');

      // Re-pin on other.example.com, then change port -> clears hostKey.
      await controller.setRelay(
        const RelayConfig(
          host: 'other.example.com',
          port: 22,
          hostKey: pinnedRelayKey,
        ),
      );
      expect(controller.relay.hostKey, pinnedRelayKey);

      await controller.setRelay(
        const RelayConfig(host: 'other.example.com', port: 2222),
      );
      expect(controller.relay.hostKey, '');
      expect(repo.relay.hostKey, '');
    });
  });

  group('RoomController TOFU + NativeRoomClient', () {
    test('TOFU persists relay_host_key and passes it on subsequent fetches', () async {
      final seenRelayHostKeys = <String>[];
      final nativeClient = NativeRoomClient(
        invoke: ({
          required String relay,
          required String user,
          required String keyPem,
          required String relayHostKey,
        }) async {
          seenRelayHostKeys.add(relayHostKey);
          return jsonEncode({
            'output': jsonEncode({
              'room': 'ab12',
              'self': 'meng',
              'nodes': [
                {
                  'name': 'gpu',
                  'online': true,
                  'host_key': nodeHostKey,
                },
              ],
            }),
            'relay_host_key': pinnedRelayKey,
          });
        },
      );

      final repo = InMemoryRoomRepository(paired: true);
      final controller = RoomController(repo, nativeClient);

      // First fetch: TOFU (empty relayHostKey) -> persists pinnedRelayKey.
      await controller.init();
      expect(seenRelayHostKeys, ['']);
      expect(controller.relay.hostKey, pinnedRelayKey);
      expect(repo.relay.hostKey, pinnedRelayKey);
      expect(controller.relayHost.hostKey, pinnedRelayKey);
      expect(
        controller.hostFor(controller.room!.nodes.single).hostKey,
        nodeHostKey,
      );

      // Subsequent fetch: passes the pinned relayHostKey.
      await controller.refresh();
      expect(seenRelayHostKeys, ['', pinnedRelayKey]);
    });

    test('formatSshHostKeyFingerprint computes SHA256 fingerprint and handles fallbacks', () {
      final blob = Uint8List.fromList([1, 2, 3, 4, 5, 6, 7, 8]);
      final expectedDigest = base64Encode(
        sha256.convert(blob).bytes,
      ).replaceAll('=', '');
      final line = 'ssh-ed25519 ${base64Encode(blob)} relay@tunn.sh';

      expect(formatSshHostKeyFingerprint(line), 'SHA256:$expectedDigest');
      expect(formatSshHostKeyFingerprint(''), '');
      expect(formatSshHostKeyFingerprint('   '), '');
      expect(
        formatSshHostKeyFingerprint('ssh-ed25519 not-valid-base64!'),
        'ssh-ed25519 not-valid-base64!',
      );
    });

    test('isRelayHostKeyMismatchError matches mismatch messages case-insensitively', () {
      expect(
        isRelayHostKeyMismatchError('ssh: handshake failed: ssh: host key mismatch'),
        isTrue,
      );
      expect(
        isRelayHostKeyMismatchError('knownhosts: key mismatch'),
        isTrue,
      );
      expect(
        isRelayHostKeyMismatchError('Host key verification failed.'),
        isTrue,
      );
      expect(
        isRelayHostKeyMismatchError('HOSTKEY MISMATCH from relay'),
        isTrue,
      );

      expect(isRelayHostKeyMismatchError(null), isFalse);
      expect(isRelayHostKeyMismatchError(''), isFalse);
      expect(isRelayHostKeyMismatchError('connection refused'), isFalse);
      expect(isRelayHostKeyMismatchError('permission denied (publickey)'), isFalse);
    });

    test('isHostKeyMismatch requires both a pinned hostKey and a mismatch error', () async {
      final mismatchError = const AppFailure(
        'The relay refused the room request.',
        'ssh: handshake failed: knownhosts: key mismatch',
      );
      final unrelatedError = const AppFailure(
        'The relay refused the room request.',
        'connection timed out',
      );

      // Pinned key + mismatch error -> true.
      final pinnedRepo = InMemoryRoomRepository(
        relay: const RelayConfig(hostKey: pinnedRelayKey),
        paired: true,
      );
      final client = FakeRoomClient(error: mismatchError);
      final controller = RoomController(pinnedRepo, client);
      await controller.init();
      expect(controller.status, RoomStatus.error);
      expect(controller.isHostKeyMismatch, isTrue);

      // Pinned key + unrelated error -> false.
      client.error = unrelatedError;
      await controller.refresh();
      expect(controller.status, RoomStatus.error);
      expect(controller.isHostKeyMismatch, isFalse);

      // Empty hostKey + mismatch error -> false.
      final unpinnedRepo = InMemoryRoomRepository(
        relay: const RelayConfig(hostKey: ''),
        paired: true,
      );
      final unpinnedController = RoomController(
        unpinnedRepo,
        FakeRoomClient(error: mismatchError),
      );
      await unpinnedController.init();
      expect(unpinnedController.status, RoomStatus.error);
      expect(unpinnedController.isHostKeyMismatch, isFalse);
    });

    test('clearRelayHostKey clears & persists hostKey, refreshes, and re-pins via TOFU', () async {
      const rotatedRelayKey =
          'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRotatedKey7890';
      final seenRelayHostKeys = <String>[];
      final nativeClient = NativeRoomClient(
        invoke: ({
          required String relay,
          required String user,
          required String keyPem,
          required String relayHostKey,
        }) async {
          seenRelayHostKeys.add(relayHostKey);
          if (relayHostKey == pinnedRelayKey) {
            return jsonEncode({
              'error': 'ssh: handshake failed: knownhosts: key mismatch',
            });
          }
          return jsonEncode({
            'output': jsonEncode({
              'room': 'ab12',
              'self': 'meng',
              'nodes': [
                {'name': 'gpu', 'online': true, 'host_key': nodeHostKey},
              ],
            }),
            'relay_host_key': rotatedRelayKey,
          });
        },
      );

      final repo = InMemoryRoomRepository(
        relay: const RelayConfig(hostKey: pinnedRelayKey),
        paired: true,
      );
      final controller = RoomController(repo, nativeClient);

      // Initial fetch fails with host-key mismatch against the old pinned key.
      await controller.init();
      expect(controller.status, RoomStatus.error);
      expect(controller.isHostKeyMismatch, isTrue);
      expect(seenRelayHostKeys, [pinnedRelayKey]);

      // Track that hostKey is cleared and saved before refresh completes.
      var observedCleared = false;
      controller.addListener(() {
        if (controller.relay.hostKey.isEmpty) {
          observedCleared = true;
        }
      });

      // Clearing the host key resets to '', refreshes with TOFU, and pins rotatedRelayKey.
      await controller.clearRelayHostKey();
      expect(observedCleared, isTrue);
      expect(seenRelayHostKeys, [pinnedRelayKey, '']);
      expect(controller.status, RoomStatus.ready);
      expect(controller.isHostKeyMismatch, isFalse);
      expect(controller.relay.hostKey, rotatedRelayKey);
      expect(repo.relay.hostKey, rotatedRelayKey);
    });
  });

  group('NativeTunnDial + SshClientFactory host-key pinning', () {
    test('NativeTunnDial forwards target.relayHostKey to backend.start', () async {
      final backend = _RecordingDialBackend('d-pin-1');
      final dial = NativeTunnDial(backend, dartApi: nullptr);

      final socket = await dial.connect(
        const TunnDialTarget(
          relay: 'tunn.sh',
          relayPort: 22,
          target: 'gpu.tunn',
          relayHostKey: pinnedRelayKey,
        ),
        keyPem: 'TEST-KEY-PEM',
        timeout: const Duration(seconds: 5),
      );
      await socket.close();

      expect(backend.starts, hasLength(1));
      expect(backend.starts.single['relayHostKey'], pinnedRelayKey);
      expect(backend.stops, ['d-pin-1']);
    });

    test('SshClientFactory forwards relay.hostKey to TunnDialTarget', () async {
      final fakeDial = _FakeTunnDial();
      final factory = SshClientFactory(
        tunnDial: fakeDial,
        resolveBastionHost: (_) => const RoomTarget(
          id: roomRelayHostId,
          name: 'tunn.sh',
          host: 'tunn.sh',
          port: 22,
          privateKey: 'TEST-KEY',
          hostKey: pinnedRelayKey,
        ),
      );

      final socket = await factory.tunnDialForTesting(
        const RoomTarget(
          id: 'tunn.room.node.gpu',
          name: 'gpu',
          host: 'gpu.tunn',
          port: 22,
          privateKey: 'TEST-KEY',
          bastionHostId: roomRelayHostId,
          hostKey: nodeHostKey,
        ),
      );
      expect(socket, isNotNull);
      expect(fakeDial.targets, hasLength(1));
      expect(fakeDial.targets.single.relayHostKey, pinnedRelayKey);
    });

    test('verifySshHostKey accepts matching key and rejects mismatch', () {
      final keyBlob = Uint8List.fromList([1, 2, 3, 4, 5, 6, 7, 8, 9, 10]);
      final fp = Uint8List.fromList(md5.convert(keyBlob).bytes);
      final wrongFp = Uint8List.fromList(
        md5.convert(Uint8List.fromList([9, 9, 9])).bytes,
      );
      final ed25519Line = 'ssh-ed25519 ${base64Encode(keyBlob)} comment';
      final rsaLine = 'ssh-rsa ${base64Encode(keyBlob)}';

      // Empty expected key (unpinned/legacy) accepts.
      expect(verifySshHostKey('', 'ssh-ed25519', fp), isTrue);

      // Matching type + fingerprint accepts.
      expect(verifySshHostKey(ed25519Line, 'ssh-ed25519', fp), isTrue);

      // RSA key accepts rsa-sha2-256 / rsa-sha2-512 negotiated types.
      expect(verifySshHostKey(rsaLine, 'ssh-rsa', fp), isTrue);
      expect(verifySshHostKey(rsaLine, 'rsa-sha2-256', fp), isTrue);
      expect(verifySshHostKey(rsaLine, 'rsa-sha2-512', fp), isTrue);

      // Mismatched fingerprint rejects.
      expect(verifySshHostKey(ed25519Line, 'ssh-ed25519', wrongFp), isFalse);

      // Mismatched type rejects.
      expect(verifySshHostKey(ed25519Line, 'ssh-rsa', fp), isFalse);

      // Malformed expected key fails closed.
      expect(verifySshHostKey('ssh-ed25519', 'ssh-ed25519', fp), isFalse);
      expect(
        verifySshHostKey('ssh-ed25519 !!!not-base64!!!', 'ssh-ed25519', fp),
        isFalse,
      );
    });
  });

  group('AppShell propagates TOFU relayHostKey', () {
    testWidgets(
      'passes pinned relayHostKey to RoomWatch, TunnSocksProxy, and RoomInfoPage',
      (tester) async {
        final watchSource = _RecordingWatchSource();
        final socksBackend = _RecordingSocksBackend();
        final socksProxy = TunnSocksProxy(socksBackend);
        final pingProbe = _RecordingPingProbe();

        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            relayHostKey: pinnedRelayKey,
            nodes: [
              RoomNode(
                name: 'gpu',
                online: true,
                hostKey: nodeHostKey,
              ),
            ],
          ),
        );
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          client,
        );

        final lockController = AppLockController(AlwaysAuthenticates());
        await lockController.unlock();

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: controller,
              terminalRepository: NoNetworkTerminalRepository(),
              workspaceController: TerminalWorkspaceController(
                NoNetworkTerminalRepository(),
              ),
              themeController: ThemeController(InMemoryThemePreferences()),
              lockController: lockController,
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
              socksProxy: socksProxy,
              roomWatch: watchSource,
              netcheckProbe: _StubNetcheckProbe(),
              pingProbe: pingProbe,
            ),
          ),
        );
        await tester.pumpAndSettle();

        // 1. RoomWatch received the TOFU-pinned relayHostKey.
        expect(controller.relay.hostKey, pinnedRelayKey);
        expect(watchSource.relayHostKeys, contains(pinnedRelayKey));

        // Switch to the Room tab to access Room info and Browser.
        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await tester.pumpAndSettle();

        // 2. Open Room info (tap room header card) and ping the node -> PingProbe receives pinned key.
        await tester.tap(find.text('ab12'));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('room-info-ping-gpu')));
        await tester.pumpAndSettle();
        expect(pingProbe.relayHostKeys, [pinnedRelayKey]);

        // Pop Room info back to Room tab.
        await tester.pageBack();
        await tester.pumpAndSettle();

        // 3. Switch to Browser tab and open a page -> TunnSocksProxy.start receives pinned key.
        await tester.tap(find.byKey(const ValueKey('nav-tab-browser')));
        await tester.pumpAndSettle();
        await tester.enterText(
          find.byKey(const ValueKey('browser-hub-address-input')),
          'gpu:3000',
        );
        await tester.testTextInput.receiveAction(TextInputAction.go);
        await tester.pumpAndSettle();
        expect(socksBackend.starts, hasLength(1));
        expect(socksBackend.starts.single['relayHostKey'], pinnedRelayKey);
      },
    );
  });
}

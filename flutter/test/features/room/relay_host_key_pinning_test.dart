import 'dart:convert';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/data/native_dial_probe.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import 'room_widget_test_support.dart';

void main() {
  const pinnedRelayKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestRelayKey123';
  const rotatedRelayKey =
      'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIRotatedKey7890';
  const nodeHostKey = 'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAITestNodeKey456';

  group('RelayConfig hostKey persistence & helpers', () {
    test(
      'JSON round-trips hostKey, defaults missing to empty, and setRelay clears pin on host/port change',
      () async {
        const config = RelayConfig(
          host: 'relay.example.com',
          port: 2222,
          hostKey: pinnedRelayKey,
        );
        expect(RelayConfig.fromJson(config.toJson()), config);
        final legacy = RelayConfig.fromJson({
          'host': 'relay.example.com',
          'port': 2222,
        });
        expect(legacy.hostKey, '');
        expect(legacy.toJson().containsKey('hostKey'), isFalse);

        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedRelayKey),
          paired: false,
        );
        final controller = RoomController(repo, FakeRoomClient());
        addTearDown(controller.dispose);
        await controller.init();

        // Same host & port preserves existing pin.
        await controller.setRelay(const RelayConfig());
        expect(controller.relay.hostKey, pinnedRelayKey);

        // Changing host clears old pin.
        await controller.setRelay(const RelayConfig(host: 'other.example.com'));
        expect(controller.relay.hostKey, '');

        // Re-pin then change port -> clears pin.
        await controller.setRelay(
          const RelayConfig(
            host: 'other.example.com',
            hostKey: pinnedRelayKey,
          ),
        );
        await controller.setRelay(
          const RelayConfig(host: 'other.example.com', port: 2222),
        );
        expect(controller.relay.hostKey, '');
        expect(repo.relay.hostKey, '');
      },
    );

    test(
      'formatSshHostKeyFingerprint and isRelayHostKeyMismatchError handle valid and edge inputs',
      () {
        final blob = Uint8List.fromList([1, 2, 3, 4, 5, 6, 7, 8]);
        final expectedDigest = base64Encode(
          sha256.convert(blob).bytes,
        ).replaceAll('=', '');
        expect(
          formatSshHostKeyFingerprint(
            'ssh-ed25519 ${base64Encode(blob)} relay@tunn.sh',
          ),
          'SHA256:$expectedDigest',
        );
        expect(formatSshHostKeyFingerprint(''), '');
        expect(formatSshHostKeyFingerprint('   '), '');
        expect(
          formatSshHostKeyFingerprint('ssh-ed25519 not-valid-base64!'),
          'ssh-ed25519 not-valid-base64!',
        );

        for (final msg in [
          'ssh: handshake failed: ssh: host key mismatch',
          'knownhosts: key mismatch',
          'Host key verification failed.',
          'HOSTKEY MISMATCH from relay',
        ]) {
          expect(isRelayHostKeyMismatchError(msg), isTrue, reason: msg);
        }
        for (final msg in [
          null,
          '',
          'connection refused',
          'permission denied (publickey)',
        ]) {
          expect(isRelayHostKeyMismatchError(msg), isFalse, reason: '$msg');
        }
      },
    );
  });

  group('RoomController TOFU, mismatch detection, and NativeTunnDial pinning', () {
    test(
      'TOFU persists relay_host_key, passes it on subsequent fetches, and clearRelayHostKey re-pins rotated key',
      () async {
        final seen = <String>[];
        var shouldRotate = false;
        final nativeClient = NativeRoomClient(
          invoke: ({
            required String relay,
            required String keyPem,
            required String relayHostKey,
          }) async {
            seen.add(relayHostKey);
            if (shouldRotate && relayHostKey == pinnedRelayKey) {
              return jsonEncode({
                'error': 'ssh: handshake failed: knownhosts: key mismatch',
              });
            }
            return jsonEncode({
              'output': jsonEncode({
                'room': 'ab12',
                'self': 'meng',
                'nodes': [
                  {
                    'name': 'gpu',
                    'status': 'online',
                    'host_key': nodeHostKey,
                  },
                ],
              }),
              'relay_host_key': shouldRotate ? rotatedRelayKey : pinnedRelayKey,
            });
          },
        );

        final repo = InMemoryRoomRepository(paired: true);
        final controller = RoomController(repo, nativeClient);
        addTearDown(controller.dispose);

        await controller.init();
        expect(seen, ['']);
        expect(controller.relay.hostKey, pinnedRelayKey);
        final nodeTarget = controller.hostFor(controller.room!.nodes.single);
        expect(nodeTarget.relayHostKey, pinnedRelayKey);
        expect(nodeTarget.hostKey, nodeHostKey);

        await controller.refresh();
        expect(seen, ['', pinnedRelayKey]);

        // Rotate server key -> mismatch fails closed; clearRelayHostKey clears & re-pins.
        shouldRotate = true;
        await controller.refresh();
        expect(controller.status, RoomStatus.error);
        expect(controller.isHostKeyMismatch, isTrue);

        var observedCleared = false;
        controller.addListener(() {
          if (controller.relay.hostKey.isEmpty) observedCleared = true;
        });
        await controller.clearRelayHostKey();
        expect(observedCleared, isTrue);
        expect(controller.status, RoomStatus.ready);
        expect(controller.isHostKeyMismatch, isFalse);
        expect(controller.relay.hostKey, rotatedRelayKey);
        expect(repo.relay.hostKey, rotatedRelayKey);
      },
    );

    test(
      'isHostKeyMismatch requires both pinned hostKey and mismatch error, and NativeTunnDial forwards relayHostKey',
      () async {
        const mismatch = AppFailure(
          'Relay refused.',
          'ssh: handshake failed: knownhosts: key mismatch',
        );
        const unrelated = AppFailure('Relay refused.', 'connection timed out');

        final client = FakeRoomClient(error: mismatch);
        final pinnedCtrl = await createReadyRoomController(
          relay: const RelayConfig(hostKey: pinnedRelayKey),
          client: client,
        );
        expect(pinnedCtrl.isHostKeyMismatch, isTrue);

        client.error = unrelated;
        await pinnedCtrl.refresh();
        expect(pinnedCtrl.isHostKeyMismatch, isFalse);

        final unpinnedCtrl = await createReadyRoomController(
          client: FakeRoomClient(error: mismatch),
        );
        expect(unpinnedCtrl.isHostKeyMismatch, isFalse);

        final sshBackend = FakeTunnSshBackend(connectReply: '{"id":301}');
        final probeSession = await NativeDialProbe(
          sshBackend,
          dartApi: nullptr,
        ).connect(
          relayHost: 'tunn.sh',
          relayPort: 22,
          targetNode: 'gpu.tunn',
          keyPem: 'TEST-KEY-PEM',
          relayHostKey: pinnedRelayKey,
          timeout: const Duration(seconds: 5),
        );
        await probeSession.close();
        expect(
          sshBackend.connectCalls.single.request['relay_host_key'],
          pinnedRelayKey,
        );
        expect(sshBackend.closes, [301]);
      },
    );
  });

  group('UI host-key propagation & reset recovery', () {
    testWidgets(
      'AppShell passes TOFU-pinned relayHostKey to RoomWatch, PingProbe, and TunnSocksProxy',
      (tester) async {
        final watchSource = FakeRoomWatchSource();
        final socksBackend = FakeSocksBackend();
        final socksProxy = TunnSocksProxy(socksBackend);
        final pingProbe = FakePingProbe();
        final controller = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              relayHostKey: pinnedRelayKey,
              nodes: [
                RoomNode(
                  name: 'gpu',
                  status: NodeStatus.online,
                  hostKey: nodeHostKey,
                ),
              ],
            ),
          ),
        );
        addTearDown(controller.dispose);

        await mountAppShell(
          tester,
          roomController: controller,
          socksProxy: socksProxy,
          roomWatch: watchSource,
          netcheckProbe: FakeNetcheckProbe(),
          pingProbe: pingProbe,
        );
        expect(watchSource.relayHostKeys, contains(pinnedRelayKey));

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('room-appbar-title')));
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('members-overflow-menu')));
        await settleAppShell(tester);
        await tester.tap(
          find.byKey(const ValueKey('members-overflow-network-diagnostics')),
        );
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('room-info-ping-gpu')));
        await settleAppShell(tester);
        expect(pingProbe.relayHostKeys, [pinnedRelayKey]);

        await tester.pageBack();
        await settleAppShell(tester);
        await tester.pageBack();
        await settleAppShell(tester);
        await tester.tap(find.byKey(const ValueKey('nav-tab-web')));
        await settleAppShell(tester);
        await tester.enterText(
          find.byKey(const ValueKey('room-web-address-input')),
          'gpu:3000',
        );
        await tester.testTextInput.receiveAction(TextInputAction.go);
        await settleAppShell(tester);
        expect(socksBackend.starts.single['relayHostKey'], pinnedRelayKey);
      },
    );

    testWidgets(
      'NetworkDiagnosticsPage shows/hides relay host key row and resets pin after confirmation',
      (tester) async {
        final repo = InMemoryRoomRepository(
          relay: const RelayConfig(hostKey: pinnedRelayKey),
          paired: true,
        );
        final client = FakeRoomClient(
          info: const RoomInfo(
            room: 'ab12',
            self: 'meng',
            relayHostKey: rotatedRelayKey,
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          ),
        );
        final controller = await createReadyRoomController(
          repository: repo,
          client: client,
        );

        await tester.pumpWidget(wrapNetworkDiagnosticsPage(controller));
        await tester.pumpAndSettle();

        expect(
          find.text(formatSshHostKeyFingerprint(pinnedRelayKey)),
          findsOneWidget,
        );
        final resetBtn = find.byKey(
          const ValueKey('room-info-relay-host-key-reset'),
        );

        // Cancel leaves pin untouched.
        await tester.tap(resetBtn);
        await tester.pumpAndSettle();
        await tester.tap(find.text('Cancel'));
        await tester.pumpAndSettle();
        expect(controller.relay.hostKey, pinnedRelayKey);
        expect(client.fetchCount, 1);

        // Confirm clears & re-pins rotated key.
        await tester.tap(resetBtn);
        await tester.pumpAndSettle();
        await tester.tap(find.widgetWithText(FilledButton, 'Reset'));
        await tester.pumpAndSettle();
        expect(controller.relay.hostKey, rotatedRelayKey);
        expect(
          find.text(formatSshHostKeyFingerprint(rotatedRelayKey)),
          findsOneWidget,
        );

        // Empty hostKey hides the row.
        final unpinned = await createReadyRoomController(
          nodes: const [RoomNode(name: 'laptop', status: NodeStatus.online)],
        );
        await tester.pumpWidget(wrapNetworkDiagnosticsPage(unpinned));
        await tester.pumpAndSettle();
        expect(
          find.byKey(const ValueKey('room-info-relay-host-key')),
          findsNothing,
        );
      },
    );

    testWidgets(
      'RoomPage & InboxPage error views show Reset host key only on mismatch and recover after confirmation',
      (tester) async {
        final client = FakeRoomClient(
          error: const AppFailure(
            'The relay refused the room request.',
            'ssh: handshake failed: knownhosts: key mismatch',
          ),
        );
        final controller = await createReadyRoomController(
          relay: const RelayConfig(hostKey: pinnedRelayKey),
          client: client,
        );

        // InboxPage shows reset on mismatch, hides on unrelated error.
        await tester.pumpWidget(wrapInboxPage(controller));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-error-host-key-hint')),
          findsOneWidget,
        );
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsOneWidget,
        );

        client.error = const AppFailure('Network unreachable.');
        await controller.refresh();
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsNothing,
        );

        // RoomPage hides reset on unrelated error, shows on mismatch, and recovers on confirm.
        await tester.pumpWidget(wrapRoomPage(controller));
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsNothing,
        );

        client.error = const AppFailure(
          'Relay refused.',
          'Host key verification failed',
        );
        await controller.refresh();
        await tester.pump();
        expect(
          find.byKey(const ValueKey('room-error-reset-host-key')),
          findsOneWidget,
        );

        client
          ..error = null
          ..info = const RoomInfo(
            room: 'ab12',
            self: 'meng',
            relayHostKey: rotatedRelayKey,
            nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
          );
        await tester.tap(
          find.byKey(const ValueKey('room-error-reset-host-key')),
        );
        await tester.pumpAndSettle();
        await tester.tap(find.widgetWithText(FilledButton, 'Reset'));
        await tester.pumpAndSettle();
        expect(controller.status, RoomStatus.ready);
        expect(controller.relay.hostKey, rotatedRelayKey);
      },
    );
  });
}

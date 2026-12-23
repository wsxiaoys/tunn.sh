import 'dart:convert';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/data/native_room_management_service.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../../support/room_doubles.dart';

final DateTime _now = DateTime.utc(2026, 12, 20, 12);

String _okEnvelope(Map<String, Object?> stdoutJson) =>
    jsonEncode({'ok': true, 'stdout': jsonEncode(stdoutJson)});

String _errEnvelope(String message) =>
    jsonEncode({'ok': false, 'error': message});

Future<({RoomController controller, InMemoryRoomRepository repo})>
_makeReadyRoom({
  String roomId = 'calm-otter-42',
  List<RoomNode> nodes = const <RoomNode>[],
  List<RoomDevice> devices = const <RoomDevice>[],
}) async {
  final repo = InMemoryRoomRepository(
    paired: true,
    relay: const RelayConfig(
      host: 'relay.test',
      hostKey: 'ssh-ed25519 AAAA pin',
    ),
  );
  final client = FakeRoomClient(
    info: RoomInfo(
      room: roomId,
      self: 'phone-1',
      nodes: nodes,
      devices: devices,
    ),
  );
  final controller = RoomController(repo, client);
  await controller.init();
  return (controller: controller, repo: repo);
}

void main() {
  group('NativeRoomManagementService', () {
    test('sends exact control-plane commands and passes relay/identity args', () async {
      final setup = await _makeReadyRoom(
        nodes: const [
          RoomNode(name: 'workstation-a', status: NodeStatus.online),
        ],
        devices: [
          RoomDevice(
            name: 'phone-1',
            fingerprint: 'SHA256:self',
            isSelf: true,
            addedAt: DateTime.utc(2026, 12, 1),
          ),
        ],
      );
      addTearDown(setup.controller.dispose);

      final commands = <String>[];
      final relays = <String>[];
      final users = <String>[];
      final hostKeys = <String>[];
      final responses = <String>[
        _okEnvelope({'room': 'new-room-99', 'self': 'phone-1', 'rev': 1}),
        _okEnvelope({
          'secret': 'sec-node-1',
          'kind': 'node',
          'code': 'K7QW2-9XM4T',
          'command': 'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
          'expires_at': '2026-12-20T12:10:00Z',
        }),
        _okEnvelope({
          'secret': 'sec-node-1',
          'kind': 'node',
          'state': 'waiting',
          'expires_at': '2026-12-20T12:10:00Z',
        }),
        _okEnvelope({
          'kind': 'node',
          'name': 'auto-node',
          'fingerprint': 'SHA256:nodefp',
        }),
        _okEnvelope({
          'secret': 'sec-node-2',
          'kind': 'node',
          'code': 'A1BC2-3DE4F',
          'command': 'ssh tunn.sh connect --code A1BC2-3DE4F | sh',
          'expires_at': '2026-12-20T12:10:00Z',
        }),
        _okEnvelope({
          'kind': 'node',
          'name': 'workstation-a',
          'fingerprint': 'SHA256:nodefp2',
        }),
        _okEnvelope({
          'secret': 'sec-dev-1',
          'kind': 'device',
          'link': 'https://app.tunn.sh/#t=dev-token-1',
          'expires_at': '2026-12-20T12:05:00Z',
        }),
        _okEnvelope({'secret': 'sec-dev-1', 'state': 'denied'}),
        _okEnvelope({
          'secret': 'sec-dev-2',
          'kind': 'device',
          'link': 'https://app.tunn.sh/#t=dev-token-2',
          'expires_at': '2026-12-20T12:05:00Z',
        }),
        _okEnvelope({'secret': 'sec-dev-2', 'state': 'canceled'}),
        _okEnvelope({'name': 'workstation-a', 'restricted': true}),
        _okEnvelope({'name': 'workstation-a', 'restricted': false}),
        _okEnvelope({'name': 'workstation-a', 'note': ''}),
        _okEnvelope({'name': 'workstation-a', 'note': 'primary dev box'}),
        _okEnvelope({'name': 'workstation-b'}),
        _okEnvelope({'revoked': 'workstation-b'}),
        _okEnvelope({
          'name': 'laptop',
          'fingerprint': 'SHA256:laptopfp',
          'self': false,
          'added': '2026-12-20T12:00:00Z',
        }),
        _okEnvelope({'name': 'laptop-pro'}),
        _okEnvelope({'revoked': 'laptop-pro'}),
        _okEnvelope({'room': 'calm-otter-42', 'closed': true}),
      ];

      var idx = 0;
      final service = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => _now,
        invoke: ({
          required relay,
          required user,
          required keyPem,
          required relayHostKey,
          required cmd,
        }) async {
          relays.add(relay);
          users.add(user);
          hostKeys.add(relayHostKey);
          commands.add(cmd);
          return responses[idx++];
        },
      );

      // listNodes / listDevices read from RoomController and never run a command.
      expect((await service.listNodes()).map((n) => n.name), ['workstation-a']);
      expect((await service.listDevices()).map((d) => d.name), ['phone-1']);
      expect(commands, isEmpty);

      // room create
      expect(await service.createRoom(), 'new-room-99');

      // node invite create + status + approve (empty name + restricted)
      final nodeInvite1 = await service.startInvite(InviteKind.node);
      expect(nodeInvite1.secret, 'sec-node-1');
      expect(nodeInvite1.kind, InviteKind.node);
      expect(nodeInvite1.code, 'K7QW2-9XM4T');
      expect(
        nodeInvite1.commandOrLink,
        'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
      );
      expect(nodeInvite1.expiresAt, DateTime.utc(2026, 12, 20, 12, 10));
      expect(setup.repo.activeInvite, nodeInvite1);

      final waitingStatus = await service.pollInviteStatus('sec-node-1');
      expect(waitingStatus.state, InviteState.waiting);
      expect(setup.repo.activeInvite, nodeInvite1);

      await service.approveInvite(name: '', restricted: true);
      expect(setup.repo.activeInvite, isNull);

      // second node invite + approve with name
      await service.startInvite(InviteKind.node);
      await service.approveInvite(name: 'workstation-a');

      // device invite + deny
      final devInvite1 = await service.startInvite(InviteKind.device);
      expect(devInvite1.secret, 'sec-dev-1');
      expect(devInvite1.kind, InviteKind.device);
      expect(devInvite1.code, isEmpty);
      expect(devInvite1.commandOrLink, 'https://app.tunn.sh/#t=dev-token-1');
      await service.denyInvite();
      expect(setup.repo.activeInvite, isNull);

      // device invite + cancel
      await service.startInvite(InviteKind.device);
      await service.cancelInvite();
      expect(setup.repo.activeInvite, isNull);

      // node edits & revoke
      await service.setNodeRestricted('workstation-a', true);
      await service.setNodeRestricted('workstation-a', false);
      await service.editNodeNote(name: 'workstation-a', note: '');
      await service.editNodeNote(name: 'workstation-a', note: 'primary dev box');
      await service.renameNode(
        oldName: 'workstation-a',
        newName: 'workstation-b',
      );
      await service.revokeNode('workstation-b');

      // device add, edit, revoke
      final added = await service.addSshKey(
        publicKey: 'ssh-ed25519 AAAA… comment',
        name: 'laptop',
      );
      expect(added.name, 'laptop');
      expect(added.fingerprint, 'SHA256:laptopfp');
      expect(added.isSelf, isFalse);
      expect(added.addedAt, DateTime.utc(2026, 12, 20, 12));
      await service.renameDevice(oldName: 'laptop', newName: 'laptop-pro');
      await service.revokeDevice('laptop-pro');

      // close room wipes local cache/paired/invite
      await service.closeRoom('calm-otter-42');
      expect(setup.repo.cachedRoom, isNull);
      expect(setup.repo.paired, isFalse);
      expect(setup.repo.activeInvite, isNull);

      expect(commands, [
        'room create --json',
        'invite create --kind node --json',
        'invite status sec-node-1 --json',
        'invite approve sec-node-1 --restricted --json',
        'invite create --kind node --json',
        'invite approve sec-node-2 --name workstation-a --json',
        'invite create --kind device --json',
        'invite deny sec-dev-1 --json',
        'invite create --kind device --json',
        'invite cancel sec-dev-2 --json',
        'node edit workstation-a --restricted=true --json',
        'node edit workstation-a --restricted=false --json',
        'node edit workstation-a --note "" --json',
        'node edit workstation-a --note "primary dev box" --json',
        'node edit workstation-a --name workstation-b --json',
        'node revoke workstation-b --json',
        'device add --key "ssh-ed25519 AAAA… comment" --name laptop --json',
        'device edit laptop --name laptop-pro --json',
        'device revoke laptop-pro --json',
        'room close --confirm calm-otter-42 --json',
      ]);
      expect(relays.every((r) => r == 'relay.test:22'), isTrue);
      expect(users.every((u) => u == 'tunn.sh'), isTrue);
      expect(hostKeys.every((k) => k == 'ssh-ed25519 AAAA pin'), isTrue);
    });

    test('parses all invite status states and clears persisted invite on terminal states', () async {
      final setup = await _makeReadyRoom();
      addTearDown(setup.controller.dispose);

      late Map<String, Object?> nextReply;
      final service = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => _now,
        invoke: ({
          required relay,
          required user,
          required keyPem,
          required relayHostKey,
          required cmd,
        }) async => _okEnvelope(nextReply),
      );

      final active = ActiveInvite(
        secret: 'sec-1',
        kind: InviteKind.node,
        code: 'ABCD',
        commandOrLink: 'ssh tunn.sh connect --code ABCD | sh',
        expiresAt: _now.add(const Duration(minutes: 5)),
      );

      // pending with claim
      setup.repo.activeInvite = active;
      nextReply = {
        'secret': 'sec-1',
        'kind': 'node',
        'state': 'pending',
        'expires_at': '2026-12-20T12:05:00Z',
        'claim': {'fingerprint': 'SHA256:claimfp', 'label': 'gpu-box'},
      };
      final pending = await service.pollInviteStatus('sec-1');
      expect(pending.state, InviteState.pending);
      expect(pending.claim?.fingerprint, 'SHA256:claimfp');
      expect(pending.claim?.label, 'gpu-box');
      expect(setup.repo.activeInvite, isNotNull);

      for (final terminal in ['approved', 'denied', 'canceled', 'expired']) {
        setup.repo.activeInvite = active;
        nextReply = {
          'secret': 'sec-1',
          'kind': 'node',
          'state': terminal,
          if (terminal == 'approved') 'name': 'gpu-box',
        };
        final status = await service.pollInviteStatus('sec-1');
        expect(status.state.name, terminal);
        if (terminal == 'approved') {
          expect(status.name, 'gpu-box');
        }
        expect(setup.repo.activeInvite, isNull);
      }
    });

    test('surfaces ok:false and malformed replies as AppFailure', () async {
      final setup = await _makeReadyRoom();
      addTearDown(setup.controller.dispose);

      String? reply;
      final service = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => _now,
        invoke: ({
          required relay,
          required user,
          required keyPem,
          required relayHostKey,
          required cmd,
        }) async => reply,
      );

      reply = _errEnvelope('tunn.sh: cannot revoke the last device');
      await expectLater(
        () => service.revokeDevice('phone-1'),
        throwsA(
          isA<AppFailure>().having(
            (e) => e.cause,
            'cause',
            'tunn.sh: cannot revoke the last device',
          ),
        ),
      );

      reply = 'not-json-at-all';
      await expectLater(
        service.createRoom,
        throwsA(isA<AppFailure>()),
      );

      reply = jsonEncode({'ok': true, 'stdout': '{broken'});
      await expectLater(
        service.createRoom,
        throwsA(isA<AppFailure>()),
      );

      reply = _okEnvelope({'state': 'bogus-state'});
      await expectLater(
        () => service.pollInviteStatus('sec-1'),
        throwsA(isA<AppFailure>()),
      );

      reply = null;
      await expectLater(
        service.createRoom,
        throwsA(isA<AppFailure>()),
      );
    });

    test('addSshKey omits --name when the optional device name is blank', () async {
      final setup = await _makeReadyRoom();
      addTearDown(setup.controller.dispose);

      final commands = <String>[];
      final service = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => _now,
        invoke: ({
          required relay,
          required user,
          required keyPem,
          required relayHostKey,
          required cmd,
        }) async {
          commands.add(cmd);
          return _okEnvelope({
            'name': 'auto-device-1',
            'fingerprint': 'SHA256:autofp',
            'self': false,
            'added': '2026-12-20T12:00:00Z',
          });
        },
      );

      final added = await service.addSshKey(
        publicKey: 'ssh-ed25519 AAAA… comment',
        name: '   ',
      );
      expect(added.name, 'auto-device-1');
      expect(commands, ['device add --key "ssh-ed25519 AAAA… comment" --json']);
    });

    test('persists active invite and restores or clears expired invite', () async {
      final setup = await _makeReadyRoom();
      addTearDown(setup.controller.dispose);

      final now = _now;
      final service1 = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => now,
        invoke: ({
          required relay,
          required user,
          required keyPem,
          required relayHostKey,
          required cmd,
        }) async => _okEnvelope({
          'secret': 'sec-persist',
          'kind': 'node',
          'code': 'PERSIST-1',
          'command': 'ssh tunn.sh connect --code PERSIST-1 | sh',
          'expires_at': '2026-12-20T12:05:00Z',
        }),
      );

      final created = await service1.startInvite(InviteKind.node);
      expect(setup.repo.activeInvite, created);

      // New service instance before expiry restores it.
      final service2 = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => now.add(const Duration(minutes: 2)),
      );
      final restored = await service2.restoreActiveInvite();
      expect(restored, created);

      // After expiry, restoreActiveInvite returns null and clears persisted invite.
      final service3 = NativeRoomManagementService(
        roomController: setup.controller,
        repository: setup.repo,
        clock: () => now.add(const Duration(minutes: 5)),
      );
      expect(await service3.restoreActiveInvite(), isNull);
      expect(setup.repo.activeInvite, isNull);
    });
  });
}

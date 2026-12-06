import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  final fixtureFile = File('../internal/proto/testdata/room_info.json');

  test('RoomInfo.fromJson decodes golden fixture (room_info.json)', () {
    final raw = fixtureFile.readAsStringSync();
    final json = jsonDecode(raw) as Map<String, Object?>;
    final info = RoomInfo.fromJson(json);

    expect(info.room, 'calm-otter-42');
    expect(info.self, 'dev');
    expect(info.relayHostKey, isEmpty);
    expect(info.nodes, hasLength(2));

    final n0 = info.nodes[0];
    expect(n0.name, 'workstation-a');
    expect(n0.online, isTrue);
    expect(n0.platform, 'linux/amd64');
    expect(n0.note, 'primary dev box');
    expect(
      n0.hostKey,
      'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBBB',
    );
    expect(n0.shell, 'herdr');
    expect(n0.agents, isEmpty);
    expect(n0.agentsBlob, isNotNull);
    expect(n0.agentsBlob!.ct, 'dGVzdC1jaXBoZXJ0ZXh0');
    expect(n0.agentsBlob!.sig, 'dGVzdC1zaWduYXR1cmU=');
    expect(n0.agentsBlob!.keys, {
      'SHA256:testfingerprint0000000000000000000000000000':
          'dGVzdC1zZWFsZWQtZGVr',
    });

    final n1 = info.nodes[1];
    expect(n1.name, 'build-box');
    expect(n1.online, isFalse);
    expect(n1.platform, isEmpty);
    expect(n1.note, isEmpty);
    expect(n1.hostKey, isEmpty);
    expect(n1.shell, isEmpty);
    expect(n1.agents, isEmpty);
    expect(n1.agentsBlob, isNull);

    // Verify toJson() -> RoomInfo.fromJson round-trip preserves cached fields
    // and intentionally omits live-only agents/blob.
    final roundTripped = RoomInfo.fromJson(info.toJson());
    expect(roundTripped.room, info.room);
    expect(roundTripped.self, info.self);
    expect(roundTripped.relayHostKey, info.relayHostKey);
    expect(roundTripped.nodes, hasLength(2));

    expect(roundTripped.nodes[0].name, n0.name);
    expect(roundTripped.nodes[0].online, n0.online);
    expect(roundTripped.nodes[0].platform, n0.platform);
    expect(roundTripped.nodes[0].note, n0.note);
    expect(roundTripped.nodes[0].hostKey, n0.hostKey);
    expect(roundTripped.nodes[0].shell, n0.shell);
    expect(roundTripped.nodes[0].agents, isEmpty);
    expect(roundTripped.nodes[0].agentsBlob, isNull);

    expect(roundTripped.nodes[1].name, n1.name);
    expect(roundTripped.nodes[1].online, n1.online);
    expect(roundTripped.nodes[1].platform, n1.platform);
    expect(roundTripped.nodes[1].note, n1.note);
    expect(roundTripped.nodes[1].hostKey, n1.hostKey);
    expect(roundTripped.nodes[1].shell, n1.shell);
    expect(roundTripped.nodes[1].agents, isEmpty);
    expect(roundTripped.nodes[1].agentsBlob, isNull);
  });
}

import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed;
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';

Uint8List _hexDecode(String hex) {
  final out = Uint8List(hex.length ~/ 2);
  for (var i = 0; i < out.length; i++) {
    out[i] = int.parse(hex.substring(i * 2, i * 2 + 2), radix: 16);
  }
  return out;
}

String _openSshAuthorizedKey(Uint8List pub32) {
  const keyType = 'ssh-ed25519';
  final keyTypeBytes = ascii.encode(keyType);
  final out = Uint8List(4 + keyTypeBytes.length + 4 + pub32.length);
  final view = ByteData.sublistView(out);
  view.setUint32(0, keyTypeBytes.length);
  out.setRange(4, 4 + keyTypeBytes.length, keyTypeBytes);
  view.setUint32(4 + keyTypeBytes.length, pub32.length);
  out.setRange(4 + keyTypeBytes.length + 4, out.length, pub32);
  return '$keyType ${base64Encode(out)}';
}

void main() {
  final fixtureFile = File('../testdata/envelopes/vectors.json');
  final fixture =
      jsonDecode(fixtureFile.readAsStringSync()) as Map<String, Object?>;

  final identities = fixture['identities']! as Map<String, Object?>;
  final hostIdentity = identities['host']! as Map<String, Object?>;
  final recipientIdentityMap = identities['recipient']! as Map<String, Object?>;
  final agentsEnvelope = fixture['agents_envelope']! as Map<String, Object?>;
  final firstValid =
      (agentsEnvelope['valid']! as List<Object?>).first!
          as Map<String, Object?>;

  final recipientSeed = _hexDecode(recipientIdentityMap['seed']! as String);
  final roomId = firstValid['room_id']! as String;
  final ct = firstValid['ct']! as String;
  final sig = firstValid['sig']! as String;
  final keys = (firstValid['keys']! as Map<String, Object?>).map(
    (k, v) => MapEntry(k, v! as String),
  );
  final hostKeyLine = hostIdentity['ssh_pub']! as String;

  final recipientSigning = ed.SigningKey.fromSeed(recipientSeed);
  final recipientPub = Uint8List.fromList(
    recipientSigning.verifyKey.asTypedList,
  );
  final recipientSecret64 = Uint8List.fromList(recipientSigning.asTypedList);
  final recipientIdentity = RoomIdentity(
    privateKeyPem: OpenSSHEd25519KeyPair(
      recipientPub,
      recipientSecret64,
      '',
    ).toPem(),
    publicKeyOpenSsh: _openSshAuthorizedKey(recipientPub),
    fingerprintSha256: recipientIdentityMap['fingerprint']! as String,
  );

  BrowserWorkspaceController browserWorkspace() {
    final controller = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Widget wrap(RoomController controller) {
    final ws = TerminalWorkspaceController(NoNetworkTerminalRepository());
    addTearDown(ws.dispose);
    final bws = browserWorkspace();
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        hasOpenWork: () => ws.sessions.isNotEmpty || bws.tabCount > 0,
        palette: AppPalette.catppuccin,
        onOpenTerminal: (_, {String? initialTabId}) {},
        onOpenAppearance: () {},
        onOpenRoomInfo: () {},
        onDisconnect: () {},
      ),
    );
  }

  Future<void> pumpBounded(WidgetTester tester) async {
    for (var i = 0; i < 25; i++) {
      await tester.pump(const Duration(milliseconds: 20));
    }
  }

  testWidgets('renders decrypted agent row from sealed fixture blob', (
    tester,
  ) async {
    final parsed = RoomInfo.fromJson({
      'room': roomId,
      'self': 'me',
      'nodes': [
        {
          'name': 'laptop',
          'online': true,
          'host_key': hostKeyLine,
          'blob': {'ct': ct, 'sig': sig, 'keys': keys},
        },
      ],
    });

    final repository = InMemoryRoomRepository(
      identity: recipientIdentity,
      paired: true,
    );
    final controller = RoomController(
      repository,
      FakeRoomClient(info: parsed),
      agentsDecoder: const CryptoRoomAgentsDecoder(),
    );
    await controller.init();

    await tester.pumpWidget(wrap(controller));
    await pumpBounded(tester);

    final row = find.byKey(const ValueKey('room-agent-row:laptop:pane-1'));
    expect(row, findsOneWidget);
    expect(
      find.descendant(of: row, matching: find.text('fix bug')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: row, matching: find.text('laptop:api')),
      findsOneWidget,
    );
    expect(
      find.descendant(of: row, matching: find.textContaining('/')),
      findsNothing,
    );
  });

  testWidgets('tampered blob fails closed with no agent row and no crash', (
    tester,
  ) async {
    final tamperedCtBytes = Uint8List.fromList(base64Decode(ct));
    tamperedCtBytes[tamperedCtBytes.length - 1] ^= 0xff;
    final parsed = RoomInfo.fromJson({
      'room': roomId,
      'self': 'me',
      'nodes': [
        {
          'name': 'laptop',
          'online': true,
          'host_key': hostKeyLine,
          'blob': {
            'ct': base64Encode(tamperedCtBytes),
            'sig': sig,
            'keys': keys,
          },
        },
      ],
    });

    final repository = InMemoryRoomRepository(
      identity: recipientIdentity,
      paired: true,
    );
    final controller = RoomController(
      repository,
      FakeRoomClient(info: parsed),
      agentsDecoder: const CryptoRoomAgentsDecoder(),
    );
    await controller.init();

    await tester.pumpWidget(wrap(controller));
    await pumpBounded(tester);

    expect(find.text('laptop'), findsOneWidget);
    expect(
      find.byKey(const ValueKey('room-agent-row:laptop:pane-1')),
      findsNothing,
    );
    expect(find.textContaining('fix bug'), findsNothing);
  });
}

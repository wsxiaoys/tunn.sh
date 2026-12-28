import 'dart:convert';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/test_ssh_key.dart';

void main() {
  final fixtureFile = File('../testdata/envelopes/vectors.json');
  final fixture =
      jsonDecode(fixtureFile.readAsStringSync()) as Map<String, Object?>;

  final identities = fixture['identities']! as Map<String, Object?>;
  final hostIdentity = identities['host']! as Map<String, Object?>;
  final agentsEnvelope = fixture['agents_envelope']! as Map<String, Object?>;
  final firstValid =
      (agentsEnvelope['valid']! as List<Object?>).first!
          as Map<String, Object?>;

  final roomId = firstValid['room_id']! as String;
  final hostKeyLine = hostIdentity['ssh_pub']! as String;
  final expectedAgents = (firstValid['expected_agents']! as List<Object?>)
      .cast<Map<String, Object?>>();

  final generated = const TestSshKeyService().generateEd25519();
  final recipientIdentity = RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
  );
  final validBlob = fakeAgentsBlobJson(
    roomId: roomId,
    agents: expectedAgents,
    keyFingerprint: recipientIdentity.fingerprintSha256,
  );

  BrowserWorkspaceController browserWorkspace() {
    final controller = BrowserWorkspaceController(
      startProxy: () async => throw StateError('no proxy in this test'),
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Widget wrap(RoomController controller) {
    final ws = TerminalWorkspaceController(FakeTerminalRepository.noNetwork());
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
          'status': 'online',
          'host_key': hostKeyLine,
          'blob': validBlob,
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
      agentsDecoder: const FakeRoomAgentsDecoder(),
    );
    await controller.init();

    await tester.pumpWidget(wrap(controller));
    await pumpBounded(tester);

    await tester.tap(find.text('Agents'));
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
    final parsed = RoomInfo.fromJson({
      'room': roomId,
      'self': 'me',
      'nodes': [
        {
          'name': 'laptop',
          'status': 'online',
          'host_key': hostKeyLine,
          'blob': fakeAgentsBlobJson(
            roomId: roomId,
            agents: expectedAgents,
            keyFingerprint: recipientIdentity.fingerprintSha256,
            sig: 'tampered-sig',
          ),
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
      agentsDecoder: const FakeRoomAgentsDecoder(),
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

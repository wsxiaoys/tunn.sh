import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/app_lock/presentation/app_lock_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/push/domain/push_service.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../support/test_doubles.dart';
import '../push/push_controller_test.dart';

class _NoopPushRelayClient implements PushRelayClient {
  @override
  Future<void> registerToken({
    required RelayConfig relay,
    required RoomIdentity identity,
    String platform = 'ios',
    required String env,
    required String token,
  }) async {}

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

const _link = 'https://tunn.sh/app#t=secret123';

/// A relay pairing socket the test scripts: it answers the hello with what the
/// test pushes next.
class _ScriptedSocket implements PairingSocket {
  final StreamController<Object?> server = StreamController<Object?>();
  final List<Map<String, Object?>> sent = [];
  bool closed = false;

  @override
  Stream<Object?> get messages => server.stream;

  @override
  void send(String text) =>
      sent.add((jsonDecode(text) as Map).cast<String, Object?>());

  @override
  Future<void> close() async {
    closed = true;
    if (!server.isClosed) unawaited(server.close());
  }

  void push(Map<String, Object?> m) => server.add(jsonEncode(m));

  void challenge() => push({
    'type': 'challenge',
    'nonce': base64.encode(List<int>.filled(32, 7)),
  });
}

class _Harness {
  _Harness._(this.controller, this.repository, this.client, this.sockets);

  static Future<_Harness> create({bool initialize = true}) async {
    final repository = InMemoryRoomRepository();
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'iphone',
        nodes: [RoomNode(name: 'laptop', online: true)],
      ),
    );
    final sockets = <_ScriptedSocket>[];
    final controller = RoomController(
      repository,
      client,
      pairingClient: SocketPairingClient(
        connect: (uri, {required origin}) async {
          final s = _ScriptedSocket();
          sockets.add(s);
          return s;
        },
      ),
    );
    if (initialize) {
      await controller.init();
    }
    return _Harness._(controller, repository, client, sockets);
  }

  final RoomController controller;
  final InMemoryRoomRepository repository;
  final FakeRoomClient client;
  final List<_ScriptedSocket> sockets;
}

Widget _page(RoomController controller, {PairingQrScanner? scanQr}) {
  return MaterialApp(
    home: ListenableBuilder(
      listenable: controller,
      builder: (context, _) => OnboardingPage(
        controller: controller,
        palette: AppPalette.catppuccin,
        scanQr: scanQr,
      ),
    ),
  );
}

void _setClipboard(WidgetTester tester, String? text) {
  tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
    SystemChannels.platform,
    (call) async {
      if (call.method == 'Clipboard.getData') {
        return text == null ? null : <String, Object?>{'text': text};
      }
      return null;
    },
  );
  addTearDown(
    () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
      SystemChannels.platform,
      null,
    ),
  );
}

void main() {
  group('RoomController.pairWithLink', () {
    test('pairs, shows the fingerprint, then connects to the room', () async {
      final h = await _Harness.create();
      final c = h.controller;
      expect(c.status, RoomStatus.needsSetup);

      final done = c.pairWithLink(_link);
      expect(c.pairingPhase, PairingPhase.connecting);
      await pumpEventQueue();
      final socket = h.sockets.single;
      socket.challenge();
      await pumpEventQueue();
      expect(socket.sent.single['token'], 'secret123');
      expect(socket.sent.single['key'], c.identity!.publicKeyOpenSsh);

      socket.push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
      await pumpEventQueue();
      expect(c.pairingPhase, PairingPhase.pending);
      expect(c.pairingFingerprint, 'SHA256:fp');

      socket.push({
        'type': 'welcome',
        'room': 'ab12',
        'name': 'iphone',
        'jump': 'tunn.sh',
      });
      await done;
      expect(socket.closed, isTrue);
      expect(c.pairingPhase, PairingPhase.idle);
      expect(c.pairingError, isNull);
      expect(h.client.fetchCount, 1);
      expect(c.status, RoomStatus.ready);
      expect(c.room!.room, 'ab12');
      expect(h.repository.paired, isTrue);
      expect(c.relay, const RelayConfig());
    });

    test("a self-hosted relay's jump becomes the SSH relay", () async {
      final h = await _Harness.create();
      final done = h.controller.pairWithLink(
        'https://app.example.com/app#t=x&relay=wss://relay.example.com',
      );
      await pumpEventQueue();
      h.sockets.single
        ..challenge()
        ..push({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'iphone',
          'jump': 'ssh.example.com:2222',
        });
      await done;
      expect(
        h.controller.relay,
        const RelayConfig(host: 'ssh.example.com', port: 2222),
      );
      expect(h.client.lastRelay, h.controller.relay);
      expect(h.repository.relay, h.controller.relay);
    });

    test('a malformed link fails before any socket opens', () async {
      final h = await _Harness.create();
      await h.controller.pairWithLink('https://tunn.sh/app#relay=x');
      expect(h.sockets, isEmpty);
      expect(h.controller.pairingError, contains('missing its secret'));
      expect(h.controller.pairingPhase, PairingPhase.idle);
    });

    test('a relay error is left for the screen', () async {
      final h = await _Harness.create();
      final done = h.controller.pairWithLink(_link);
      await pumpEventQueue();
      h.sockets.single
        ..challenge()
        ..push({
          'type': 'error',
          'code': 'pairing',
          'error': 'the admin declined',
        });
      await done;
      expect(h.controller.pairingError, 'The admin declined');
      expect(h.controller.pairingPhase, PairingPhase.idle);
      expect(h.client.fetchCount, 0);
      expect(h.controller.status, RoomStatus.needsSetup);
    });

    test('cancel closes the socket and leaves no error', () async {
      final h = await _Harness.create();
      final done = h.controller.pairWithLink(_link);
      await pumpEventQueue();
      final socket = h.sockets.single
        ..challenge()
        ..push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
      await pumpEventQueue();
      h.controller.cancelPairing();
      expect(h.controller.pairingPhase, PairingPhase.idle);
      await done;
      expect(socket.closed, isTrue);
      expect(h.controller.pairingError, isNull);
      expect(h.client.fetchCount, 0);
    });
  });

  group('OnboardingPage', () {
    testWidgets('scan and paste are the primary actions', (tester) async {
      final h = await _Harness.create();
      await tester.pumpWidget(_page(h.controller, scanQr: (_) async => null));
      await tester.pumpAndSettle();

      expect(find.text('Pair with your room'), findsOneWidget);
      expect(find.widgetWithText(FilledButton, 'Scan QR code'), findsOneWidget);
      expect(
        find.widgetWithText(OutlinedButton, 'Paste pairing link'),
        findsOneWidget,
      );
    });

    testWidgets('without a camera, paste is the one primary action', (
      tester,
    ) async {
      final h = await _Harness.create();
      // macOS: no scanner.
      debugDefaultTargetPlatformOverride = TargetPlatform.macOS;
      addTearDown(() => debugDefaultTargetPlatformOverride = null);
      await tester.pumpWidget(_page(h.controller));
      await tester.pumpAndSettle();

      expect(find.text('Scan QR code'), findsNothing);
      expect(
        find.widgetWithText(FilledButton, 'Paste pairing link'),
        findsOneWidget,
      );
      debugDefaultTargetPlatformOverride = null;
    });

    testWidgets('a pasted link waits with the fingerprint, then connects', (
      tester,
    ) async {
      final h = await _Harness.create();
      _setClipboard(tester, _link);
      await tester.pumpWidget(_page(h.controller, scanQr: (_) async => null));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Paste pairing link'));
      await tester.pump();
      await tester.pump();
      expect(find.text('Connecting to the relay…'), findsOneWidget);

      final socket = h.sockets.single
        ..challenge()
        ..push({'type': 'pending', 'fingerprint': 'SHA256:abcDEF'});
      await tester.pump();
      await tester.pump();
      expect(find.text('Waiting for approval in ssh tunn.sh…'), findsOneWidget);
      expect(find.text('SHA256:abcDEF'), findsOneWidget);
      expect(find.widgetWithText(OutlinedButton, 'Cancel'), findsOneWidget);
      expect(find.text('Paste pairing link'), findsNothing);

      socket.push({
        'type': 'welcome',
        'room': 'ab12',
        'name': 'iphone',
        'jump': 'tunn.sh',
      });
      await tester.pump();
      await tester.pumpAndSettle();
      expect(socket.closed, isTrue);
      expect(h.client.fetchCount, 1);
      expect(h.controller.status, RoomStatus.ready);
    });

    testWidgets('a scanned link pairs the same way', (tester) async {
      final h = await _Harness.create();
      await tester.pumpWidget(_page(h.controller, scanQr: (_) async => _link));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Scan QR code'));
      await tester.pump();
      await tester.pump();
      expect(h.sockets, hasLength(1));
      expect(find.text('Connecting to the relay…'), findsOneWidget);
      h.controller.cancelPairing();
      await tester.pump();
    });

    testWidgets('cancel returns to the primary actions', (tester) async {
      final h = await _Harness.create();
      _setClipboard(tester, _link);
      await tester.pumpWidget(_page(h.controller, scanQr: (_) async => null));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Paste pairing link'));
      await tester.pump();
      await tester.pump();
      final socket = h.sockets.single
        ..challenge()
        ..push({'type': 'pending', 'fingerprint': 'SHA256:abc'});
      await tester.pump();
      await tester.pump();

      await tester.tap(find.widgetWithText(OutlinedButton, 'Cancel'));
      await tester.pump();
      await tester.pump();
      expect(socket.closed, isTrue);
      expect(find.text('Waiting for approval in ssh tunn.sh…'), findsNothing);
      expect(find.text('Paste pairing link'), findsOneWidget);
      expect(h.controller.pairingError, isNull);
    });

    testWidgets('a bad link and a relay error are shown', (tester) async {
      final h = await _Harness.create();
      _setClipboard(tester, 'hello world');
      await tester.pumpWidget(_page(h.controller, scanQr: (_) async => null));
      await tester.pumpAndSettle();

      await tester.tap(find.text('Paste pairing link'));
      await tester.pump();
      await tester.pump();
      expect(find.textContaining('not a tunn.sh pairing link'), findsOneWidget);
      expect(h.sockets, isEmpty);

      _setClipboard(tester, _link);
      await tester.tap(find.text('Paste pairing link'));
      await tester.pump();
      await tester.pump();
      h.sockets.single
        ..challenge()
        ..push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
      await tester.pump();
      await tester.pump();
      expect(find.text('Pairing link expired or already used'), findsOneWidget);
      expect(find.textContaining('not a tunn.sh pairing link'), findsNothing);
    });

    testWidgets('a tapped pairing link reaches pairWithLink and pairs', (
      tester,
    ) async {
      final h = await _Harness.create();
      final pushService = FakePushService();
      addTearDown(pushService.dispose);
      final liveActivityController = LiveActivityController(
        pushService: pushService,
        relayClient: _NoopPushRelayClient(),
        roomController: h.controller,
        kvStore: MemoryKvStore(),
      );
      addTearDown(liveActivityController.dispose);
      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      Future<void> settle() async {
        for (var i = 0; i < 15; i++) {
          await tester.pump(const Duration(milliseconds: 20));
        }
      }

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: h.controller,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            liveActivityController: liveActivityController,
          ),
        ),
      );
      await settle();

      pushService.deepLinkController.add(_link);
      await settle();

      final socket = h.sockets.single;
      socket.challenge();
      await settle();
      expect(socket.sent.single['token'], 'secret123');

      socket.push({
        'type': 'welcome',
        'room': 'ab12',
        'name': 'iphone',
        'jump': 'tunn.sh',
      });
      await settle();

      expect(h.controller.status, RoomStatus.ready);
      expect(h.controller.pairingError, isNull);
    });

    testWidgets(
      'a cold-launch pairing link waits for identity init and pairs',
      (tester) async {
        final h = await _Harness.create(initialize: false);
        expect(h.controller.identity, isNull);
        final pushService = FakePushService(initialDeepLink: _link);
        addTearDown(pushService.dispose);
        final liveActivityController = LiveActivityController(
          pushService: pushService,
          relayClient: _NoopPushRelayClient(),
          roomController: h.controller,
          kvStore: MemoryKvStore(),
        );
        addTearDown(liveActivityController.dispose);
        final workspace = TerminalWorkspaceController(
          NoNetworkTerminalRepository(),
        );
        addTearDown(workspace.dispose);
        final lockController = AppLockController(AlwaysAuthenticates());
        await lockController.unlock();

        Future<void> settle() async {
          for (var i = 0; i < 15; i++) {
            await tester.pump(const Duration(milliseconds: 20));
          }
        }

        // Mirror main(): load initial deep link before AppShell mounts so
        // attachDeepLinkHandler flushes it while roomController.identity is
        // still null (before the post-frame roomController.init() finishes).
        await liveActivityController.load();

        await tester.pumpWidget(
          MaterialApp(
            home: AppShell(
              roomController: h.controller,
              terminalRepository: NoNetworkTerminalRepository(),
              workspaceController: workspace,
              themeController: ThemeController(InMemoryThemePreferences()),
              lockController: lockController,
              sftpRepository: NoNetworkSftpRepository(),
              browserStorage: BrowserStorageRepository(MemoryKvStore()),
              liveActivityController: liveActivityController,
            ),
          ),
        );
        await settle();

        final socket = h.sockets.single;
        socket.challenge();
        await settle();
        expect(socket.sent.single['token'], 'secret123');

        socket.push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
        await settle();

        socket.push({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'iphone',
          'jump': 'tunn.sh',
        });
        await settle();

        expect(h.controller.status, RoomStatus.ready);
        expect(h.controller.pairingError, isNull);
      },
    );
  });

  test('parseJumpAddress reads host[:port]', () {
    expect(parseJumpAddress('tunn.sh'), const RelayConfig());
    expect(
      parseJumpAddress('relay.example.com:2222'),
      const RelayConfig(host: 'relay.example.com', port: 2222),
    );
    expect(
      parseJumpAddress('[::1]:2222'),
      const RelayConfig(host: '::1', port: 2222),
    );
    expect(parseJumpAddress(''), isNull);
    expect(parseJumpAddress(null), isNull);
  });
}

import 'dart:async';
import 'dart:convert';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/features/room/data/pairing_client.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

/// iPhone 13/14 portrait, in physical pixels (3x device pixel ratio).
const _iphonePortraitPhysical = Size(390 * 3, 844 * 3);

const _link = 'https://app.tunn.sh/pair#t=secret123';

/// A relay pairing socket the test scripts.
class _ScriptedSocket implements PairingSocket {
  final StreamController<Object?> server = StreamController<Object?>();

  @override
  Stream<Object?> get messages => server.stream;

  @override
  void send(String text) {}

  @override
  Future<void> close() async {
    if (!server.isClosed) unawaited(server.close());
  }

  void push(Map<String, Object?> m) => server.add(jsonEncode(m));

  void challenge() => push({
    'type': 'challenge',
    'nonce': base64.encode(List<int>.filled(32, 7)),
  });
}

void _setIphonePortrait(WidgetTester tester, {double keyboardInset = 0}) {
  tester.view.physicalSize = _iphonePortraitPhysical;
  tester.view.devicePixelRatio = 3.0;
  // Notch + home indicator, in PHYSICAL pixels.
  tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
  if (keyboardInset > 0) {
    tester.view.viewInsets = FakeViewPadding(bottom: keyboardInset * 3);
  }
  addTearDown(tester.view.reset);
}

void main() {
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget roomPage(RoomController controller) {
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        workspace: workspace,
        palette: AppPalette.catppuccin,
        onOpenTerminal: (_, {String? initialTabId}) {},
        onOpenAppearance: () {},
        onOpenRoomInfo: () {},
        onLock: () {},
        onDisconnect: () {},
      ),
    );
  }

  testWidgets('onboarding fits an iPhone portrait with safe-area padding', (
    tester,
  ) async {
    _setIphonePortrait(tester);
    final repository = InMemoryRoomRepository();
    final controller = RoomController(repository, FakeRoomClient());
    await controller.init();
    expect(controller.status, RoomStatus.needsSetup);

    await tester.pumpWidget(
      MaterialApp(
        home: OnboardingPage(
          controller: controller,
          palette: AppPalette.catppuccin,
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('Pair with your room'), findsOneWidget);
    expect(find.text('Paste pairing link'), findsOneWidget);
  });

  testWidgets('room list with a long node name fits an iPhone portrait', (
    tester,
  ) async {
    _setIphonePortrait(tester);
    final controller = await readyController(const [
      RoomNode(
        name: 'a-very-long-node-name-that-would-overflow-a-single-line-row',
        online: true,
        platform: 'darwin/arm64',
        note: 'a deliberately long note to exercise the two-line subtitle '
            'with ellipsis on a narrow phone',
      ),
      RoomNode(name: 'gpu', online: false),
      RoomNode(name: 'laptop', online: true, note: 'my laptop'),
    ]);

    await tester.pumpWidget(roomPage(controller));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('ab12'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
  });

  testWidgets('room list fits with a soft-keyboard inset', (tester) async {
    _setIphonePortrait(tester, keyboardInset: 336);
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(roomPage(controller));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('laptop'), findsOneWidget);
  });

  testWidgets('onboarding is one block: header, pairing panel, demo row', (
    tester,
  ) async {
    // The device the page is judged on: iPhone 16 Pro Max, 440x956pt.
    tester.view.physicalSize = const Size(440 * 3, 956 * 3);
    tester.view.devicePixelRatio = 3.0;
    tester.view.padding = const FakeViewPadding(top: 62 * 3, bottom: 34 * 3);
    addTearDown(tester.view.reset);
    final repository = InMemoryRoomRepository();
    final controller = RoomController(repository, FakeRoomClient());
    await controller.init();

    await tester.pumpWidget(
      MaterialApp(
        // The app's real theme: the stacked buttons' heights come from it.
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.catppuccin,
        ),
        home: OnboardingPage(
          controller: controller,
          palette: AppPalette.catppuccin,
          scanQr: (_) async => null,
          onOpenDemo: () {},
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    final page = tester.getRect(find.byType(OnboardingPage));
    final body = tester.getRect(find.byType(SingleChildScrollView));
    final header = tester.getRect(
      find.byKey(const ValueKey('onboarding-header')),
    );
    final panel = tester.getRect(
      find.byKey(const ValueKey('onboarding-panel')),
    );
    final demo = tester.getRect(find.byKey(const ValueKey('onboarding-demo')));
    final scan = tester.getRect(
      find.widgetWithText(FilledButton, 'Scan QR code'),
    );
    final paste = tester.getRect(
      find.widgetWithText(OutlinedButton, 'Paste pairing link'),
    );

    // The steps and the actions that finish them share one panel: the scan
    // and paste buttons sit inside it, under the third step.
    expect(panel.contains(scan.topLeft), isTrue);
    expect(panel.contains(paste.bottomRight), isTrue);
    expect(
      tester.getTopLeft(find.textContaining('Scan the QR code it shows')).dy,
      lessThan(scan.top),
    );
    // Scan and paste are one stacked pair of the same height.
    expect(paste.height, scan.height);
    // The demo is a quieter row directly under the panel, not a block
    // anchored to the bottom edge.
    expect(demo.top - panel.bottom, inInclusiveRange(8, 16));
    expect(demo.width, panel.width);
    // The header, panel and demo row form one block that rests a little above
    // the centre of the body (free space split 2:3 above:below), and neither
    // gap is a void (each under a quarter of the body; the layout this
    // replaced left two equal gaps of ~23% of the screen each).
    final above = header.top - body.top;
    final below = body.bottom - demo.bottom;
    expect(above, lessThan(below));
    expect(above, greaterThan(below * 0.4));
    expect(below, lessThan(body.height / 4));
    // The panel and the demo row share the page's 20pt gutter.
    expect(panel.left - page.left, 20);
    expect(page.right - panel.right, 20);
    expect(demo.left, panel.left);
  });

  group('onboarding never overflows', () {
    const sizes = {'390x844': Size(390, 844), '440x956': Size(440, 956)};

    for (final entry in sizes.entries) {
      testWidgets('at ${entry.key} in every state', (tester) async {
        tester.view.physicalSize = entry.value * 3;
        tester.view.devicePixelRatio = 3.0;
        tester.view.padding = const FakeViewPadding(
          top: 62 * 3,
          bottom: 34 * 3,
        );
        addTearDown(tester.view.reset);

        final sockets = <_ScriptedSocket>[];
        final client = FakeRoomClient(
          info: const RoomInfo(room: 'ab12', self: 'iphone', nodes: []),
        );
        final controller = RoomController(
          InMemoryRoomRepository(),
          client,
          pairingClient: PairingClient(
            connect: (uri, {required origin}) async {
              final s = _ScriptedSocket();
              sockets.add(s);
              return s;
            },
          ),
        );
        await controller.init();
        await tester.pumpWidget(
          MaterialApp(
            home: ListenableBuilder(
              listenable: controller,
              builder: (context, _) => OnboardingPage(
                controller: controller,
                palette: AppPalette.catppuccin,
                scanQr: (_) async => null,
                onOpenDemo: () {},
              ),
            ),
          ),
        );
        await tester.pumpAndSettle();

        // Idle.
        expect(find.text('Scan QR code'), findsOneWidget);
        expect(tester.takeException(), isNull, reason: 'idle');

        // Pairing: reaching the relay, then waiting with the fingerprint.
        unawaited(controller.pairWithLink(_link));
        await tester.pump();
        await tester.pump();
        expect(find.text('Connecting to the relay…'), findsOneWidget);
        expect(tester.takeException(), isNull, reason: 'pairing connecting');
        sockets.single
          ..challenge()
          ..push({
            'type': 'pending',
            'fingerprint': 'SHA256:q7Lx2vN0d4mJ8kR1pWfT6yHcB3sZ9uEaGiOoQnVbXlM',
          });
        await tester.pump();
        await tester.pump();
        expect(find.textContaining('SHA256:q7Lx'), findsOneWidget);
        expect(tester.takeException(), isNull, reason: 'pairing pending');

        // Pairing error.
        sockets.single.push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
        await tester.pump();
        await tester.pump();
        expect(
          find.text('Pairing link expired or already used'),
          findsOneWidget,
        );
        expect(tester.takeException(), isNull, reason: 'pairing error');

        // The room fetch in flight, then a room error.
        controller.clearPairingError();
        client.error = StateError('Could not reach the relay at tunn.sh:22');
        final gate = client.gate = Completer<void>();
        final fetch = controller.connect();
        await tester.pump();
        expect(find.text('Connecting to your room…'), findsOneWidget);
        expect(tester.takeException(), isNull, reason: 'room connecting');
        gate.complete();
        await fetch;
        await controller.regenerateIdentity();
        await tester.pumpAndSettle();
        expect(
          find.textContaining('Could not reach the relay'),
          findsOneWidget,
        );
        expect(tester.takeException(), isNull, reason: 'room error');
      });
    }

    testWidgets('with a soft-keyboard inset it scrolls instead', (
      tester,
    ) async {
      _setIphonePortrait(tester, keyboardInset: 336);
      final controller = RoomController(
        InMemoryRoomRepository(),
        FakeRoomClient(),
      );
      await controller.init();
      await tester.pumpWidget(
        MaterialApp(
          home: OnboardingPage(
            controller: controller,
            palette: AppPalette.catppuccin,
            scanQr: (_) async => null,
            onOpenDemo: () {},
          ),
        ),
      );
      await tester.pumpAndSettle();
      expect(tester.takeException(), isNull);

      await tester.drag(
        find.byType(SingleChildScrollView),
        const Offset(0, -600),
      );
      await tester.pumpAndSettle();
      expect(find.text('Try the demo').hitTestable(), findsOneWidget);
    });
  });
}

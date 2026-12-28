import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import 'room_widget_test_support.dart';

const _link = 'https://app.tunn.sh/#t=secret123';

class _Harness {
  _Harness._(this.controller, this.repository, this.client, this.pairing);

  static Future<_Harness> create({
    bool initialize = true,
    bool? paired,
  }) async {
    final repository = InMemoryRoomRepository(paired: paired);
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'ab12',
        self: 'iphone',
        nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
      ),
    );
    final pairing = ScriptedNativePairing();
    final controller = RoomController(
      repository,
      client,
      pairingClient: pairing.client,
    );
    addTearDown(controller.dispose);
    if (initialize) await controller.init();
    return _Harness._(controller, repository, client, pairing);
  }

  final RoomController controller;
  final InMemoryRoomRepository repository;
  final FakeRoomClient client;
  final ScriptedNativePairing pairing;
}

Widget _page(
  RoomController controller, {
  PairingQrScanner? scanQr,
  VoidCallback? onOpenDemo,
  ThemeData? theme,
}) {
  return MaterialApp(
    theme: theme,
    home: ListenableBuilder(
      listenable: controller,
      builder: (context, _) => OnboardingPage(
        controller: controller,
        palette: AppPalette.catppuccin,
        scanQr: scanQr,
        onOpenDemo: onOpenDemo,
      ),
    ),
  );
}

void main() {
  group('RoomController.pairWithLink & parseJumpAddress', () {
    test('pairs, shows fingerprint, persists custom jump relay, and connects', () async {
      final h = await _Harness.create();
      final done = h.controller.pairWithLink(
        'https://app.tunn.sh/#t=x&relay=wss://relay.example.com',
      );
      expect(h.controller.pairingPhase, PairingPhase.connecting);
      await pumpEventQueue();
      expect(h.pairing.starts.single['keyPem'], h.controller.identity!.privateKeyPem);

      h.pairing.push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
      await pumpEventQueue();
      expect(h.controller.pairingPhase, PairingPhase.pending);
      expect(h.controller.pairingFingerprint, 'SHA256:fp');

      h.pairing.push({
        'type': 'welcome',
        'room': 'ab12',
        'name': 'iphone',
        'jump': 'ssh.example.com:2222',
      });
      await done;

      expect(h.controller.pairingPhase, PairingPhase.idle);
      expect(h.controller.status, RoomStatus.ready);
      expect(h.repository.paired, isTrue);
      expect(
        h.controller.relay,
        const RelayConfig(host: 'ssh.example.com', port: 2222),
      );
      expect(h.client.lastRelay, h.controller.relay);
    });

    test('handles malformed link, relay error, cancel, and parseJumpAddress', () async {
      final h = await _Harness.create();
      await h.controller.pairWithLink('https://app.tunn.sh/#relay=x');
      expect(h.pairing.starts, isEmpty);
      expect(h.controller.pairingError, contains('missing its secret'));

      final errDone = h.controller.pairWithLink(_link);
      await pumpEventQueue();
      h.pairing.push({
        'type': 'error',
        'code': 'pairing',
        'error': 'the admin declined',
      });
      await errDone;
      expect(h.controller.pairingError, 'The admin declined');
      expect(h.controller.status, RoomStatus.needsSetup);

      final cancelDone = h.controller.pairWithLink(_link);
      await pumpEventQueue();
      h.pairing.push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
      await pumpEventQueue();
      h.controller.cancelPairing();
      await cancelDone;
      expect(h.pairing.stopped, isTrue);
      expect(h.controller.pairingError, isNull);
      expect(h.client.fetchCount, 0);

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
  });

  group('OnboardingPage actions, states, and layout', () {
    testWidgets(
      'paste, scan, cancel, bad link, relay error, and platform camera availability',
      (tester) async {
        final h = await _Harness.create();
        mockClipboard(tester, readText: 'hello world');
        await tester.pumpWidget(_page(h.controller, scanQr: (_) async => _link));
        await tester.pump();

        expect(find.widgetWithText(FilledButton, 'Scan QR code'), findsOneWidget);
        expect(
          find.widgetWithText(OutlinedButton, 'Paste pairing link'),
          findsOneWidget,
        );

        // Bad pasted link shows inline error.
        await tester.tap(find.text('Paste pairing link'));
        await tester.pump();
        await tester.pump();
        expect(find.textContaining('not a tunn.sh pairing link'), findsOneWidget);

        // Scanned link enters connecting -> pending -> Cancel returns to actions.
        await tester.tap(find.text('Scan QR code'));
        await tester.pump();
        await tester.pump();
        expect(find.text('Connecting to the relay…'), findsOneWidget);
        h.pairing.push({'type': 'pending', 'fingerprint': 'SHA256:abcDEF'});
        await tester.pump();
        await tester.pump();
        expect(find.text('SHA256:abcDEF'), findsOneWidget);
        await tester.tap(find.widgetWithText(OutlinedButton, 'Cancel'));
        await tester.pump();
        await tester.pump();
        expect(h.pairing.stopped, isTrue);
        expect(find.text('Paste pairing link'), findsOneWidget);

        // Valid pasted link -> relay error -> retry -> welcome connects.
        mockClipboard(tester, readText: _link);
        await tester.tap(find.text('Paste pairing link'));
        await tester.pump();
        await tester.pump();
        h.pairing.push({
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

        await tester.tap(find.text('Paste pairing link'));
        await tester.pump();
        await tester.pump();
        h.pairing.push({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'iphone',
          'jump': 'tunn.sh',
        });
        await tester.pumpAndSettle();
        expect(h.controller.status, RoomStatus.ready);

        // macOS (no camera): paste becomes sole FilledButton.
        debugDefaultTargetPlatformOverride = TargetPlatform.macOS;
        addTearDown(() => debugDefaultTargetPlatformOverride = null);
        final macH = await _Harness.create();
        await tester.pumpWidget(_page(macH.controller));
        await tester.pump();
        expect(find.text('Scan QR code'), findsNothing);
        expect(
          find.widgetWithText(FilledButton, 'Paste pairing link'),
          findsOneWidget,
        );
      },
    );

    testWidgets(
      'layout geometry fits iPhone 16 Pro Max as one block, never overflows across 390x844/440x956 in any state, and scrolls with keyboard',
      (tester) async {
        // 1. iPhone 16 Pro Max single-block geometry check.
        setPhoneViewport(
          tester,
          logicalSize: const Size(440, 956),
          topPadding: 62,
        );
        final h = await _Harness.create();
        await tester.pumpWidget(
          _page(
            h.controller,
            scanQr: (_) async => null,
            onOpenDemo: () {},
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.catppuccin,
            ),
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);

        final page = tester.getRect(find.byType(OnboardingPage));
        final body = tester.getRect(find.byType(SingleChildScrollView));
        final header = tester.getRect(
          find.byKey(const ValueKey('onboarding-header')),
        );
        final panel = tester.getRect(
          find.byKey(const ValueKey('onboarding-panel')),
        );
        final demo = tester.getRect(
          find.byKey(const ValueKey('onboarding-demo')),
        );
        final scan = tester.getRect(
          find.widgetWithText(FilledButton, 'Scan QR code'),
        );
        final paste = tester.getRect(
          find.widgetWithText(OutlinedButton, 'Paste pairing link'),
        );

        expect(panel.contains(scan.topLeft), isTrue);
        expect(panel.contains(paste.bottomRight), isTrue);
        expect(paste.height, scan.height);
        expect(demo.top - panel.bottom, inInclusiveRange(8, 16));
        expect(demo.width, panel.width);
        final above = header.top - body.top;
        final below = body.bottom - demo.bottom;
        expect(above, lessThan(below));
        expect(above, greaterThan(below * 0.4));
        expect(below, lessThan(body.height / 4));
        expect(panel.left - page.left, 20);

        // 2. Narrow 390x844 across idle -> connecting -> pending -> error -> room error + keyboard scroll.
        setPhoneViewport(
          tester,
          topPadding: 62,
          keyboardInset: 336,
        );
        final narrowH = await _Harness.create();
        await tester.pumpWidget(
          _page(
            narrowH.controller,
            scanQr: (_) async => null,
            onOpenDemo: () {},
          ),
        );
        await tester.pump();
        expect(tester.takeException(), isNull);

        await tester.drag(
          find.byType(SingleChildScrollView),
          const Offset(0, -600),
        );
        await tester.pump();
        expect(find.text('Try the demo').hitTestable(), findsOneWidget);

        unawaited(narrowH.controller.pairWithLink(_link));
        await tester.pump();
        await tester.pump();
        expect(tester.takeException(), isNull);
        narrowH.pairing.push({
          'type': 'pending',
          'fingerprint': 'SHA256:q7Lx2vN0d4mJ8kR1pWfT6yHcB3sZ9uEaGiOoQnVbXlM',
        });
        await tester.pump();
        expect(tester.takeException(), isNull);
        narrowH.pairing.push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
        await tester.pump();
        expect(tester.takeException(), isNull);

        narrowH.client.error = StateError('Could not reach the relay');
        final gate = narrowH.client.gate = Completer<void>();
        final fetch = narrowH.controller.connect();
        await tester.pump();
        expect(find.text('Connecting to your room…'), findsOneWidget);
        gate.complete();
        await fetch;
        await tester.pump();
        expect(tester.takeException(), isNull);
      },
    );
  });

  group('AppShell pairing deep links & Connecting continuity', () {
    testWidgets(
      'cold-launch pairing link waits for identity init, stays on OnboardingPage Connecting until room loads, and pairs',
      (tester) async {
        final h = await _Harness.create(initialize: false);
        h.client.gate = Completer<void>();
        final pushService = FakePushService(initialDeepLink: _link);
        addTearDown(pushService.dispose);
        final liveActivity = LiveActivityController(
          pushService: pushService,
          relayClient: NoopPushRelayClient(),
          roomController: h.controller,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(liveActivity.dispose);
        await liveActivity.load();

        await mountAppShell(
          tester,
          roomController: h.controller,
          liveActivityController: liveActivity,
          frames: 10,
        );
        expect(h.pairing.starts.single['link'], _link);

        h.pairing.push({'type': 'pending', 'fingerprint': 'SHA256:fp'});
        h.pairing.push({
          'type': 'welcome',
          'room': 'ab12',
          'name': 'iphone',
          'jump': 'tunn.sh',
        });
        await settleAppShell(tester, frames: 10);

        // Stays on OnboardingPage Connecting status until room fetch completes.
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(
          find.byKey(const ValueKey('onboarding-connecting')),
          findsOneWidget,
        );
        expect(find.text('Connecting to your room…'), findsOneWidget);

        h.client.gate!.complete();
        await settleAppShell(tester, frames: 10);
        expect(h.controller.status, RoomStatus.ready);
        expect(find.byType(OnboardingPage), findsNothing);
      },
    );

    testWidgets(
      'paired app gates pairing deep link behind confirmation, tears down on confirm, and shows pairingError with identity intact',
      (tester) async {
        final h = await _Harness.create(paired: true);
        final initialIdentity = h.controller.identity;
        final pushService = FakePushService();
        addTearDown(pushService.dispose);
        final liveActivity = LiveActivityController(
          pushService: pushService,
          relayClient: NoopPushRelayClient(),
          roomController: h.controller,
          preferences: KvLiveActivityPreferences(MemoryKvStore()),
        );
        addTearDown(liveActivity.dispose);
        final socksBackend = FakeSocksBackend();
        final socksProxy = TunnSocksProxy(socksBackend);
        final browserStorage = BrowserStorageRepository(MemoryKvStore());
        final browserWorkspace = BrowserWorkspaceController(
          roomController: h.controller,
          socksProxy: socksProxy,
          storage: browserStorage,
        );
        addTearDown(browserWorkspace.dispose);
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.noNetwork(),
        );
        addTearDown(workspace.dispose);

        await mountAppShell(
          tester,
          roomController: h.controller,
          workspaceController: workspace,
          browserStorage: browserStorage,
          browserWorkspace: browserWorkspace,
          socksProxy: socksProxy,
          liveActivityController: liveActivity,
        );

        await browserWorkspace.openUrl('laptop.tunn:3000', inNewTab: true);
        browserWorkspace.rootTabState.openFloatingTab(
          nodeId: 'laptop',
          url: 'laptop.tunn:8080',
        );
        await browserWorkspace.ensureProxy();

        await tester.tap(find.byKey(const ValueKey('nav-tab-room')));
        await settleAppShell(tester);
        await tester.tap(find.text('laptop'));
        await settleAppShell(tester);
        expect(find.byType(TerminalPage), findsOneWidget);

        // Cancel preserves everything.
        pushService.deepLinkController.add(_link);
        await settleAppShell(tester);
        expect(find.text('Switch rooms?'), findsOneWidget);
        await tester.tap(find.widgetWithText(TextButton, 'Cancel'));
        await settleAppShell(tester);
        expect(h.pairing.starts, isEmpty);
        expect(find.byType(TerminalPage), findsOneWidget);
        expect(socksProxy.isRunning, isTrue);

        // Confirm tears down sessions, browser tabs, SOCKS, pops Terminal, and starts pairing.
        pushService.deepLinkController.add(_link);
        await settleAppShell(tester);
        await tester.tap(find.widgetWithText(FilledButton, 'Switch room'));
        await settleAppShell(tester, frames: 30);

        expect(workspace.sessions, isEmpty);
        expect(browserWorkspace.tabs, isEmpty);
        expect(browserWorkspace.rootTabState.floatingTabCount, 0);
        expect(socksProxy.isRunning, isFalse);
        expect(socksBackend.stoppedAddrs, isNotEmpty);
        expect(find.byType(TerminalPage), findsNothing);
        expect(find.byType(OnboardingPage), findsOneWidget);
        expect(h.controller.identity, initialIdentity);

        // Pairing failure after confirm shows error on OnboardingPage with identity intact.
        h.pairing.push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
        await settleAppShell(tester);
        expect(
          find.text('Pairing link expired or already used'),
          findsOneWidget,
        );
        expect(h.controller.identity, initialIdentity);
      },
    );
  });
}

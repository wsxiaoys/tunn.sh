import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/test_doubles.dart';
import 'push_controller_test.dart';

class _StubRoomClient implements RoomClient {
  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async => const RoomInfo(room: 'room-1', self: 'phone', nodes: []);
}

RoomIdentity _testIdentity() {
  final generated = const Dartssh2SshKeyService().generateEd25519(
    comment: 'tunn-mobile',
  );
  return RoomIdentity(
    privateKeyPem: generated.privateKeyPem,
    publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
    fingerprintSha256: generated.details.fingerprintSha256,
    comment: generated.details.comment,
  );
}

void main() {
  group('LiveActivitySection', () {
    testWidgets('renders Option A preview and toggles state', (tester) async {
      final repo = InMemoryRoomRepository(
        identity: _testIdentity(),
        relay: const RelayConfig(host: 'tunn.sh', port: 22),
        paired: true,
      );
      final roomController = RoomController(repo, _StubRoomClient());
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'prod',
        ),
        liveActivitySupported: true,
      );
      final relayCmds = <String>[];
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              relayCmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );
      final controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: MemoryKvStore(),
      );
      addTearDown(() {
        controller.dispose();
        roomController.dispose();
        pushService.dispose();
      });

      await roomController.init();
      await controller.load();

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: Scaffold(
            body: SingleChildScrollView(
              child: LiveActivitySection(controller: controller),
            ),
          ),
        ),
      );

      expect(find.text('LIVE ACTIVITY'), findsOneWidget);
      expect(find.text('Preview'), findsOneWidget);
      expect(find.text('Live Activity'), findsOneWidget);
      expect(find.textContaining('Dynamic Island'), findsNothing);
      expect(
        find.byKey(const ValueKey('live-activity-preview-card')),
        findsOneWidget,
      );
      expect(find.text('1 blocked · 2 working'), findsOneWidget);
      expect(find.text('Input needed · Tap to open Inbox'), findsOneWidget);
      expect(find.text('Blocked'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('live-activity-privacy-box')),
        findsNothing,
      );
      expect(find.textContaining('Privacy note'), findsNothing);
      expect(
        find.byKey(const ValueKey('live-activity-open-settings')),
        findsNothing,
      );

      final toggle = find.byKey(const ValueKey('live-activity-toggle'));
      expect(tester.widget<SwitchListTile>(toggle).value, isFalse);

      await tester.tap(toggle);
      await tester.pumpAndSettle();

      expect(controller.isEnabled, isTrue);
      expect(tester.widget<SwitchListTile>(toggle).value, isTrue);
      expect(relayCmds, ['push live --enabled=true --platform ios --env prod']);
    });

    testWidgets('renders inside showThemeSheet via extraSection and toggles', (
      tester,
    ) async {
      final repo = InMemoryRoomRepository(
        identity: _testIdentity(),
        relay: const RelayConfig(host: 'tunn.sh', port: 22),
        paired: true,
      );
      final roomController = RoomController(repo, _StubRoomClient());
      final themeController = ThemeController(InMemoryThemePreferences());
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.authorized,
          platform: 'ios',
          env: 'prod',
        ),
        liveActivitySupported: true,
      );
      final relayCmds = <String>[];
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async {
              relayCmds.add(cmd);
              return '{"ok":true,"stdout":""}';
            },
      );
      final controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: MemoryKvStore(),
      );
      addTearDown(() {
        controller.dispose();
        themeController.dispose();
        roomController.dispose();
        pushService.dispose();
      });

      await roomController.init();
      await themeController.load();
      await controller.load();

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: Builder(
            builder: (context) => Scaffold(
              body: Center(
                child: FilledButton(
                  onPressed: () {
                    showThemeSheet(
                      context: context,
                      controller: themeController,
                      extraSection: LiveActivitySection(controller: controller),
                    );
                  },
                  child: const Text('Appearance'),
                ),
              ),
            ),
          ),
        ),
      );

      await tester.tap(find.text('Appearance'));
      await tester.pumpAndSettle();

      final toggle = find.byKey(const ValueKey('live-activity-toggle'));
      await tester.scrollUntilVisible(
        toggle,
        120,
        scrollable: find.byType(Scrollable).last,
      );
      await tester.pumpAndSettle();

      expect(find.text('LIVE ACTIVITY'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('live-activity-preview-card')),
        findsOneWidget,
      );
      expect(tester.widget<SwitchListTile>(toggle).value, isFalse);

      await tester.tap(toggle);
      await tester.pumpAndSettle();

      expect(controller.isEnabled, isTrue);
      expect(tester.widget<SwitchListTile>(toggle).value, isTrue);
      expect(relayCmds, ['push live --enabled=true --platform ios --env prod']);
    });

    testWidgets('shows Android copy and Open System Settings when denied', (
      tester,
    ) async {
      final repo = InMemoryRoomRepository(
        identity: _testIdentity(),
        relay: const RelayConfig(host: 'tunn.sh', port: 22),
        paired: true,
      );
      final roomController = RoomController(repo, _StubRoomClient());
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.denied,
          platform: 'android',
          env: 'prod',
        ),
        liveActivitySupported: true,
      );
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String user,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async => '{"ok":true,"stdout":""}',
      );
      final controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        kvStore: MemoryKvStore(),
      );
      addTearDown(() {
        controller.dispose();
        roomController.dispose();
        pushService.dispose();
      });

      await roomController.init();
      await controller.load();

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.light,
            palette: AppPalette.tunn,
          ),
          home: Scaffold(
            body: SingleChildScrollView(
              child: LiveActivitySection(controller: controller),
            ),
          ),
        ),
      );

      expect(find.text('LIVE STATUS'), findsOneWidget);
      expect(find.text('LIVE ACTIVITY'), findsNothing);
      expect(find.text('Preview'), findsOneWidget);
      expect(find.text('Live Status Notification'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('live-activity-privacy-box')),
        findsNothing,
      );
      expect(
        tester.widget<TunnGlyph>(find.byType(TunnGlyph)).color,
        const Color(0xFFAD4B25),
      );
      expect(
        find.byKey(const ValueKey('live-activity-permission-denied')),
        findsOneWidget,
      );

      final settingsButton = find.byKey(
        const ValueKey('live-activity-open-settings'),
      );
      expect(settingsButton, findsOneWidget);
      await tester.tap(settingsButton);
      await tester.pump();
      expect(pushService.openSettingsCalls, 1);
    });
  });
}

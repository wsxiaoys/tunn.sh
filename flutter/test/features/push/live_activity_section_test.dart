import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/theme_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/push/data/kv_live_activity_preferences.dart';
import 'package:tunn_app/features/push/data/native_push_relay_client.dart';
import 'package:tunn_app/features/push/domain/push_models.dart';
import 'package:tunn_app/features/push/presentation/live_activity_controller.dart';
import 'package:tunn_app/features/push/presentation/live_activity_section.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/push_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/test_ssh_key.dart';

RoomIdentity _testIdentity() {
  final generated = const TestSshKeyService().generateEd25519(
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
        paired: true,
      );
      final roomController = RoomController(
        repo,
        FakeRoomClient(
          info: const RoomInfo(room: 'room-1', self: 'phone', nodes: []),
        ),
      );
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
      );
      final relayCmds = <String>[];
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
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
        preferences: KvLiveActivityPreferences(MemoryKvStore()),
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
      expect(find.text('1 blocked  1 done  2 working'), findsOneWidget);
      expect(find.text('Input needed, tap to open'), findsOneWidget);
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
      expect(find.text('Syncing aggregate room counts'), findsOneWidget);
      expect(find.text('Off by default · Opt-in only'), findsNothing);

      final toggle = find.byKey(const ValueKey('live-activity-toggle'));
      expect(tester.widget<SwitchListTile>(toggle).value, isTrue);
      expect(relayCmds, [
        'push live --enabled=true --platform ios --env prod --armed=false',
      ]);

      await tester.tap(toggle);
      await tester.pumpAndSettle();

      expect(controller.isEnabled, isFalse);
      expect(tester.widget<SwitchListTile>(toggle).value, isFalse);
      expect(
        find.text('Off · Toggle on to sync aggregate room counts'),
        findsOneWidget,
      );
      expect(find.text('Off by default · Opt-in only'), findsNothing);
      expect(relayCmds.last, 'push live --enabled=false');

      await tester.tap(toggle);
      await tester.pumpAndSettle();

      expect(controller.isEnabled, isTrue);
      expect(tester.widget<SwitchListTile>(toggle).value, isTrue);
      expect(find.text('Syncing aggregate room counts'), findsOneWidget);
      expect(
        relayCmds.last,
        'push live --enabled=true --platform ios --env prod --armed=false',
      );
    });

    testWidgets('renders inside showThemeSheet via extraSection and toggles', (
      tester,
    ) async {
      final repo = InMemoryRoomRepository(
        identity: _testIdentity(),
        paired: true,
      );
      final roomController = RoomController(
        repo,
        FakeRoomClient(
          info: const RoomInfo(room: 'room-1', self: 'phone', nodes: []),
        ),
      );
      final themeController = ThemeController(InMemoryThemePreferences());
      final pushService = FakePushService(
        status: const PushStatus(status: PushAuthorizationStatus.authorized),
      );
      final relayCmds = <String>[];
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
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
        preferences: KvLiveActivityPreferences(MemoryKvStore()),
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
                    unawaited(
                      showThemeSheet(
                        context: context,
                        controller: themeController,
                        extraSection: LiveActivitySection(
                          controller: controller,
                        ),
                      ),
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
      expect(tester.widget<SwitchListTile>(toggle).value, isTrue);
      expect(relayCmds, [
        'push live --enabled=true --platform ios --env prod --armed=false',
      ]);

      await tester.tap(toggle);
      await tester.pumpAndSettle();

      expect(controller.isEnabled, isFalse);
      expect(tester.widget<SwitchListTile>(toggle).value, isFalse);
      expect(relayCmds.last, 'push live --enabled=false');
    });

    testWidgets('shows Android copy and Open System Settings when denied', (
      tester,
    ) async {
      final repo = InMemoryRoomRepository(
        identity: _testIdentity(),
        paired: true,
      );
      final roomController = RoomController(
        repo,
        FakeRoomClient(
          info: const RoomInfo(room: 'room-1', self: 'phone', nodes: []),
        ),
      );
      final pushService = FakePushService(
        status: const PushStatus(
          status: PushAuthorizationStatus.denied,
          platform: 'android',
        ),
      );
      final relayClient = NativePushRelayClient(
        invoke:
            ({
              required String relay,
              required String keyPem,
              required String relayHostKey,
              required String cmd,
            }) async => '{"ok":true,"stdout":""}',
      );
      final controller = LiveActivityController(
        pushService: pushService,
        relayClient: relayClient,
        roomController: roomController,
        preferences: KvLiveActivityPreferences(MemoryKvStore()),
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

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/debug_log_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/room_info_page.dart';

import '../../support/test_doubles.dart';

class _StubNetcheck implements NetcheckProbe {
  @override
  Future<NetcheckResult> run(String relay) async => const NetcheckResult(
    nat: 'cone',
    external: '203.0.113.44:54321',
    relayRtt: Duration(milliseconds: 18),
    relayRegion: 'sjc',
  );
}

class _StubPing implements PingProbe {
  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) async => PingResult(target: target, routes: const [], verdict: '');
}

void main() {
  Future<RoomController> readyController() async {
    final repo = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'calm-otter-42',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            online: true,
            platform: 'linux/amd64',
          ),
        ],
      ),
    );
    final controller = RoomController(repo, client);
    await controller.init();
    return controller;
  }

  group('RoomInfoPage debug log section', () {
    testWidgets('shows toggle, summary, and pushes DebugLogPage', (
      tester,
    ) async {
      final controller = await readyController();
      final store = DebugLogStore.mock();
      addTearDown(store.dispose);

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: RoomInfoPage(
            roomController: controller,
            palette: AppPalette.tunn,
            netcheckProbe: _StubNetcheck(),
            pingProbe: _StubPing(),
            debugLogStore: store,
          ),
        ),
      );
      await tester.pumpAndSettle();

      await tester.scrollUntilVisible(
        find.byKey(const ValueKey('room-info-view-logs')),
        200,
      );

      expect(find.text('DEBUG LOG'), findsOneWidget);
      expect(find.text('Enable debug log'), findsOneWidget);
      expect(
        find.byKey(const ValueKey('room-info-debug-log-summary')),
        findsOneWidget,
      );
      expect(find.text('3 files · 1.0 MB'), findsOneWidget);
      expect(store.enabled, isFalse);
      expect(store.latestFile, isNull);

      await tester.tap(
        find.byKey(const ValueKey('room-info-debug-log-switch')),
      );
      await tester.pumpAndSettle();

      expect(store.enabled, isTrue);
      expect(store.latestFile?.name, 'debug.log');

      await tester.tap(find.byKey(const ValueKey('room-info-view-logs')));
      await tester.pumpAndSettle();

      expect(find.byType(DebugLogPage), findsOneWidget);
      expect(find.text('debug.log'), findsOneWidget);
    });
  });

  group('DebugLogPage', () {
    testWidgets('switches rotated files, filters, copies, and clears', (
      tester,
    ) async {
      final fixedNow = DateTime(2026, 12, 11, 14, 22);
      final store = DebugLogStore.mock(enabled: true, now: fixedNow);
      addTearDown(store.dispose);

      String? copiedText;
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockMethodCallHandler(SystemChannels.platform, (call) async {
            if (call.method == 'Clipboard.setData') {
              copiedText = (call.arguments as Map)['text'] as String?;
            }
            return null;
          });
      addTearDown(() {
        TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
            .setMockMethodCallHandler(SystemChannels.platform, null);
      });

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: DebugLogPage(
            store: store,
            palette: AppPalette.tunn,
            clock: () => fixedNow,
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('debug-log-file-debug.log')), findsOneWidget);
      expect(find.byKey(const ValueKey('debug-log-file-debug.1.log')), findsOneWidget);
      expect(find.byKey(const ValueKey('debug-log-file-debug.2.log')), findsOneWidget);
      expect(
        find.textContaining('42 KB · 18 lines · Updated 1m ago'),
        findsOneWidget,
      );

      // Copy active file.
      await tester.tap(find.byKey(const ValueKey('debug-log-copy')));
      await tester.pumpAndSettle();
      expect(copiedText, store.files.first.content);
      expect(find.text('Copied debug.log'), findsOneWidget);

      // Filter lines.
      await tester.enterText(
        find.byKey(const ValueKey('debug-log-filter')),
        'peer-relay',
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('4 of 18 lines'), findsOneWidget);

      // Unmatched filter shows empty match state.
      await tester.enterText(
        find.byKey(const ValueKey('debug-log-filter')),
        'no-such-token-xyz',
      );
      await tester.pumpAndSettle();
      expect(
        find.byKey(const ValueKey('debug-log-no-matches')),
        findsOneWidget,
      );

      // Clear filter restores all lines.
      await tester.tap(find.byKey(const ValueKey('debug-log-filter-clear')));
      await tester.pumpAndSettle();
      expect(find.textContaining('18 lines'), findsOneWidget);

      // Switch to rotated file debug.1.log.
      await tester.tap(
        find.byKey(const ValueKey('debug-log-file-debug.1.log')),
      );
      await tester.pumpAndSettle();
      expect(
        find.textContaining('512 KB · 12 lines · Updated 2h ago'),
        findsOneWidget,
      );

      // Clear logs via confirmation dialog.
      await tester.tap(find.byKey(const ValueKey('debug-log-clear')));
      await tester.pumpAndSettle();
      expect(find.text('Clear debug logs?'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('debug-log-clear-confirm')));
      await tester.pumpAndSettle();

      expect(store.files, isEmpty);
      expect(
        find.byKey(const ValueKey('debug-log-empty-state')),
        findsOneWidget,
      );
      expect(
        find.textContaining('Tunnel connection, hole-punch, and route upgrade'),
        findsOneWidget,
      );
    });

    testWidgets('empty state shows disabled guidance when logging is off', (
      tester,
    ) async {
      final store = DebugLogStore();
      addTearDown(store.dispose);

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: DebugLogPage(store: store, palette: AppPalette.tunn),
        ),
      );
      await tester.pumpAndSettle();

      expect(
        find.byKey(const ValueKey('debug-log-empty-state')),
        findsOneWidget,
      );
      expect(
        find.textContaining('Enable debug logging in Room info'),
        findsOneWidget,
      );
    });
  });
}

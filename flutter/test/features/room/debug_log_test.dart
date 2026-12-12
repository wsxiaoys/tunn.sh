import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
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

      expect(
        find.byKey(const ValueKey('debug-log-file-debug.log')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('debug-log-file-debug.1.log')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('debug-log-file-debug.2.log')),
        findsOneWidget,
      );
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

    testWidgets(
      'keeps filter active when switching rotated files and cancels clear dialog',
      (tester) async {
        final fixedNow = DateTime(2026, 12, 11, 14, 22);
        final store = DebugLogStore.mock(enabled: true, now: fixedNow);
        addTearDown(store.dispose);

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

        // Enter filter query matching lines in both debug.log and debug.1.log.
        await tester.enterText(
          find.byKey(const ValueKey('debug-log-filter')),
          'peer-relay',
        );
        await tester.pumpAndSettle();
        expect(find.textContaining('4 of 18 lines'), findsOneWidget);

        // Switch to debug.1.log while filter is active.
        await tester.tap(
          find.byKey(const ValueKey('debug-log-file-debug.1.log')),
        );
        await tester.pumpAndSettle();
        expect(find.textContaining('2 of 12 lines'), findsOneWidget);

        // Open clear confirmation dialog and cancel.
        await tester.tap(find.byKey(const ValueKey('debug-log-clear')));
        await tester.pumpAndSettle();
        expect(find.text('Clear debug logs?'), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('debug-log-clear-cancel')));
        await tester.pumpAndSettle();
        expect(store.files, hasLength(3));
        expect(find.textContaining('2 of 12 lines'), findsOneWidget);
      },
    );

    testWidgets('empty log file with empty filter shows empty-file message', (
      tester,
    ) async {
      final fixedNow = DateTime(2026, 12, 11, 14, 22);
      final store = DebugLogStore(
        enabled: true,
        files: <DebugLogFile>[
          DebugLogFile(
            name: 'debug.log',
            updatedAt: fixedNow,
            sizeBytes: 0,
            lines: const <String>[],
          ),
        ],
      );
      addTearDown(store.dispose);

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

      expect(find.text('This log file is empty'), findsOneWidget);
    });

    testWidgets('refresh button reloads updated files from disk', (
      tester,
    ) async {
      final tempDir = Directory.systemTemp.createTempSync('debug_log_ui_test_');
      addTearDown(() => tempDir.deleteSync(recursive: true));

      final logFile = File('${tempDir.path}/debug.log')
        ..writeAsStringSync('14:21:03.104 INF dial: first line\n');
      final store = DebugLogStore.persistent(
        kvStore: MemoryKvStore(),
        logDir: tempDir.path,
      );
      addTearDown(store.dispose);
      await tester.runAsync(store.load);

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: DebugLogPage(store: store, palette: AppPalette.tunn),
        ),
      );
      await tester.runAsync(
        () => Future<void>.delayed(const Duration(milliseconds: 20)),
      );
      await tester.pumpAndSettle();
      expect(find.textContaining('1 lines'), findsOneWidget);

      logFile.writeAsStringSync(
        '14:21:03.104 INF dial: first line\n'
        '14:21:04.200 INF dial: second line\n',
      );

      await tester.tap(find.byKey(const ValueKey('debug-log-refresh')));
      for (var i = 0; i < 10 && store.files.first.lines.length < 2; i++) {
        await tester.runAsync(
          () => Future<void>.delayed(const Duration(milliseconds: 10)),
        );
        await tester.pump();
      }
      await tester.pumpAndSettle();

      expect(find.textContaining('2 lines'), findsOneWidget);
    });
  });

  group('DebugLogStore.persistent', () {
    test(
      'persists enabled state across reload and calls configureNative',
      () async {
        final tempDir = Directory.systemTemp.createTempSync('debug_log_store_');
        addTearDown(() => tempDir.deleteSync(recursive: true));
        final kvStore = MemoryKvStore();
        final nativeCalls = <(String, bool)>[];

        final store = DebugLogStore.persistent(
          kvStore: kvStore,
          logDir: tempDir.path,
          configureNative: (dir, enabled) {
            nativeCalls.add((dir, enabled));
            return true;
          },
        );
        addTearDown(store.dispose);

        await store.load();
        expect(store.enabled, isFalse);
        expect(nativeCalls, <(String, bool)>[(tempDir.path, false)]);

        store.setEnabled(true);
        expect(store.enabled, isTrue);
        expect(nativeCalls, <(String, bool)>[
          (tempDir.path, false),
          (tempDir.path, true),
        ]);

        // Allow unawaited kvStore.write to finish before reloading.
        await Future<void>.delayed(Duration.zero);

        final reloadedCalls = <(String, bool)>[];
        final reloaded = DebugLogStore.persistent(
          kvStore: kvStore,
          logDir: tempDir.path,
          configureNative: (dir, enabled) {
            reloadedCalls.add((dir, enabled));
            return true;
          },
        );
        addTearDown(reloaded.dispose);

        await reloaded.load();
        expect(reloaded.enabled, isTrue);
        expect(reloadedCalls, <(String, bool)>[(tempDir.path, true)]);
      },
    );

    test(
      'reads debug.log, debug.1.log, debug.2.log in newest-first order',
      () async {
        final tempDir = Directory.systemTemp.createTempSync('debug_log_read_');
        addTearDown(() => tempDir.deleteSync(recursive: true));

        File('${tempDir.path}/debug.2.log').writeAsStringSync('oldest line\n');
        File(
          '${tempDir.path}/debug.log',
        ).writeAsStringSync('line 1\n\nline 2\r\n');
        File('${tempDir.path}/debug.1.log').writeAsStringSync('middle line\n');

        final store = DebugLogStore.persistent(
          kvStore: MemoryKvStore(),
          logDir: tempDir.path,
        );
        addTearDown(store.dispose);

        await store.load();
        expect(store.files.map((f) => f.name).toList(), <String>[
          'debug.log',
          'debug.1.log',
          'debug.2.log',
        ]);
        expect(store.files[0].lines, <String>['line 1', 'line 2']);
        expect(store.files[1].lines, <String>['middle line']);
        expect(store.files[2].lines, <String>['oldest line']);
        expect(store.totalSizeBytes, greaterThan(0));
      },
    );

    test(
      'clear falls back to deleting rotated files when clearNative returns false',
      () async {
        final tempDir = Directory.systemTemp.createTempSync('debug_log_clear_');
        addTearDown(() => tempDir.deleteSync(recursive: true));

        final f0 = File('${tempDir.path}/debug.log')..writeAsStringSync('a\n');
        final f1 = File('${tempDir.path}/debug.1.log')
          ..writeAsStringSync('b\n');
        final f2 = File('${tempDir.path}/debug.2.log')
          ..writeAsStringSync('c\n');

        var clearNativeCount = 0;
        final store = DebugLogStore.persistent(
          kvStore: MemoryKvStore(),
          logDir: tempDir.path,
          clearNative: () {
            clearNativeCount++;
            return false;
          },
        );
        addTearDown(store.dispose);

        await store.load();
        expect(store.files, hasLength(3));

        store.clear();
        expect(clearNativeCount, 1);
        expect(store.files, isEmpty);
        expect(f0.existsSync(), isFalse);
        expect(f1.existsSync(), isFalse);
        expect(f2.existsSync(), isFalse);
      },
    );

    test(
      'clear delegates disk removal to native when clearNative returns true',
      () async {
        final tempDir = Directory.systemTemp.createTempSync(
          'debug_log_native_clear_',
        );
        addTearDown(() => tempDir.deleteSync(recursive: true));

        final f0 = File('${tempDir.path}/debug.log')..writeAsStringSync('a\n');

        var clearNativeCount = 0;
        final store = DebugLogStore.persistent(
          kvStore: MemoryKvStore(),
          logDir: tempDir.path,
          clearNative: () {
            clearNativeCount++;
            return true;
          },
        );
        addTearDown(store.dispose);

        await store.load();
        expect(store.files, hasLength(1));

        store.clear();
        expect(clearNativeCount, 1);
        expect(store.files, isEmpty);
        // Dart must not unlink files when native reports it handled clear().
        expect(f0.existsSync(), isTrue);
      },
    );

    test('latestFile is null when active debug.log is empty', () async {
      final tempDir = Directory.systemTemp.createTempSync('debug_log_empty_');
      addTearDown(() => tempDir.deleteSync(recursive: true));

      File('${tempDir.path}/debug.log').writeAsStringSync('');
      final kvStore = MemoryKvStore();
      await kvStore.write(DebugLogStore.enabledPreferenceKey, 'true');

      final store = DebugLogStore.persistent(
        kvStore: kvStore,
        logDir: tempDir.path,
      );
      addTearDown(store.dispose);

      await store.load();
      expect(store.enabled, isTrue);
      expect(store.files, hasLength(1));
      expect(store.latestFile, isNull);
    });
  });
}

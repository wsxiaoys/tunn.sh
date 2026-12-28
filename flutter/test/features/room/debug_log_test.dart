import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/debug_log_page.dart';

import 'room_widget_test_support.dart';

Future<void> _pumpDebugLogPage(
  WidgetTester tester,
  DebugLogStore store, {
  DateTime Function()? clock,
  bool settle = true,
}) async {
  await tester.pumpWidget(
    MaterialApp(
      theme: AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.tunn,
      ),
      home: DebugLogPage(
        store: store,
        palette: AppPalette.tunn,
        clock: clock ?? DateTime.now,
      ),
    ),
  );
  if (settle) await tester.pumpAndSettle();
}

({Directory tempDir, DebugLogStore store}) _createPersistentStore({
  Directory? tempDir,
  KvStore? kvStore,
  bool Function(String logDir, bool enabled)? configureNative,
  bool Function()? clearNative,
}) {
  final dir = tempDir ?? Directory.systemTemp.createTempSync('debug_log_store_');
  if (tempDir == null) {
    addTearDown(() {
      if (dir.existsSync()) dir.deleteSync(recursive: true);
    });
  }
  final store = DebugLogStore.persistent(
    kvStore: kvStore ?? MemoryKvStore(),
    logDir: dir.path,
    configureNative: configureNative,
    clearNative: clearNative,
  );
  addTearDown(store.dispose);
  return (tempDir: dir, store: store);
}

void main() {
  group('NetworkDiagnosticsPage & DebugLogPage widgets', () {
    testWidgets(
      'NetworkDiagnosticsPage toggles debug log and pushes DebugLogPage',
      (tester) async {
        final controller = await createReadyRoomController(
          room: 'calm-otter-42',
          nodes: const [
            RoomNode(
              name: 'workstation-a',
              status: NodeStatus.online,
              platform: 'linux/amd64',
            ),
          ],
        );
        final store = DebugLogStore.mock();
        addTearDown(store.dispose);

        await tester.pumpWidget(
          wrapNetworkDiagnosticsPage(
            controller,
            palette: AppPalette.tunn,
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            debugLogStore: store,
          ),
        );
        await tester.pumpAndSettle();

        await tester.scrollUntilVisible(
          find.byKey(const ValueKey('room-info-view-logs')),
          200,
        );
        expect(find.text('3 files · 1.0 MB'), findsOneWidget);
        expect(store.enabled, isFalse);

        await tester.tap(
          find.byKey(const ValueKey('room-info-debug-log-switch')),
        );
        await tester.pump();
        expect(store.enabled, isTrue);
        expect(store.latestFile?.name, 'debug.log');

        await tester.tap(find.byKey(const ValueKey('room-info-view-logs')));
        await tester.pumpAndSettle();
        expect(find.byType(DebugLogPage), findsOneWidget);
      },
    );

    testWidgets(
      'DebugLogPage copies, filters across rotated files, cancels/confirms clear, and renders empty states',
      (tester) async {
        final fixedNow = DateTime(2026, 12, 11, 14, 22);
        final store = DebugLogStore.mock(enabled: true, now: fixedNow);
        addTearDown(store.dispose);
        String? copiedText;
        mockClipboard(tester, onWrite: (v) => copiedText = v);

        await _pumpDebugLogPage(tester, store, clock: () => fixedNow);
        expect(
          find.textContaining('42 KB · 18 lines · Updated 1m ago'),
          findsOneWidget,
        );

        await tester.tap(find.byKey(const ValueKey('debug-log-copy')));
        await tester.pumpAndSettle();
        expect(copiedText, store.files.first.content);

        // Filter persists across rotated file switches and clears cleanly.
        await tester.enterText(
          find.byKey(const ValueKey('debug-log-filter')),
          'peer-relay',
        );
        await tester.pump();
        expect(find.textContaining('4 of 18 lines'), findsOneWidget);

        await tester.tap(
          find.byKey(const ValueKey('debug-log-file-debug.1.log')),
        );
        await tester.pump();
        expect(find.textContaining('2 of 12 lines'), findsOneWidget);

        await tester.enterText(
          find.byKey(const ValueKey('debug-log-filter')),
          'no-such-token-xyz',
        );
        await tester.pump();
        expect(find.byKey(const ValueKey('debug-log-no-matches')), findsOneWidget);

        await tester.tap(find.byKey(const ValueKey('debug-log-filter-clear')));
        await tester.pump();
        expect(find.textContaining('12 lines'), findsOneWidget);

        // Cancel clear keeps files; confirm clears.
        await tester.tap(find.byKey(const ValueKey('debug-log-clear')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('debug-log-clear-cancel')));
        await tester.pumpAndSettle();
        expect(store.files, hasLength(3));

        await tester.tap(find.byKey(const ValueKey('debug-log-clear')));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(const ValueKey('debug-log-clear-confirm')));
        await tester.pumpAndSettle();
        expect(store.files, isEmpty);
        expect(find.byKey(const ValueKey('debug-log-empty-state')), findsOneWidget);

        // Disabled store shows disabled guidance; empty file shows empty-file message.
        final offStore = DebugLogStore();
        addTearDown(offStore.dispose);
        await _pumpDebugLogPage(tester, offStore);
        expect(
          find.textContaining('Enable debug logging in Network diagnostics'),
          findsOneWidget,
        );

        final emptyFileStore = DebugLogStore(
          enabled: true,
          files: [
            DebugLogFile(
              name: 'debug.log',
              updatedAt: fixedNow,
              sizeBytes: 0,
              lines: const [],
            ),
          ],
        );
        addTearDown(emptyFileStore.dispose);
        await _pumpDebugLogPage(tester, emptyFileStore, clock: () => fixedNow);
        expect(find.text('This log file is empty'), findsOneWidget);
      },
    );

    testWidgets('refresh button reloads updated files from disk', (tester) async {
      final (:tempDir, :store) = _createPersistentStore();
      final logFile = File('${tempDir.path}/debug.log')
        ..writeAsStringSync('14:21:03.104 INF dial: first line\n');
      await tester.runAsync(store.load);

      await _pumpDebugLogPage(tester, store, settle: false);
      await tester.runAsync(pumpEventQueue);
      await tester.pumpAndSettle();
      expect(find.textContaining('1 lines'), findsOneWidget);

      logFile.writeAsStringSync(
        '14:21:03.104 INF dial: first line\n14:21:04.200 INF dial: second line\n',
      );
      await tester.tap(find.byKey(const ValueKey('debug-log-refresh')));
      final deadline = DateTime.now().add(const Duration(seconds: 2));
      while (store.files.first.lines.length < 2) {
        if (DateTime.now().isAfter(deadline)) fail('Timed out refreshing');
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
        await tester.pump();
      }
      await tester.pumpAndSettle();
      expect(find.textContaining('2 lines'), findsOneWidget);
    });
  });

  group('DebugLogStore.persistent', () {
    test('persists enabled state, calls configureNative, and orders rotated files newest-first', () async {
      final kvStore = MemoryKvStore();
      final calls = <(String, bool)>[];
      final (:tempDir, :store) = _createPersistentStore(
        kvStore: kvStore,
        configureNative: (dir, enabled) {
          calls.add((dir, enabled));
          return true;
        },
      );
      File('${tempDir.path}/debug.2.log').writeAsStringSync('oldest\n');
      File('${tempDir.path}/debug.log').writeAsStringSync('l1\n\nl2\r\n');
      File('${tempDir.path}/debug.1.log').writeAsStringSync('middle\n');

      await store.load();
      expect(store.files.map((f) => f.name).toList(), [
        'debug.log',
        'debug.1.log',
        'debug.2.log',
      ]);
      expect(store.files[0].lines, ['l1', 'l2']);

      store.setEnabled(true);
      await Future<void>.delayed(Duration.zero);
      expect(calls, [(tempDir.path, false), (tempDir.path, true)]);

      final reloaded = _createPersistentStore(
        tempDir: tempDir,
        kvStore: kvStore,
      ).store;
      await reloaded.load();
      expect(reloaded.enabled, isTrue);

      // Empty active debug.log yields null latestFile.
      File('${tempDir.path}/debug.log').writeAsStringSync('');
      await reloaded.load();
      expect(reloaded.latestFile, isNull);
    });

    test('clear delegates to clearNative when true and unlinks fallback when false', () async {
      var nativeClears = 0;
      var delegateResult = true;
      final (:tempDir, :store) = _createPersistentStore(
        clearNative: () {
          nativeClears += 1;
          return delegateResult;
        },
      );
      final f0 = File('${tempDir.path}/debug.log')..writeAsStringSync('a\n');
      final f1 = File('${tempDir.path}/debug.1.log')..writeAsStringSync('b\n');
      await store.load();

      store.clear();
      expect(nativeClears, 1);
      expect(f0.existsSync(), isTrue);

      delegateResult = false;
      await store.load();
      store.clear();
      expect(nativeClears, 2);
      expect(f0.existsSync(), isFalse);
      expect(f1.existsSync(), isFalse);
    });

    test('scans extra tunnel log dir with configure/clear hooks and fallback deletion, and slice ignores tun.log', () async {
      final primaryDir = Directory.systemTemp.createTempSync('debug_log_p_');
      final tunDir = Directory.systemTemp.createTempSync('debug_log_t_');
      addTearDown(() {
        if (primaryDir.existsSync()) primaryDir.deleteSync(recursive: true);
        if (tunDir.existsSync()) tunDir.deleteSync(recursive: true);
      });

      File('${primaryDir.path}/debug.log').writeAsStringSync('primary\n');
      File('${tunDir.path}/debug.log').writeAsStringSync('tun0\n');
      File('${tunDir.path}/debug.1.log').writeAsStringSync('tun1\n');
      File('${tunDir.path}/ext.log').writeAsStringSync('ext0\n');

      final extraCfg = <bool>[];
      var extraClears = 0;
      final store = DebugLogStore.persistent(
        kvStore: MemoryKvStore(),
        logDir: primaryDir.path,
        configureExtraNative: (enabled) async {
          extraCfg.add(enabled);
          return tunDir.path;
        },
        clearExtraNative: () async => extraClears += 1,
      );
      addTearDown(store.dispose);

      await store.load();
      expect(extraCfg, [false]);
      expect(store.files.map((f) => f.name), [
        'debug.log',
        'tun.log',
        'tun.1.log',
        'tun-ext.log',
      ]);

      final refreshed = Completer<void>();
      void onChange() {
        if (!refreshed.isCompleted && extraCfg.length == 2) {
          refreshed.complete();
        }
      }

      store.addListener(onChange);
      addTearDown(() => store.removeListener(onChange));
      store.setEnabled(true);
      await refreshed.future.timeout(const Duration(seconds: 5));
      expect(extraCfg, [false, true]);

      store.clear();
      expect(extraClears, 1);
      expect(File('${primaryDir.path}/debug.log').existsSync(), isFalse);
      expect(File('${tunDir.path}/debug.log').existsSync(), isTrue);

      // Fallback deletion when clearExtraNative is null.
      final fallback = DebugLogStore.persistent(
        kvStore: MemoryKvStore(),
        logDir: primaryDir.path,
        extraLogDir: tunDir.path,
      );
      addTearDown(fallback.dispose);
      await fallback.load();
      fallback.clear();
      expect(File('${tunDir.path}/debug.log').existsSync(), isFalse);
      expect(File('${tunDir.path}/ext.log').existsSync(), isFalse);

      // sliceRecordedDebugLog ignores tun.log series.
      final t0 = DateTime(2026, 1, 1, 10);
      expect(
        sliceRecordedDebugLog(
          [DebugLogFile(name: 'tun.log', updatedAt: t0, sizeBytes: 10, lines: const ['old'])],
          [
            DebugLogFile(name: 'debug.log', updatedAt: t0, sizeBytes: 10, lines: const ['dial-line']),
            DebugLogFile(name: 'tun.log', updatedAt: t0, sizeBytes: 20, lines: const ['old', 'tun-line']),
          ],
        ),
        'dial-line',
      );
    });
  });
}

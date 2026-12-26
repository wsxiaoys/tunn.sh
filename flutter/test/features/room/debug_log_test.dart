import 'dart:async';
import 'dart:io';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/room/domain/debug_log_store.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/debug_log_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/room/presentation/network_diagnostics_page.dart';

import '../../support/room_doubles.dart';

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
  if (settle) {
    await tester.pumpAndSettle();
  }
}

({Directory tempDir, DebugLogStore store}) _createPersistentStore({
  Directory? tempDir,
  KvStore? kvStore,
  bool Function(String logDir, bool enabled)? configureNative,
  bool Function()? clearNative,
}) {
  final dir = tempDir ?? Directory.systemTemp.createTempSync('debug_log_store_');
  if (tempDir == null) {
    addTearDown(() => dir.deleteSync(recursive: true));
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
  Future<RoomController> readyController() async {
    final repo = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: const RoomInfo(
        room: 'calm-otter-42',
        self: 'dev',
        nodes: [
          RoomNode(
            name: 'workstation-a',
            status: NodeStatus.online,
            platform: 'linux/amd64',
          ),
        ],
      ),
    );
    final controller = RoomController(repo, client);
    await controller.init();
    return controller;
  }

  group('NetworkDiagnosticsPage debug log section', () {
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
          home: NetworkDiagnosticsPage(
            roomController: controller,
            palette: AppPalette.tunn,
            netcheckProbe: FakeNetcheckProbe(),
            pingProbe: FakePingProbe(),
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

      await _pumpDebugLogPage(tester, store, clock: () => fixedNow);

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

      await _pumpDebugLogPage(tester, store);

      expect(
        find.byKey(const ValueKey('debug-log-empty-state')),
        findsOneWidget,
      );
      expect(
        find.textContaining('Enable debug logging in Network diagnostics'),
        findsOneWidget,
      );
    });

    testWidgets(
      'keeps filter active when switching rotated files and cancels clear dialog',
      (tester) async {
        final fixedNow = DateTime(2026, 12, 11, 14, 22);
        final store = DebugLogStore.mock(enabled: true, now: fixedNow);
        addTearDown(store.dispose);

        await _pumpDebugLogPage(tester, store, clock: () => fixedNow);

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

      await _pumpDebugLogPage(tester, store, clock: () => fixedNow);

      expect(find.text('This log file is empty'), findsOneWidget);
    });

    testWidgets('refresh button reloads updated files from disk', (
      tester,
    ) async {
      final (:tempDir, :store) = _createPersistentStore();
      final logFile = File('${tempDir.path}/debug.log')
        ..writeAsStringSync('14:21:03.104 INF dial: first line\n');
      await tester.runAsync(store.load);

      await _pumpDebugLogPage(tester, store, settle: false);
      await tester.runAsync(pumpEventQueue);
      await tester.pumpAndSettle();
      expect(find.textContaining('1 lines'), findsOneWidget);

      logFile.writeAsStringSync(
        '14:21:03.104 INF dial: first line\n'
        '14:21:04.200 INF dial: second line\n',
      );

      await tester.tap(find.byKey(const ValueKey('debug-log-refresh')));
      final deadline = DateTime.now().add(const Duration(seconds: 2));
      while (store.files.first.lines.length < 2) {
        if (DateTime.now().isAfter(deadline)) {
          fail('Timed out waiting for DebugLogStore refresh');
        }
        await tester.runAsync(() => Future<void>.delayed(Duration.zero));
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
        final kvStore = MemoryKvStore();
        final nativeCalls = <(String, bool)>[];
        final (:tempDir, :store) = _createPersistentStore(
          kvStore: kvStore,
          configureNative: (dir, enabled) {
            nativeCalls.add((dir, enabled));
            return true;
          },
        );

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
        final reloaded = _createPersistentStore(
          tempDir: tempDir,
          kvStore: kvStore,
          configureNative: (dir, enabled) {
            reloadedCalls.add((dir, enabled));
            return true;
          },
        ).store;

        await reloaded.load();
        expect(reloaded.enabled, isTrue);
        expect(reloadedCalls, <(String, bool)>[(tempDir.path, true)]);
      },
    );

    test(
      'reads debug.log, debug.1.log, debug.2.log in newest-first order',
      () async {
        final (:tempDir, :store) = _createPersistentStore();

        File('${tempDir.path}/debug.2.log').writeAsStringSync('oldest line\n');
        File(
          '${tempDir.path}/debug.log',
        ).writeAsStringSync('line 1\n\nline 2\r\n');
        File('${tempDir.path}/debug.1.log').writeAsStringSync('middle line\n');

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
        var clearNativeCount = 0;
        final (:tempDir, :store) = _createPersistentStore(
          clearNative: () {
            clearNativeCount++;
            return false;
          },
        );

        final f0 = File('${tempDir.path}/debug.log')..writeAsStringSync('a\n');
        final f1 = File('${tempDir.path}/debug.1.log')
          ..writeAsStringSync('b\n');
        final f2 = File('${tempDir.path}/debug.2.log')
          ..writeAsStringSync('c\n');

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
        var clearNativeCount = 0;
        final (:tempDir, :store) = _createPersistentStore(
          clearNative: () {
            clearNativeCount++;
            return true;
          },
        );

        final f0 = File('${tempDir.path}/debug.log')..writeAsStringSync('a\n');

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
      final kvStore = MemoryKvStore();
      await kvStore.write(DebugLogStore.enabledPreferenceKey, 'true');
      final (:tempDir, :store) = _createPersistentStore(kvStore: kvStore);

      File('${tempDir.path}/debug.log').writeAsStringSync('');

      await store.load();
      expect(store.enabled, isTrue);
      expect(store.files, hasLength(1));
      expect(store.latestFile, isNull);
    });

    test(
      'scans extra tunnel log dir as tun.log/tun.1.log/tun.2.log, toggles, and clears',
      () async {
        final primaryDir = Directory.systemTemp.createTempSync(
          'debug_log_primary_',
        );
        final tunDir = Directory.systemTemp.createTempSync('debug_log_tun_');
        addTearDown(() {
          if (primaryDir.existsSync()) primaryDir.deleteSync(recursive: true);
          if (tunDir.existsSync()) tunDir.deleteSync(recursive: true);
        });

        File(
          '${primaryDir.path}/debug.log',
        ).writeAsStringSync('10:00:00.000 [dial] primary line\n');
        File(
          '${tunDir.path}/debug.log',
        ).writeAsStringSync('10:00:01.000 [tun] active tun line\n');
        File(
          '${tunDir.path}/debug.1.log',
        ).writeAsStringSync('09:55:00.000 [tun] rotated tun line\n');

        final extraConfigureCalls = <bool>[];
        var extraClearCalls = 0;

        final store = DebugLogStore.persistent(
          kvStore: MemoryKvStore(),
          logDir: primaryDir.path,
          configureExtraNative: (enabled) async {
            extraConfigureCalls.add(enabled);
            return tunDir.path;
          },
          clearExtraNative: () async {
            extraClearCalls++;
          },
        );
        addTearDown(store.dispose);

        await store.load();
        expect(extraConfigureCalls, <bool>[false]);
        expect(store.files.map((f) => f.name).toList(), <String>[
          'debug.log',
          'tun.log',
          'tun.1.log',
        ]);
        expect(store.files[1].lines, <String>[
          '10:00:01.000 [tun] active tun line',
        ]);
        expect(store.files[2].lines, <String>[
          '09:55:00.000 [tun] rotated tun line',
        ]);

        // Toggling setEnabled notifies configureExtraNative and refreshes.
        File('${tunDir.path}/debug.2.log').writeAsStringSync(
          '09:00:00.000 [tun] oldest tun line\n',
        );
        final refreshed = Completer<void>();
        void onStoreChanged() {
          if (!refreshed.isCompleted &&
              extraConfigureCalls.length == 2 &&
              store.files.length == 4) {
            refreshed.complete();
          }
        }
        store.addListener(onStoreChanged);
        addTearDown(() => store.removeListener(onStoreChanged));

        store.setEnabled(true);
        onStoreChanged();
        await refreshed.future.timeout(const Duration(seconds: 5));
        expect(extraConfigureCalls, <bool>[false, true]);
        expect(store.files.map((f) => f.name).toList(), <String>[
          'debug.log',
          'tun.log',
          'tun.1.log',
          'tun.2.log',
        ]);

        // clear() delegates extra dir removal to clearExtraNative so it does not
        // unlink tun-logs/debug.log out from under an open extension fd.
        store.clear();
        expect(extraClearCalls, 1);
        expect(store.files, isEmpty);
        expect(File('${primaryDir.path}/debug.log').existsSync(), isFalse);
        expect(File('${tunDir.path}/debug.log').existsSync(), isTrue);
      },
    );

    test(
      'clear falls back to deleting extra dir files when clearExtraNative is null',
      () async {
        final primaryDir = Directory.systemTemp.createTempSync(
          'debug_log_primary_fallback_',
        );
        final tunDir = Directory.systemTemp.createTempSync(
          'debug_log_tun_fallback_',
        );
        addTearDown(() {
          if (primaryDir.existsSync()) primaryDir.deleteSync(recursive: true);
          if (tunDir.existsSync()) tunDir.deleteSync(recursive: true);
        });

        File('${tunDir.path}/debug.log').writeAsStringSync('tun line\n');
        File('${tunDir.path}/debug.1.log').writeAsStringSync('old tun line\n');
        File('${tunDir.path}/ext.log').writeAsStringSync('ext line\n');
        File('${tunDir.path}/ext.1.log').writeAsStringSync('old ext line\n');

        final store = DebugLogStore.persistent(
          kvStore: MemoryKvStore(),
          logDir: primaryDir.path,
          extraLogDir: tunDir.path,
        );
        addTearDown(store.dispose);

        await store.load();
        expect(store.files.map((f) => f.name).toList(), <String>[
          'tun.log',
          'tun.1.log',
          'tun-ext.log',
          'tun-ext.1.log',
        ]);

        store.clear();
        expect(store.files, isEmpty);
        expect(File('${tunDir.path}/debug.log').existsSync(), isFalse);
        expect(File('${tunDir.path}/debug.1.log').existsSync(), isFalse);
        expect(File('${tunDir.path}/ext.log').existsSync(), isFalse);
        expect(File('${tunDir.path}/ext.1.log').existsSync(), isFalse);
      },
    );

    test(
      'sliceRecordedDebugLog ignores tun.log series when slicing dial recordings',
      () {
        final t0 = DateTime(2026, 1, 1, 10, 0);
        final before = <DebugLogFile>[
          DebugLogFile(
            name: 'tun.log',
            updatedAt: t0,
            sizeBytes: 32,
            lines: const <String>['10:00:00.000 [tun] historical line'],
          ),
        ];
        final after = <DebugLogFile>[
          DebugLogFile(
            name: 'debug.log',
            updatedAt: t0.add(const Duration(seconds: 5)),
            sizeBytes: 32,
            lines: const <String>['10:00:05.000 [dial] recorded line'],
          ),
          DebugLogFile(
            name: 'tun.log',
            updatedAt: t0.add(const Duration(seconds: 5)),
            sizeBytes: 64,
            lines: const <String>[
              '10:00:00.000 [tun] historical line',
              '10:00:05.000 [tun] concurrent tun line',
            ],
          ),
        ];

        expect(
          sliceRecordedDebugLog(before, after),
          '10:00:05.000 [dial] recorded line',
        );
      },
    );
  });
}

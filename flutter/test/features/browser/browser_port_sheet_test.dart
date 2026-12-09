import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/domain/browser_detected_port.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

void main() {
  const testNode = RoomNode(name: 'workstation-a', online: true);

  Widget wrapSheetHost({
    required Future<int?> Function(BuildContext context) openSheet,
    required ValueChanged<int?> onResult,
  }) {
    return MaterialApp(
      theme: AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.catppuccin,
      ),
      home: Scaffold(
        body: Builder(
          builder: (context) => TextButton(
            onPressed: () async => onResult(await openSheet(context)),
            child: const Text('open'),
          ),
        ),
      ),
    );
  }

  group('BrowserDetectedPort', () {
    test('fromJson parses port, name, and known flag', () {
      final vite = BrowserDetectedPort.fromJson(const {
        'port': 5173,
        'name': 'vite',
        'known': true,
      });
      expect(vite.port, 5173);
      expect(vite.name, 'vite');
      expect(vite.known, isTrue);

      final generic = BrowserDetectedPort.fromJson(const {
        'port': 4000,
        'name': ' node ',
      });
      expect(generic.port, 4000);
      expect(generic.name, 'node');
      expect(generic.known, isFalse);

      expect(
        vite,
        const BrowserDetectedPort(port: 5173, name: 'vite', known: true),
      );
      expect(
        vite.hashCode,
        const BrowserDetectedPort(
          port: 5173,
          name: 'vite',
          known: true,
        ).hashCode,
      );
      expect(vite.toString(), contains('5173'));
      expect(vite.toString(), contains('vite'));
    });

    test('fromJson guards non-finite num values', () {
      for (final bad in [double.nan, double.infinity, double.negativeInfinity]) {
        final parsed = BrowserDetectedPort.fromJson({
          'port': bad,
          'name': 'broken',
        });
        expect(parsed.port, 0);
        expect(parsed.name, 'broken');
      }
    });
  });

  group('BrowserPortSheet', () {
    testWidgets('renders detected services and pops port on tap', (
      tester,
    ) async {
      int? picked;
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (value) => picked = value,
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            initialDetectedPorts: mockBrowserDetectedPorts,
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();

      expect(find.text('Running'), findsOneWidget);
      expect(find.text('t3code'), findsOneWidget);
      expect(find.text(':3773'), findsOneWidget);
      expect(find.text('vite'), findsOneWidget);
      expect(find.text(':5173'), findsOneWidget);
      expect(find.text('jupyter'), findsOneWidget);
      expect(find.text(':8888'), findsOneWidget);
      expect(find.text('node'), findsOneWidget);
      expect(find.text(':4000'), findsOneWidget);

      // Known services show an accent dot; generic processes do not.
      expect(find.byKey(const ValueKey('detected-port-dot-3773')), findsOneWidget);
      expect(find.byKey(const ValueKey('detected-port-dot-5173')), findsOneWidget);
      expect(find.byKey(const ValueKey('detected-port-dot-8888')), findsOneWidget);
      expect(find.byKey(const ValueKey('detected-port-dot-4000')), findsNothing);

      await tester.tap(find.byKey(const ValueKey('detected-port-3773')));
      await tester.pumpAndSettle();

      expect(picked, 3773);
    });

    testWidgets(
      'deduplicates detected ports from Common ports and hides Common ports when all are covered',
      (tester) async {
        await tester.pumpWidget(
          wrapSheetHost(
            onResult: (_) {},
            openSheet: (context) => showBrowserPortSheet(
              context,
              node: testNode,
              ports: const [3000, 5173, 8000, 8080],
              initialDetectedPorts: const [
                BrowserDetectedPort(port: 5173, name: 'vite', known: true),
              ],
            ),
          ),
        );

        await tester.tap(find.text('open'));
        await tester.pumpAndSettle();

        expect(find.text('Common ports'), findsOneWidget);
        expect(find.text('3000'), findsOneWidget);
        expect(find.text('5173'), findsNothing);
        expect(find.text(':5173'), findsOneWidget);
        expect(find.text('8000'), findsOneWidget);
        expect(find.text('8080'), findsOneWidget);

        // Dismiss and reopen with all quick ports covered.
        await tester.tap(find.text('3000'));
        await tester.pumpAndSettle();

        await tester.pumpWidget(
          wrapSheetHost(
            onResult: (_) {},
            openSheet: (context) => showBrowserPortSheet(
              context,
              node: testNode,
              ports: const [3000, 5173],
              initialDetectedPorts: const [
                BrowserDetectedPort(port: 3000, name: 'next', known: true),
                BrowserDetectedPort(port: 5173, name: 'vite', known: true),
              ],
            ),
          ),
        );

        await tester.tap(find.text('open'));
        await tester.pumpAndSettle();

        expect(find.text('Running'), findsOneWidget);
        expect(find.text('Common ports'), findsNothing);
        expect(find.text('Custom port'), findsOneWidget);
      },
    );

    testWidgets(
      'async loading shows indicator without blocking Common ports or Custom port and updates once resolved',
      (tester) async {
        final completer = Completer<List<BrowserDetectedPort>>();
        int? picked;
        await tester.pumpWidget(
          wrapSheetHost(
            onResult: (value) => picked = value,
            openSheet: (context) => showBrowserPortSheet(
              context,
              node: testNode,
              ports: defaultBrowserPorts,
              loadDetectedPorts: (_) => completer.future,
            ),
          ),
        );

        await tester.tap(find.text('open'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));

        expect(find.text('Running'), findsOneWidget);
        expect(find.byKey(const ValueKey('browser-ports-loading')), findsOneWidget);
        // Common ports and Custom port remain interactive while loading.
        expect(find.text('3000'), findsOneWidget);
        expect(find.text('5173'), findsOneWidget);
        expect(find.text('Custom port'), findsOneWidget);

        completer.complete(const [
          BrowserDetectedPort(port: 5173, name: 'vite', known: true),
        ]);
        await tester.pumpAndSettle();

        expect(find.byKey(const ValueKey('browser-ports-loading')), findsNothing);
        expect(find.text('vite'), findsOneWidget);
        expect(find.text(':5173'), findsOneWidget);
        expect(find.text('5173'), findsNothing);

        await tester.tap(find.byKey(const ValueKey('detected-port-5173')));
        await tester.pumpAndSettle();
        expect(picked, 5173);
      },
    );

    testWidgets('Common ports can be tapped while async loader is still in flight', (
      tester,
    ) async {
      final completer = Completer<List<BrowserDetectedPort>>();
      int? picked;
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (value) => picked = value,
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            loadDetectedPorts: (_) => completer.future,
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      await tester.tap(find.text('8000'));
      await tester.pumpAndSettle();

      expect(picked, 8000);

      // Resolving after dispose must not throw setState after dispose.
      completer.complete(mockBrowserDetectedPorts);
      await tester.pump();
      expect(tester.takeException(), isNull);
    });

    testWidgets('empty loader result hides Running section cleanly', (
      tester,
    ) async {
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (_) {},
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            loadDetectedPorts: (_) async => const <BrowserDetectedPort>[],
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();

      expect(find.text('Running'), findsNothing);
      expect(find.text('Common ports'), findsOneWidget);
      expect(find.text('3000'), findsOneWidget);
      expect(find.text('Custom port'), findsOneWidget);
    });

    testWidgets('loader error hides Running section cleanly', (tester) async {
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (_) {},
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            loadDetectedPorts: (_) async => throw StateError('ctrl failed'),
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();

      expect(find.text('Running'), findsNothing);
      expect(find.text('Common ports'), findsOneWidget);
      expect(find.text('Custom port'), findsOneWidget);
      expect(tester.takeException(), isNull);
    });

    testWidgets('disposing before loader rejects does not throw', (
      tester,
    ) async {
      final completer = Completer<List<BrowserDetectedPort>>();
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (_) {},
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            loadDetectedPorts: (_) => completer.future,
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));

      // Pop the sheet before the loader finishes.
      await tester.tap(find.text('3000'));
      await tester.pumpAndSettle();

      completer.completeError(StateError('disconnected'));
      await tester.pump();
      expect(tester.takeException(), isNull);
    });

    testWidgets(
      'filters out-of-range ports and deduplicates duplicate detected ports',
      (tester) async {
        await tester.pumpWidget(
          wrapSheetHost(
            onResult: (_) {},
            openSheet: (context) => showBrowserPortSheet(
              context,
              node: testNode,
              ports: defaultBrowserPorts,
              loadDetectedPorts: (_) async => const [
                BrowserDetectedPort(port: 0, name: 'zero'),
                BrowserDetectedPort(port: -1, name: 'neg'),
                BrowserDetectedPort(port: 70000, name: 'high'),
                BrowserDetectedPort(port: 5173, name: 'vite', known: true),
                BrowserDetectedPort(port: 5173, name: 'node'),
              ],
            ),
          ),
        );

        await tester.tap(find.text('open'));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byKey(const ValueKey('detected-port-5173')), findsOneWidget);
        expect(find.text('vite'), findsOneWidget);
        expect(find.text('node'), findsNothing);
        expect(find.text('zero'), findsNothing);
        expect(find.text('neg'), findsNothing);
        expect(find.text('high'), findsNothing);
        expect(find.text(':0'), findsNothing);
      },
    );

    testWidgets(
      'truncates very long service names on narrow viewports without overflow',
      (tester) async {
        tester.view.devicePixelRatio = 1.0;
        tester.view.physicalSize = const Size(320, 640);
        addTearDown(tester.view.reset);

        const longName =
            'extremely-long-custom-development-server-process-name-that-exceeds-phone-width';
        await tester.pumpWidget(
          wrapSheetHost(
            onResult: (_) {},
            openSheet: (context) => showBrowserPortSheet(
              context,
              node: testNode,
              ports: defaultBrowserPorts,
              initialDetectedPorts: const [
                BrowserDetectedPort(port: 4321, name: longName, known: true),
              ],
            ),
          ),
        );

        await tester.tap(find.text('open'));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        expect(find.byKey(const ValueKey('detected-port-4321')), findsOneWidget);
        expect(find.text(':4321'), findsOneWidget);
      },
    );

    testWidgets('renders empty-name detected port cleanly and pops port on tap', (
      tester,
    ) async {
      int? picked;
      await tester.pumpWidget(
        wrapSheetHost(
          onResult: (value) => picked = value,
          openSheet: (context) => showBrowserPortSheet(
            context,
            node: testNode,
            ports: defaultBrowserPorts,
            initialDetectedPorts: const [
              BrowserDetectedPort(port: 9000, name: ''),
            ],
          ),
        ),
      );

      await tester.tap(find.text('open'));
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('detected-port-9000')), findsOneWidget);
      expect(find.text(':9000'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('detected-port-9000')));
      await tester.pumpAndSettle();
      expect(picked, 9000);
    });
  });
}

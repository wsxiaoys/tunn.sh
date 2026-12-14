import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_dev_preview_overlay.dart';

import 'terminal_dev_preview_test_support.dart';

void main() {
  group('Rewrite Host to localhost options sheet', () {
    test('TerminalDevPreviewSession defaults and helpers', () {
      final httpSession = TerminalDevPreviewSession.fromUrl(
        'http://laptop.tunn:5173/app',
        fallbackNodeName: 'laptop',
      )!;
      expect(httpSession.rewriteHostToLocalhost, isTrue);
      expect(httpSession.supportsRewriteHost, isTrue);
      expect(httpSession.effectiveRewriteHost, isTrue);
      expect(httpSession.localhostHostHeader, 'localhost:5173');

      final port80 = TerminalDevPreviewSession.fromUrl(
        'http://laptop.tunn/',
        fallbackNodeName: 'laptop',
      )!;
      expect(port80.localhostHostHeader, 'localhost');

      final httpsSession = TerminalDevPreviewSession.fromUrl(
        'https://laptop.tunn:8443/app',
        fallbackNodeName: 'laptop',
      )!;
      expect(httpsSession.rewriteHostToLocalhost, isFalse);
      expect(httpsSession.supportsRewriteHost, isFalse);
      expect(httpsSession.effectiveRewriteHost, isFalse);

      final toggledOff = httpSession.copyWith(rewriteHostToLocalhost: false);
      expect(toggledOff.effectiveRewriteHost, isFalse);
      expect(toggledOff == httpSession, isFalse);
      expect(
        toggledOff.copyWith(rewriteHostToLocalhost: true),
        equals(httpSession),
      );
      expect(
        toggledOff.copyWith(rewriteHostToLocalhost: true).hashCode,
        equals(httpSession.hashCode),
      );
    });

    testWidgets(
      'options button opens sheet, toggles rewrite host, notifies callback, and reloads',
      (tester) async {
        final toggledValues = <bool>[];
        var reloadCount = 0;

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalDevPreviewOverlay(
              session: const TerminalDevPreviewSession(
                nodeName: 'laptop',
                port: 5173,
                path: '/dashboard',
              ),
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              onReload: () => reloadCount += 1,
              devPreviewHost: DevPreviewHost.callbacks(
                onPreviewRewriteHostChanged: (_, enabled) =>
                    toggledValues.add(enabled),
              ),
              onFloat: () {},
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(TerminalDevPreviewOverlay.optionsButtonKey),
          findsOneWidget,
        );

        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.optionsButtonKey),
        );
        await tester.pumpAndSettle();

        expect(find.text('Dev Preview'), findsOneWidget);
        expect(find.text('http://laptop.tunn:5173'), findsOneWidget);
        expect(find.text('Rewrite Host to localhost'), findsOneWidget);
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);

        final switchFinder = find.byKey(
          const ValueKey('dev-preview-rewrite-host-switch'),
        );
        expect(tester.widget<Switch>(switchFinder).value, isTrue);

        // Toggle OFF
        await tester.tap(switchFinder);
        await tester.pumpAndSettle();

        expect(toggledValues, [false]);
        expect(reloadCount, 1);
        expect(tester.widget<Switch>(switchFinder).value, isFalse);
        expect(find.text('Sending Host: laptop.tunn:5173'), findsOneWidget);

        // Toggle ON via tile tap
        await tester.tap(
          find.byKey(const ValueKey('dev-preview-rewrite-host-tile')),
        );
        await tester.pumpAndSettle();

        expect(toggledValues, [false, true]);
        expect(reloadCount, 2);
        expect(tester.widget<Switch>(switchFinder).value, isTrue);
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
      },
    );

    testWidgets('disables switch on https:// dev preview sessions', (
      tester,
    ) async {
      final toggledValues = <bool>[];

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalDevPreviewOverlay(
            session: const TerminalDevPreviewSession(
              nodeName: 'laptop',
              port: 8443,
              scheme: 'https',
              rewriteHostToLocalhost: false,
            ),
            palette: AppPalette.tunn,
            brightness: Brightness.dark,
            devPreviewHost: DevPreviewHost.callbacks(
              onPreviewRewriteHostChanged: (_, enabled) =>
                  toggledValues.add(enabled),
            ),
            onFloat: () {},
          ),
        ),
      );
      await tester.pumpAndSettle();

      await tester.tap(
        find.byKey(TerminalDevPreviewOverlay.optionsButtonKey),
      );
      await tester.pumpAndSettle();

      expect(find.text('Only available for http:// pages'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('dev-preview-rewrite-host-switch')),
      );
      expect(sw.value, isFalse);
      expect(sw.onChanged, isNull);
      expect(toggledValues, isEmpty);
    });

    testWidgets(
      'TerminalPage wires resolvePreviewRewriteHost and onPreviewRewriteHostChanged',
      (tester) async {
        final resolvedUrls = <String>[];
        final changedEvents = <(String, bool)>[];
        var reloadCountWhenChanged = -1;
        late List<FakeDevPreviewBridge> bridges;

        final result = await pumpTerminalPageAndOpenDevPreview(
          tester,
          resolvePreviewRewriteHost: (url) {
            resolvedUrls.add(url);
            // Simulate a persisted OFF override for this origin.
            return false;
          },
          onPreviewRewriteHostChanged: (url, enabled) {
            changedEvents.add((url, enabled));
            reloadCountWhenChanged = bridges.single.reloadCount;
          },
        );
        bridges = result.bridges;

        expect(resolvedUrls, ['http://workstation-a.tunn:5173/dashboard']);

        // Open options sheet: switch reflects resolved false state.
        await tester.tap(
          find.byKey(TerminalDevPreviewOverlay.optionsButtonKey),
        );
        await tester.pumpAndSettle();
        final switchFinder = find.byKey(
          const ValueKey('dev-preview-rewrite-host-switch'),
        );
        expect(tester.widget<Switch>(switchFinder).value, isFalse);

        // Toggle ON: callback fires BEFORE bridge.reload().
        await tester.tap(switchFinder);
        await tester.pumpAndSettle();

        expect(changedEvents, [
          ('http://workstation-a.tunn:5173/dashboard', true),
        ]);
        expect(reloadCountWhenChanged, 0);
        expect(bridges.single.reloadCount, 1);
      },
    );
  });
}

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/browser/presentation/browser_page.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_address_bar.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/test_doubles.dart';
import 'browser_test_support.dart';

void main() {
  group('BrowserPageActionsSheet rewrite host toggle', () {
    Widget wrapSheet(BrowserPageActionsSheet sheet) {
      return MaterialApp(
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        ),
        home: Scaffold(body: sheet),
      );
    }

    testWidgets('hidden on non-.tunn pages', (tester) async {
      await tester.pumpWidget(
        wrapSheet(
          const BrowserPageActionsSheet(
            canCopyUrl: true,
            canUsePage: true,
            pageZoom: 1.0,
            canZoomIn: true,
            canZoomOut: true,
            standalone: false,
            pageTitle: 'Example',
            pageUrl: 'https://example.com',
            showRewriteHost: false,
          ),
        ),
      );

      expect(find.byKey(const ValueKey('page-action-rewrite-host')), findsNothing);
    });

    testWidgets('shows OFF state and pops toggleRewriteHost on tile & switch tap',
        (tester) async {
      BrowserPageAction? picked;

      await tester.pumpWidget(
        MaterialApp(
          theme: AppTheme.build(
            brightness: Brightness.dark,
            palette: AppPalette.tunn,
          ),
          home: Builder(
            builder: (context) => Scaffold(
              body: ElevatedButton(
                onPressed: () async {
                  picked = await showModalBottomSheet<BrowserPageAction>(
                    context: context,
                    builder: (_) => const BrowserPageActionsSheet(
                      canCopyUrl: true,
                      canUsePage: true,
                      pageZoom: 1.0,
                      canZoomIn: true,
                      canZoomOut: true,
                      standalone: false,
                      pageTitle: 'Vite',
                      pageUrl: 'http://laptop.tunn:5173',
                      showRewriteHost: true,
                      canRewriteHost: true,
                      rewriteHostEnabled: false,
                      rewriteHostTarget: 'localhost:5173',
                    ),
                  );
                },
                child: const Text('Open'),
              ),
            ),
          ),
        ),
      );

      // Tap tile -> pops toggleRewriteHost
      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();

      expect(find.text('Rewrite Host to localhost'), findsOneWidget);
      expect(find.text('Bypass dev server host checks'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isFalse);

      await tester.tap(find.byKey(const ValueKey('page-action-rewrite-host')));
      await tester.pumpAndSettle();
      expect(picked, BrowserPageAction.toggleRewriteHost);

      // Reopen and tap switch directly -> pops toggleRewriteHost
      picked = null;
      await tester.tap(find.text('Open'));
      await tester.pumpAndSettle();
      await tester.tap(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      await tester.pumpAndSettle();
      expect(picked, BrowserPageAction.toggleRewriteHost);
    });

    testWidgets('shows ON state with localhost target subtitle', (tester) async {
      await tester.pumpWidget(
        wrapSheet(
          const BrowserPageActionsSheet(
            canCopyUrl: true,
            canUsePage: true,
            pageZoom: 1.0,
            canZoomIn: true,
            canZoomOut: true,
            standalone: false,
            pageTitle: 'Vite',
            pageUrl: 'http://laptop.tunn:5173',
            showRewriteHost: true,
            canRewriteHost: true,
            rewriteHostEnabled: true,
            rewriteHostTarget: 'localhost:5173',
          ),
        ),
      );

      expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isTrue);
    });

    testWidgets('disabled on https://*.tunn pages', (tester) async {
      await tester.pumpWidget(
        wrapSheet(
          const BrowserPageActionsSheet(
            canCopyUrl: true,
            canUsePage: true,
            pageZoom: 1.0,
            canZoomIn: true,
            canZoomOut: true,
            standalone: false,
            pageTitle: 'Secure',
            pageUrl: 'https://laptop.tunn:5173',
            showRewriteHost: true,
            canRewriteHost: false,
            rewriteHostEnabled: true,
          ),
        ),
      );

      expect(find.text('Only available for http:// pages'), findsOneWidget);
      final sw = tester.widget<Switch>(
        find.byKey(const ValueKey('page-action-rewrite-host-switch')),
      );
      expect(sw.value, isFalse);
      expect(sw.onChanged, isNull);
    });
  });

  group('BrowserAddressBar rewrite host badge', () {
    testWidgets('shows localhost badge only when rewriteHostActive is true', (
      tester,
    ) async {
      final controller = TextEditingController(text: 'laptop.tunn:5173');
      final focusNode = FocusNode();
      addTearDown(controller.dispose);
      addTearDown(focusNode.dispose);

      Widget buildBar({required bool active}) => MaterialApp(
        theme: AppTheme.build(
          brightness: Brightness.dark,
          palette: AppPalette.tunn,
        ),
        home: Scaffold(
          body: BrowserAddressBar(
            controller: controller,
            focusNode: focusNode,
            url: 'http://laptop.tunn:5173',
            accent: AppPalette.tunn.accentFor(Brightness.dark),
            editing: false,
            rewriteHostActive: active,
            onTap: () {},
            onSubmitted: (_) {},
            onChanged: (_) {},
          ),
        ),
      );

      await tester.pumpWidget(buildBar(active: false));
      expect(
        find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
        findsNothing,
      );

      await tester.pumpWidget(buildBar(active: true));
      expect(
        find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
        findsOneWidget,
      );
      expect(find.text('localhost'), findsOneWidget);
    });
  });

  group('BrowserPage end-to-end rewrite host toggle', () {
    late FakeBrowserDriverFactory factory;

    setUp(() => factory = FakeBrowserDriverFactory());
    tearDown(() => factory.disposeAll());

    testWidgets(
      'toggling reloads active tab, shows toast, updates badge, and persists in reopened sheet',
      (tester) async {
        final workspace = BrowserWorkspaceController(
          startProxy: () async => testSocksEndpoint,
          createDriver: factory.call,
        );
        addTearDown(workspace.dispose);
        await workspace.ensureProxy();
        workspace.newTab(url: 'http://laptop.tunn:5173');

        final roomController = RoomController(
          InMemoryRoomRepository(paired: true),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'meng',
              nodes: [RoomNode(name: 'laptop', online: true)],
            ),
          ),
        );
        await roomController.init();

        await tester.pumpWidget(
          MaterialApp(
            theme: AppTheme.build(
              brightness: Brightness.dark,
              palette: AppPalette.tunn,
            ),
            home: BrowserPage(
              workspace: workspace,
              roomController: roomController,
              palette: AppPalette.tunn,
            ),
          ),
        );
        await tester.pumpAndSettle();

        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsNothing,
        );
        expect(factory.drivers.single.reloads, 0);

        // Open page actions sheet and toggle ON.
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Bypass dev server host checks'), findsOneWidget);

        await tester.tap(
          find.byKey(const ValueKey('page-action-rewrite-host')),
        );
        await tester.pumpAndSettle();

        expect(workspace.activeRewriteHost, isTrue);
        expect(factory.drivers.single.reloads, 1);
        expect(find.text('Host rewrite on · localhost:5173'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsOneWidget,
        );

        // Reopen sheet -> shows ON state and target subtitle.
        await tester.tap(find.byTooltip('More'));
        await tester.pumpAndSettle();
        expect(find.text('Sending Host: localhost:5173'), findsOneWidget);
        final swOn = tester.widget<Switch>(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        expect(swOn.value, isTrue);

        // Toggle OFF -> reloads, shows off toast, removes badge.
        await tester.tap(
          find.byKey(const ValueKey('page-action-rewrite-host-switch')),
        );
        await tester.pumpAndSettle();

        expect(workspace.activeRewriteHost, isFalse);
        expect(factory.drivers.single.reloads, 2);
        expect(find.text('Host rewrite off'), findsOneWidget);
        expect(
          find.byKey(const ValueKey('address-bar-rewrite-host-badge')),
          findsNothing,
        );
      },
    );
  });
}

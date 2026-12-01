import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/browser_page.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import 'browser_test_support.dart';

void main() {
  late FakeBrowserWebViewDriver driver;

  setUp(() => driver = FakeBrowserWebViewDriver());
  tearDown(() => driver.dispose());

  BrowserController readyController() {
    final controller = BrowserController(
      startProxy: () async => testSocksEndpoint,
      webView: driver,
    );
    addTearDown(controller.dispose);
    return controller;
  }

  Widget wrap(
    BrowserController controller, {
    List<RoomNode> nodes = const [],
    String? initialUrl,
    RoomNode? presetNode,
  }) {
    return MaterialApp(
      theme: AppTheme.build(
        brightness: Brightness.dark,
        palette: AppPalette.catppuccin,
      ),
      home: BrowserPage(
        controller: controller,
        nodes: nodes,
        palette: AppPalette.catppuccin,
        initialUrl: initialUrl,
        presetNode: presetNode,
      ),
    );
  }

  testWidgets('renders the empty home with the online nodes only',
      (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(
      wrap(
        controller,
        nodes: const [
          RoomNode(name: 'laptop', online: true, platform: 'darwin/arm64'),
          RoomNode(name: 'gpu', online: false),
        ],
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('laptop'), findsOneWidget);
    expect(find.text('darwin/arm64'), findsOneWidget);
    expect(find.text('gpu'), findsNothing);
    expect(find.text('NODES'), findsOneWidget);
    expect(find.text('Nodes'), findsOneWidget);
    expect(find.textContaining('Nothing yet'), findsOneWidget);
  });

  testWidgets('shows the starting spinner while the proxy starts',
      (tester) async {
    final controller = BrowserController(
      startProxy: () => Future<TunnSocksEndpoint>.delayed(
        const Duration(seconds: 30),
        () => testSocksEndpoint,
      ),
      webView: driver,
    );
    addTearDown(controller.dispose);

    await tester.pumpWidget(wrap(controller));
    await tester.pump();

    expect(find.byType(CircularProgressIndicator), findsOneWidget);
  });

  testWidgets('reports the unavailable state when the proxy cannot start',
      (tester) async {
    final controller = BrowserController(
      startProxy: () async => throw const AppFailure('no engine'),
      webView: driver,
    );
    addTearDown(controller.dispose);
    await controller.ensureProxy();

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    expect(find.text('Browsing is unavailable'), findsOneWidget);
    expect(find.textContaining('no engine'), findsOneWidget);
    expect(find.text('Retry'), findsOneWidget);
  });

  testWidgets('submitting the address bar dispatches the normalized URL',
      (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    await tester.enterText(find.byType(TextField), 'laptop.tunn:8080');
    await tester.testTextInput.receiveAction(TextInputAction.go);
    await tester.pumpAndSettle();

    expect(driver.loads, ['http://laptop.tunn:8080']);
    expect(find.text('http://laptop.tunn:8080'), findsOneWidget);
  });

  testWidgets('an initial URL loads without typing', (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(
      wrap(controller, initialUrl: 'laptop.tunn:3000'),
    );
    await tester.pumpAndSettle();

    expect(driver.loads, ['http://laptop.tunn:3000']);
  });

  testWidgets('back and forward reflect the reported navigation state',
      (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    driver.navigation.value = navigationState(canGoBack: true);
    await tester.pump();

    await tester.tap(find.byTooltip('Back'));
    await tester.pump();
    expect(driver.backs, 1);

    final forward = tester.widget<IconButton>(
      find.ancestor(
        of: find.byTooltip('Forward'),
        matching: find.byType(IconButton),
      ),
    );
    expect(forward.onPressed, isNull);

    driver.navigation.value = navigationState(
      canGoBack: true,
      canGoForward: true,
    );
    await tester.pump();

    await tester.tap(find.byTooltip('Forward'));
    await tester.pump();
    expect(driver.forwards, 1);

    await tester.tap(find.byTooltip('Reload'));
    await tester.pump();
    expect(driver.reloads, 1);
  });

  testWidgets('a load error renders a retry action', (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(wrap(controller));
    await tester.pumpAndSettle();

    driver.navigation.value = navigationState(url: 'http://gpu.tunn:3000');
    driver.error.value = const BrowserLoadError(
      url: 'http://gpu.tunn:3000',
      code: 1,
      message: 'Could not connect to the server.',
    );
    await tester.pump();

    expect(find.text('Retry'), findsOneWidget);

    await tester.tap(find.text('Retry'));
    await tester.pump();

    expect(driver.clears, 1);
    expect(driver.loads, ['http://gpu.tunn:3000']);
  });

  testWidgets('the Nodes picker lists the online nodes', (tester) async {
    final controller = readyController();
    await controller.ensureProxy();

    await tester.pumpWidget(
      wrap(
        controller,
        nodes: const [
          RoomNode(name: 'laptop', online: true),
          RoomNode(name: 'gpu', online: false),
        ],
      ),
    );
    await tester.pumpAndSettle();

    await tester.tap(find.text('Nodes'));
    await tester.pumpAndSettle();

    // The node appears once on the home list and once in the picker.
    expect(find.text('laptop'), findsNWidgets(2));
    expect(find.text('gpu'), findsNothing);
  });

  testWidgets('the port picker offers the quick ports', (tester) async {
    const node = RoomNode(name: 'laptop', online: true);
    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => showBrowserPortSheet(
                context,
                node: node,
                ports: defaultBrowserPorts,
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('open'));
    await tester.pumpAndSettle();

    expect(find.text('3000'), findsOneWidget);
    expect(find.text('5173'), findsOneWidget);
    expect(find.text('8000'), findsOneWidget);
    expect(find.text('8080'), findsOneWidget);
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('the port sheet stays above the soft keyboard', (tester) async {
    const node = RoomNode(name: 'laptop', online: true);
    // A keyboard takes the bottom third of the screen (values are physical px).
    tester.view.viewInsets = const FakeViewPadding(bottom: 900);
    addTearDown(tester.view.reset);

    await tester.pumpWidget(
      MaterialApp(
        home: Scaffold(
          body: Builder(
            builder: (context) => TextButton(
              onPressed: () => showBrowserPortSheet(
                context,
                node: node,
                ports: defaultBrowserPorts,
              ),
              child: const Text('open'),
            ),
          ),
        ),
      ),
    );

    await tester.tap(find.text('open'));
    await tester.pumpAndSettle();

    final dpr = tester.view.devicePixelRatio;
    final keyboardTop = tester.view.physicalSize.height / dpr - 900 / dpr;

    // The custom-port field sits fully above the keyboard's top edge.
    final field = tester.getRect(find.byType(TextField));
    expect(field.bottom, lessThanOrEqualTo(keyboardTop));
    expect(find.text('Custom port'), findsOneWidget);
  });

  testWidgets('a preset node opens its port picker on first paint',
      (tester) async {
    final controller = readyController();
    await controller.ensureProxy();
    const node = RoomNode(name: 'laptop', online: true);

    await tester.pumpWidget(
      wrap(controller, nodes: const [node], presetNode: node),
    );
    await tester.pumpAndSettle();

    expect(find.text('8080'), findsOneWidget);
    expect(find.textContaining('http://laptop.tunn'), findsOneWidget);
  });
}

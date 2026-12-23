import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/onboarding_page.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';

import '../../support/room_doubles.dart';

const _link = 'https://app.tunn.sh/#t=secret123';

void _setViewport(
  WidgetTester tester,
  Size logicalSize, {
  double devicePixelRatio = 2.0,
  double topPadding = 24,
  double bottomPadding = 20,
  double keyboardInset = 0,
}) {
  debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
  addTearDown(() => debugDefaultTargetPlatformOverride = null);
  tester.view.physicalSize = logicalSize * devicePixelRatio;
  tester.view.devicePixelRatio = devicePixelRatio;
  tester.view.padding = FakeViewPadding(
    top: topPadding * devicePixelRatio,
    bottom: bottomPadding * devicePixelRatio,
  );
  if (keyboardInset > 0) {
    tester.view.viewInsets = FakeViewPadding(
      bottom: keyboardInset * devicePixelRatio,
    );
  }
  addTearDown(tester.view.reset);
}

Widget _buildApp(
  RoomController controller, {
  Brightness brightness = Brightness.dark,
  VoidCallback? onOpenDemo,
}) {
  return MaterialApp(
    theme: AppTheme.build(
      brightness: brightness,
      palette: AppPalette.catppuccin,
    ),
    home: ListenableBuilder(
      listenable: controller,
      builder: (context, _) => OnboardingPage(
        controller: controller,
        palette: AppPalette.catppuccin,
        scanQr: (_) async => null,
        onOpenDemo: onOpenDemo ?? () {},
      ),
    ),
  );
}

void main() {
  group('OnboardingPage wide & tablet layouts', () {
    testWidgets(
      'iPad landscape (1194x834) renders a constrained two-column layout',
      (tester) async {
        _setViewport(tester, const Size(1194, 834));
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        await controller.init();

        await tester.pumpWidget(_buildApp(controller));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);

        final page = tester.getRect(find.byType(OnboardingPage));
        final header = tester.getRect(
          find.byKey(const ValueKey('onboarding-header')),
        );
        final panel = tester.getRect(
          find.byKey(const ValueKey('onboarding-panel')),
        );
        final demo = tester.getRect(
          find.byKey(const ValueKey('onboarding-demo')),
        );

        // Two-column composition: header on the left, pairing panel on the right.
        expect(header.left, lessThan(panel.left));
        expect(header.right, lessThan(panel.left));
        // Vertically balanced rather than stacked.
        expect(header.top, lessThan(panel.bottom));
        expect(panel.top, lessThan(header.bottom));

        // Panel width is constrained (~440-480dp), not stretched across 1194dp.
        expect(panel.width, inInclusiveRange(420, 480));
        // Overall two-column composition is constrained and horizontally centred.
        final totalWidth = panel.right - header.left;
        expect(totalWidth, lessThanOrEqualTo(920.5));
        final leftMargin = header.left - page.left;
        final rightMargin = page.right - panel.right;
        expect((leftMargin - rightMargin).abs(), lessThanOrEqualTo(1.0));
        expect(leftMargin, greaterThan(80));

        // Demo entry sits directly below the pairing panel in the right column.
        expect(demo.left, closeTo(panel.left, 0.5));
        expect(demo.width, closeTo(panel.width, 0.5));
        expect(demo.top - panel.bottom, inInclusiveRange(8, 16));
      },
    );

    testWidgets(
      'iPad landscape (1194x834) supports light mode and pairing states without overflow',
      (tester) async {
        _setViewport(tester, const Size(1194, 834));
        final pairing = ScriptedNativePairing();
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(
            info: const RoomInfo(
              room: 'ab12',
              self: 'ipad',
              nodes: [RoomNode(name: 'laptop', status: NodeStatus.online)],
            ),
          ),
          pairingClient: pairing.client,
        );
        await controller.init();

        await tester.pumpWidget(
          _buildApp(controller, brightness: Brightness.light),
        );
        await tester.pumpAndSettle();
        expect(tester.takeException(), isNull, reason: 'light idle');

        unawaited(controller.pairWithLink(_link));
        await tester.pump();
        await tester.pump();
        pairing.push({
          'type': 'pending',
          'fingerprint': 'SHA256:q7Lx2vN0d4mJ8kR1pWfT6yHcB3sZ9uEaGiOoQnVbXlM',
        });
        await tester.pump();
        await tester.pump();
        expect(find.textContaining('SHA256:q7Lx'), findsOneWidget);
        expect(tester.takeException(), isNull, reason: 'light pairing pending');

        pairing.push({
          'type': 'error',
          'code': 'pairing',
          'error': 'pairing link expired or already used',
        });
        await tester.pump();
        await tester.pump();
        expect(
          find.text('Pairing link expired or already used'),
          findsOneWidget,
        );
        expect(tester.takeException(), isNull, reason: 'light pairing error');
      },
    );

    testWidgets(
      'iPad portrait (834x1194) renders a centred constrained single column without overflow',
      (tester) async {
        _setViewport(tester, const Size(834, 1194));
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        await controller.init();

        await tester.pumpWidget(_buildApp(controller));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);

        final page = tester.getRect(find.byType(OnboardingPage));
        final header = tester.getRect(
          find.byKey(const ValueKey('onboarding-header')),
        );
        final panel = tester.getRect(
          find.byKey(const ValueKey('onboarding-panel')),
        );
        final demo = tester.getRect(
          find.byKey(const ValueKey('onboarding-demo')),
        );

        // Single-column composition: header stacked above panel and demo.
        expect(header.bottom, lessThan(panel.top));
        expect(panel.bottom, lessThan(demo.top));

        // Constrained width (<= 520dp), not stretched across 794dp.
        expect(panel.width, lessThanOrEqualTo(520.0));
        expect(panel.width, greaterThanOrEqualTo(480.0));
        expect(demo.width, closeTo(panel.width, 0.5));

        // Centred horizontally on the viewport.
        final leftMargin = panel.left - page.left;
        final rightMargin = page.right - panel.right;
        expect((leftMargin - rightMargin).abs(), lessThanOrEqualTo(1.0));
        expect(leftMargin, greaterThan(100));
      },
    );

    testWidgets(
      'iPad landscape (1194x834) scrolls cleanly with a soft-keyboard inset',
      (tester) async {
        _setViewport(tester, const Size(1194, 834), keyboardInset: 350);
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        await controller.init();

        await tester.pumpWidget(_buildApp(controller));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);

        await tester.drag(
          find.byType(SingleChildScrollView),
          const Offset(0, -400),
        );
        await tester.pumpAndSettle();
        expect(find.text('Try the demo').hitTestable(), findsOneWidget);
        expect(tester.takeException(), isNull);
      },
    );

    testWidgets(
      'wide breakpoint (900x700) renders two-column layout without overflow',
      (tester) async {
        _setViewport(tester, const Size(900, 700));
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        await controller.init();

        await tester.pumpWidget(_buildApp(controller));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        final header = tester.getRect(
          find.byKey(const ValueKey('onboarding-header')),
        );
        final panel = tester.getRect(
          find.byKey(const ValueKey('onboarding-panel')),
        );
        expect(header.left, lessThan(panel.left));
        expect(header.right, lessThan(panel.left));
        expect(panel.width, lessThanOrEqualTo(480.0));
      },
    );

    testWidgets(
      'iPhone landscape (932x430) keeps the master full-width single-column layout and phone copy',
      (tester) async {
        _setViewport(tester, const Size(932, 430));
        final controller = RoomController(
          InMemoryRoomRepository(),
          FakeRoomClient(),
        );
        await controller.init();

        await tester.pumpWidget(_buildApp(controller));
        await tester.pumpAndSettle();

        expect(tester.takeException(), isNull);
        final header = tester.getRect(
          find.byKey(const ValueKey('onboarding-header')),
        );
        final panel = tester.getRect(
          find.byKey(const ValueKey('onboarding-panel')),
        );
        expect(header.bottom, lessThan(panel.top));
        // No iPad-style max-width cap on an iPhone landscape window.
        expect(panel.width, closeTo(932 - 40, 1.0));
        expect(
          find.text(
            'Reach the machines in your tunn.sh room\nfrom this phone.',
          ),
          findsOneWidget,
        );
      },
    );
  });
}

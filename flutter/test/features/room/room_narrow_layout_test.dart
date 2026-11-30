import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/room/data/netcheck_probe.dart';
import 'package:conduit/features/room/domain/netcheck_result.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/onboarding_page.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/room/presentation/room_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

/// A probe that resolves immediately, so the header's NAT reading does not
/// leave a spinner animating forever (which would hang `pumpAndSettle`).
class _FakeNetcheckProbe implements NetcheckProbe {
  @override
  Future<NetcheckResult> run(String relay) async => const NetcheckResult(
    nat: 'cone',
    external: '1.2.3.4:5678',
    relayRtt: null,
    relayRegion: '',
  );
}

/// iPhone 13/14 portrait, in physical pixels (3x device pixel ratio).
const _iphonePortraitPhysical = Size(390 * 3, 844 * 3);

void _setIphonePortrait(WidgetTester tester, {double keyboardInset = 0}) {
  tester.view.physicalSize = _iphonePortraitPhysical;
  tester.view.devicePixelRatio = 3.0;
  // Notch + home indicator, in PHYSICAL pixels.
  tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
  if (keyboardInset > 0) {
    tester.view.viewInsets = FakeViewPadding(bottom: keyboardInset * 3);
  }
  addTearDown(tester.view.reset);
}

void main() {
  Future<RoomController> readyController(List<RoomNode> nodes) async {
    final repository = InMemoryRoomRepository(paired: true);
    final client = FakeRoomClient(
      info: RoomInfo(room: 'ab12', self: 'meng', admin: true, nodes: nodes),
    );
    final controller = RoomController(repository, client);
    await controller.init();
    return controller;
  }

  Widget roomPage(RoomController controller) {
    final workspace = TerminalWorkspaceController(
      NoNetworkTerminalRepository(),
    );
    addTearDown(workspace.dispose);
    return MaterialApp(
      home: RoomPage(
        controller: controller,
        workspace: workspace,
        palette: AppPalette.catppuccin,
        onOpenTerminal: (_) {},
        onOpenFiles: (_) {},
        onOpenAppearance: () {},
        onOpenTrustedKeys: () {},
        onLock: () {},
        netcheckProbe: _FakeNetcheckProbe(),
      ),
    );
  }

  testWidgets('onboarding fits an iPhone portrait with safe-area padding', (
    tester,
  ) async {
    _setIphonePortrait(tester);
    final repository = InMemoryRoomRepository();
    final controller = RoomController(repository, FakeRoomClient());
    await controller.init();
    expect(controller.status, RoomStatus.needsSetup);

    await tester.pumpWidget(
      MaterialApp(
        home: OnboardingPage(
          controller: controller,
          palette: AppPalette.catppuccin,
        ),
      ),
    );
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('Add this public key to your room'), findsOneWidget);
    expect(find.text('Connect'), findsOneWidget);
    expect(find.text('Host'), findsOneWidget);
    expect(find.text('Port'), findsOneWidget);
  });

  testWidgets('room list with a long node name fits an iPhone portrait', (
    tester,
  ) async {
    _setIphonePortrait(tester);
    final controller = await readyController(const [
      RoomNode(
        name: 'a-very-long-node-name-that-would-overflow-a-single-line-row',
        online: true,
        platform: 'darwin/arm64',
        note: 'a deliberately long note to exercise the two-line subtitle '
            'with ellipsis on a narrow phone',
      ),
      RoomNode(name: 'gpu', online: false),
      RoomNode(name: 'laptop', online: true, note: 'my laptop'),
    ]);

    await tester.pumpWidget(roomPage(controller));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('ab12'), findsOneWidget);
    expect(find.text('gpu'), findsOneWidget);
    expect(find.text('laptop'), findsOneWidget);
  });

  testWidgets('room list fits with a soft-keyboard inset', (tester) async {
    _setIphonePortrait(tester, keyboardInset: 336);
    final controller = await readyController(const [
      RoomNode(name: 'laptop', online: true),
    ]);

    await tester.pumpWidget(roomPage(controller));
    await tester.pumpAndSettle();

    expect(tester.takeException(), isNull);
    expect(find.text('laptop'), findsOneWidget);
  });
}

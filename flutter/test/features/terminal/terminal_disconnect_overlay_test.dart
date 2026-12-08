import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';

void main() {
  Future<void> pumpOverlay(
    WidgetTester tester, {
    required bool isReconnecting,
    bool failed = false,
    VoidCallback? onReconnect,
  }) {
    return tester.pumpWidget(
      MaterialApp(
        home: TerminalDisconnectedOverlay(
          isReconnecting: isReconnecting,
          failed: failed,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          onReconnect: onReconnect ?? () {},
        ),
      ),
    );
  }

  testWidgets('offers Reconnect when no retry is pending', (tester) async {
    var reconnected = false;
    await pumpOverlay(
      tester,
      isReconnecting: false,
      onReconnect: () => reconnected = true,
    );

    expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
    expect(find.text('Connection lost'), findsOneWidget);
    expect(find.text('Reconnect'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsNothing);

    await tester.tap(find.text('Reconnect'));
    expect(reconnected, isTrue);
  });

  testWidgets('reports progress while an automatic retry is pending', (
    tester,
  ) async {
    await pumpOverlay(tester, isReconnecting: true);

    expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
    expect(find.text('Reconnecting…'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);
    expect(find.text('Reconnect'), findsNothing);
  });

  testWidgets('distinguishes a failed connect from a dropped session', (
    tester,
  ) async {
    await pumpOverlay(tester, isReconnecting: false, failed: true);

    expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
    expect(find.text("Couldn't connect"), findsOneWidget);
    expect(find.text('Connection lost'), findsNothing);
  });
}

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
    var reconnectCalls = 0;
    await pumpOverlay(
      tester,
      isReconnecting: false,
      onReconnect: () => reconnectCalls += 1,
    );

    expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
    expect(find.text('Connection lost'), findsOneWidget);
    expect(find.text('Reconnect'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsNothing);

    await tester.tap(find.text('Reconnect'));
    expect(reconnectCalls, 1);

    // Tapping the scrim outside the Reconnect button also fires once.
    final overlayRect = tester.getRect(find.byType(TerminalDisconnectedOverlay));
    final scrimPoint = overlayRect.topLeft + const Offset(16, 16);
    expect(tester.getRect(find.text('Reconnect')).contains(scrimPoint), isFalse);
    await tester.tapAt(scrimPoint);
    expect(reconnectCalls, 2);
  });

  testWidgets('reports progress while an automatic retry is pending', (
    tester,
  ) async {
    var reconnectCalls = 0;
    await pumpOverlay(
      tester,
      isReconnecting: true,
      onReconnect: () => reconnectCalls += 1,
    );

    expect(find.byType(TunnSurfaceOverlay), findsOneWidget);
    expect(find.text('Reconnecting…'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsOneWidget);
    expect(find.text('Reconnect'), findsNothing);

    // Tapping the scrim while already reconnecting is a no-op.
    await tester.tapAt(
      tester.getRect(find.byType(TerminalDisconnectedOverlay)).topLeft +
          const Offset(16, 16),
    );
    expect(reconnectCalls, 0);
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

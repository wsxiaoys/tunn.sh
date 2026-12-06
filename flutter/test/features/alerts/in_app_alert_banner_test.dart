import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/app_theme.dart';
import 'package:conduit/features/alerts/domain/agent_alert_event.dart';
import 'package:conduit/features/alerts/presentation/in_app_alert_banner.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/widgets/agent_harness_icon.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  const blockedEvent = AgentAlertEvent(
    nodeName: 'workstation-a',
    tab: 'pane-2',
    app: 'claude',
    title: 'fix-auth',
    cwdLabel: 'tunn.sh',
    status: AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
      msg: 'Allow running cargo test?',
    ),
    since: '2026-12-06T09:01:00Z',
  );

  const errorEvent = AgentAlertEvent(
    nodeName: 'build-box',
    tab: 'pane-4',
    title: 'deploy',
    status: AgentStatus(
      state: AgentState.error,
      msg: 'Exit code 1 in build step',
    ),
    since: '2026-12-06T09:02:00Z',
  );

  Widget wrapBanner({
    required AgentAlertEvent? alert,
    int overflowCount = 0,
    Brightness brightness = Brightness.dark,
    ValueChanged<AgentAlertEvent>? onTapAlert,
    VoidCallback? onTapOverflow,
    VoidCallback? onDismiss,
    Widget? bodyBelow,
  }) {
    return MaterialApp(
      theme: AppTheme.build(
        brightness: brightness,
        palette: AppPalette.tunn,
      ),
      home: Scaffold(
        body: Stack(
          children: [
            bodyBelow ?? const SizedBox.expand(),
            Positioned(
              top: 0,
              left: 0,
              right: 0,
              child: InAppAlertBanner(
                alert: alert,
                overflowCount: overflowCount,
                palette: AppPalette.tunn,
                onTapAlert: onTapAlert ?? (_) {},
                onTapOverflow: onTapOverflow ?? () {},
                onDismiss: onDismiss ?? () {},
              ),
            ),
          ],
        ),
      ),
    );
  }

  testWidgets('renders blocked alert in dark and light themes without overflow on narrow screens', (
    tester,
  ) async {
    tester.view.physicalSize = const Size(320, 640);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    for (final brightness in [Brightness.dark, Brightness.light]) {
      await tester.pumpWidget(
        wrapBanner(alert: blockedEvent, brightness: brightness),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(find.byKey(const ValueKey('in-app-alert-overflow')), findsNothing);
      expect(find.byType(AgentHarnessIcon), findsOneWidget);
      expect(find.text('workstation-a'), findsOneWidget);
      expect(find.text('fix-auth'), findsOneWidget);
      expect(find.text('Blocked'), findsOneWidget);
      expect(find.text('Allow running cargo test?'), findsOneWidget);
      expect(tester.takeException(), isNull);
    }
  });

  testWidgets('constrains max width on wide screens and shows generic-title cwd fallback + kind subtitle', (
    tester,
  ) async {
    tester.view.physicalSize = const Size(1024, 768);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    const genericTitleEvent = AgentAlertEvent(
      nodeName: 'dev-node',
      tab: 'pane-1',
      app: 'claude',
      title: 'Claude Code',
      cwdLabel: 'backend-api',
      status: AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.question,
      ),
      since: '2026-12-06T09:03:00Z',
    );

    await tester.pumpWidget(wrapBanner(alert: genericTitleEvent));
    await tester.pumpAndSettle();

    expect(find.text('dev-node'), findsOneWidget);
    expect(find.text('backend-api'), findsOneWidget);
    expect(find.text('Blocked'), findsOneWidget);
    expect(find.text('Needs answer'), findsOneWidget);

    final cardBox = tester.getSize(
      find.byKey(const ValueKey('in-app-alert-card')),
    );
    expect(cardBox.width, lessThanOrEqualTo(520));
  });

  testWidgets('tapping main card vs +N overflow pill routes to distinct callbacks', (
    tester,
  ) async {
    AgentAlertEvent? tappedAlert;
    var overflowTapped = 0;

    await tester.pumpWidget(
      wrapBanner(
        alert: errorEvent,
        overflowCount: 2,
        onTapAlert: (e) => tappedAlert = e,
        onTapOverflow: () => overflowTapped += 1,
      ),
    );
    await tester.pumpAndSettle();

    expect(find.text('Error'), findsOneWidget);
    expect(find.text('+2'), findsOneWidget);
    expect(find.byKey(const ValueKey('in-app-alert-overflow')), findsOneWidget);

    await tester.tap(find.byKey(const ValueKey('in-app-alert-overflow')));
    await tester.pump();
    expect(overflowTapped, 1);
    expect(tappedAlert, isNull);

    await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
    await tester.pump();
    expect(tappedAlert, errorEvent);
    expect(overflowTapped, 1);
  });

  testWidgets('swipe up dismisses cleanly and calls onDismiss', (tester) async {
    var dismissCount = 0;

    await tester.pumpWidget(
      wrapBanner(
        alert: blockedEvent,
        onDismiss: () => dismissCount += 1,
      ),
    );
    await tester.pumpAndSettle();

    await tester.fling(
      find.byKey(const ValueKey('in-app-alert-card')),
      const Offset(0, -300),
      1000,
    );
    await tester.pumpAndSettle();

    expect(dismissCount, 1);
    expect(find.byKey(const ValueKey('in-app-alert-card')), findsNothing);
    expect(tester.takeException(), isNull);
  });

  testWidgets('does not steal focus from an active text input when appearing or tapped', (
    tester,
  ) async {
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    var tapped = 0;

    Widget buildHarness(AgentAlertEvent? alert) => wrapBanner(
      alert: alert,
      onTapAlert: (_) => tapped += 1,
      bodyBelow: Center(
        child: TextField(focusNode: focusNode),
      ),
    );

    await tester.pumpWidget(buildHarness(null));
    await tester.pumpAndSettle();

    focusNode.requestFocus();
    await tester.pump();
    expect(focusNode.hasFocus, isTrue);

    // Banner appears while text field has focus.
    await tester.pumpWidget(buildHarness(blockedEvent));
    await tester.pumpAndSettle();
    expect(focusNode.hasFocus, isTrue);

    // Tapping the banner must not steal focus away from the text field.
    await tester.tap(find.byKey(const ValueKey('in-app-alert-card')));
    await tester.pump();
    expect(tapped, 1);
    expect(focusNode.hasFocus, isTrue);
  });
}

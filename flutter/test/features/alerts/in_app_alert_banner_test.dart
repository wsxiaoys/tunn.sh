import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/app_theme.dart';
import 'package:tunn_app/features/alerts/domain/agent_alert_event.dart';
import 'package:tunn_app/features/alerts/presentation/in_app_alert_banner.dart';

void main() {
  const blockedEvent = AgentAlertEvent(
    nodeName: 'workstation-a',
    tab: 'pane-2',
    app: 'claude',
    title: 'fix-auth',
    cwd: '~/Projects/tunn.sh',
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
      expect(find.text('Allow running cargo test?'), findsOneWidget);
      expect(find.text('workstation-a:~/P/tunn.sh'), findsOneWidget);
      final pill = tester.widget<TunnStatusPill>(find.byType(TunnStatusPill));
      expect(pill.label, 'Permission');
      expect(pill.compact, isTrue);
      expect(tester.takeException(), isNull);
    }
  });

  testWidgets('constrains max width on wide screens and shows kind line 1 + SSH host:location + compact pill', (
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

    expect(find.text('Needs answer'), findsOneWidget);
    expect(find.text('dev-node:backend-api'), findsOneWidget);
    expect(find.text('Answer'), findsOneWidget);

    final cardBox = tester.getSize(
      find.byKey(const ValueKey('in-app-alert-card')),
    );
    expect(cardBox.width, lessThanOrEqualTo(520));
  });

  testWidgets('tapping main card vs neutral +N overflow chip routes to distinct callbacks', (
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

    expect(find.text('Exit code 1 in build step'), findsOneWidget);
    expect(find.text('build-box:deploy'), findsOneWidget);
    expect(find.text('Error'), findsOneWidget);
    expect(find.text('+2'), findsOneWidget);
    final overflowFinder = find.byKey(const ValueKey('in-app-alert-overflow'));
    expect(overflowFinder, findsOneWidget);

    await tester.tap(overflowFinder);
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

  testWidgets(
    'renders without RenderFlex overflow on 320px narrow screen at 2.0x text scale with +N pill',
    (tester) async {
      tester.view.physicalSize = const Size(320, 640);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      await tester.pumpWidget(
        MediaQuery(
          data: const MediaQueryData(
            size: Size(320, 640),
            textScaler: TextScaler.linear(2.0),
          ),
          child: wrapBanner(
            alert: const AgentAlertEvent(
              nodeName: 'production-workstation-alpha',
              tab: 'pane-9',
              app: 'claude',
              title: 'long-refactoring-branch-name',
              cwdLabel: 'monorepo',
              status: AgentStatus(
                state: AgentState.blocked,
                kind: AgentBlockedKind.permission,
                msg: 'Allow running terraform apply on staging?',
                since: '2026-12-06T09:05:00Z',
              ),
              since: '2026-12-06T09:05:00Z',
            ),
            overflowCount: 3,
          ),
        ),
      );
      await tester.pumpAndSettle();

      expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
      expect(
        find.byKey(const ValueKey('in-app-alert-overflow')),
        findsOneWidget,
      );
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets(
    'new alert arriving mid-exit resumes smoothly without snapping slide animation back to -1.0',
    (tester) async {
      await tester.pumpWidget(wrapBanner(alert: blockedEvent));
      await tester.pumpAndSettle();

      // Begin 180ms exit animation, advance 60ms (~33% exited).
      await tester.pumpWidget(wrapBanner(alert: null));
      await tester.pump(const Duration(milliseconds: 60));

      final slideFinder = find.descendant(
        of: find.byType(InAppAlertBanner),
        matching: find.byType(SlideTransition),
      );
      final midExitSlide = tester.widget<SlideTransition>(slideFinder.first);
      final midExitY = midExitSlide.position.value.dy;
      expect(midExitY, greaterThan(-0.7));
      expect(midExitY, lessThan(0));

      // New alert arrives mid-exit: must resume smoothly from >= midExitY
      // instead of snapping backward toward -1.0.
      await tester.pumpWidget(wrapBanner(alert: errorEvent));
      await tester.pump(const Duration(milliseconds: 16));

      final resumedSlide = tester.widget<SlideTransition>(slideFinder.first);
      expect(resumedSlide.position.value.dy, greaterThanOrEqualTo(midExitY));
      await tester.pumpAndSettle();
      expect(resumedSlide.position.value.dy, 0.0);
    },
  );

  testWidgets(
    'renders done alert with status.msg in dark and light themes without overflow on narrow screens',
    (tester) async {
      tester.view.physicalSize = const Size(320, 640);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      const doneEvent = AgentAlertEvent(
        nodeName: 'workstation-a',
        tab: 'pane-7',
        app: 'claude',
        title: 'fix-auth',
        cwd: '~/Projects/tunn.sh',
        cwdLabel: 'tunn.sh',
        status: AgentStatus(
          state: AgentState.done,
          msg: 'All unit tests pass and PR is ready',
        ),
        since: '2026-12-06T09:04:00Z',
      );

      for (final brightness in [Brightness.dark, Brightness.light]) {
        await tester.pumpWidget(
          wrapBanner(alert: doneEvent, brightness: brightness),
        );
        await tester.pumpAndSettle();

        expect(find.byKey(const ValueKey('in-app-alert-card')), findsOneWidget);
        expect(find.byType(AgentHarnessIcon), findsOneWidget);
        expect(find.text('All unit tests pass and PR is ready'), findsOneWidget);
        expect(find.text('workstation-a:~/P/tunn.sh'), findsOneWidget);
        final pill = tester.widget<TunnStatusPill>(find.byType(TunnStatusPill));
        expect(pill.label, 'Done');
        expect(pill.color, AppPalette.tunn.success);
        expect(pill.compact, isTrue);
        expect(tester.takeException(), isNull);
      }
    },
  );

  testWidgets(
    'renders done alert without status.msg using explicit title or project fallback',
    (tester) async {
      const explicitTitleDone = AgentAlertEvent(
        nodeName: 'workstation-a',
        tab: 'pane-8',
        app: 'codex',
        title: 'migrate-db',
        cwd: '~/Projects/tunn.sh',
        status: AgentStatus(state: AgentState.done),
        since: '2026-12-06T09:05:00Z',
      );

      await tester.pumpWidget(wrapBanner(alert: explicitTitleDone));
      await tester.pumpAndSettle();

      expect(find.text('migrate-db'), findsOneWidget);
      expect(find.text('workstation-a:~/P/tunn.sh'), findsOneWidget);
      expect(find.text('Done'), findsOneWidget);

      const genericTitleDone = AgentAlertEvent(
        nodeName: 'dev-node',
        tab: 'pane-9',
        app: 'claude',
        title: 'Claude Code',
        cwdLabel: 'backend-api',
        status: AgentStatus(state: AgentState.done),
        since: '2026-12-06T09:06:00Z',
      );

      await tester.pumpWidget(wrapBanner(alert: genericTitleDone));
      await tester.pumpAndSettle();

      expect(find.text('backend-api'), findsOneWidget);
      expect(find.text('dev-node'), findsOneWidget);
      expect(find.text('Done'), findsOneWidget);
      expect(tester.takeException(), isNull);
    },
  );
}

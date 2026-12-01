import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_disconnected_overlay.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_reconnecting_notice.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

/// The embedded dial bridge detaches its transport on a drop but holds the
/// session in the resume engine, so the terminal must show a non-destructive
/// "reconnecting" state: never the fresh-shell overlay, and never a teardown
/// (the engine alone can recover the link).
void main() {
  const routeKind = TunnelRouteKind.peerRelay;
  const rtt = Duration(milliseconds: 7);

  testWidgets('a detached resume link shows reconnecting without dropping the '
      'session', (tester) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();

    final route = ValueNotifier<TunnelRoute?>(
      const TunnelRoute(kind: routeKind, rtt: rtt, link: TunnelLink.up),
    );
    addTearDown(route.dispose);
    final session = TrackableTerminalSession(tunnelRoute: route);
    final repository = CountingTerminalRepository((_) => session);
    final workspace = TerminalWorkspaceController(repository);
    addTearDown(workspace.dispose);
    workspace.open(buildHost('reconnecting'));

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
          uploadManifestRepository: InMemoryUploadManifest(),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    expect(repository.connectCount, 1);
    expect(find.byType(TerminalReconnectingNotice), findsNothing);
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);

    // The transport drops. Same route, same RTT — only the link flips, which is
    // why the link has to be part of the value's identity.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.down,
    );
    await tester.pump();

    expect(find.byType(TerminalReconnectingNotice), findsOneWidget);
    expect(find.text('Reconnecting…'), findsOneWidget);
    // The shell is intact, so the fresh-shell overlay must NOT take over.
    expect(find.byType(TerminalDisconnectedOverlay), findsNothing);
    expect(find.text('Connection lost'), findsNothing);
    // Nothing was torn down or redialed: the resume engine owns the recovery.
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
    expect(session.sent, isEmpty);

    // The link returns: the notice clears with no session churn at all.
    route.value = const TunnelRoute(
      kind: routeKind,
      rtt: rtt,
      link: TunnelLink.up,
    );
    await tester.pump();

    expect(find.byType(TerminalReconnectingNotice), findsNothing);
    expect(repository.connectCount, 1);
    expect(session.closeCount, 0);
  });
}

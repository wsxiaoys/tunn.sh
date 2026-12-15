import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import 'core_doubles.dart';
import 'room_doubles.dart';
import 'sftp_doubles.dart';
import 'terminal_doubles.dart';

/// Pumps frames until [finder] matches at least one widget, then settles.
Future<void> pumpUntilFound(
  WidgetTester tester,
  Finder finder, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (finder.evaluate().isNotEmpty) {
      await tester.pumpAndSettle();
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  await tester.pumpAndSettle();
  expect(finder, findsOneWidget);
}

/// Pumps frames until [predicate] returns true.
Future<void> pumpUntilCondition(
  WidgetTester tester,
  bool Function() predicate, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (predicate()) {
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  expect(predicate(), isTrue);
}

/// Drains both [FakeAsync] microtasks and root-zone microtasks (such as
/// `StreamSubscription.cancel()` on an already-closed stream returning Dart's
/// pre-allocated `Future._nullFuture`) without advancing wall-clock time.
Future<void> pumpFakeMicrotasks(FakeAsync fake) async {
  for (var i = 0; i < 8; i++) {
    fake.flushMicrotasks();
    await Future<void>.value();
  }
  fake.flushMicrotasks();
}

typedef TerminalPageHarness = ({
  TerminalWorkspaceController workspace,
  TerminalSessionController controller,
  ThemeController themeController,
});

/// Pumps a [TerminalPage] wired with a [TerminalWorkspaceController] and
/// [ThemeController], opening one host session and advancing past the initial
/// post-frame connect pump.
Future<TerminalPageHarness> pumpTerminalPage(
  WidgetTester tester, {
  SshTerminalSession? session,
  SshTerminalRepository? repository,
  RoomTarget? host,
  String hostName = 'workstation-a',
  ThemeController? themeController,
  ThemePreferencesRepository? themePreferences,
  bool loadTheme = true,
  SftpRepository? sftpRepository,
  TerminalPageDeps deps = const TerminalPageDeps(),
  Size? viewportSize,
  double devicePixelRatio = 1.0,
  Duration settleDuration = const Duration(milliseconds: 300),
  bool connectSynchronously = false,
  void Function(TerminalWorkspaceController workspace)? beforePump,
  Widget Function(Widget child)? wrapApp,
}) async {
  if (viewportSize != null) {
    tester.view.physicalSize = viewportSize;
    tester.view.devicePixelRatio = devicePixelRatio;
    addTearDown(() {
      tester.view.resetPhysicalSize();
      tester.view.resetDevicePixelRatio();
    });
  }

  final theme =
      themeController ??
      ThemeController(themePreferences ?? InMemoryThemePreferences());
  if (themeController == null && loadTheme) {
    await theme.load();
  }

  final repo =
      repository ??
      FakeTerminalRepository.immediate(session ?? FakeTerminalSession());
  final workspace = TerminalWorkspaceController(repo);
  addTearDown(workspace.dispose);

  final target = host ?? buildHost(hostName).copyWith(name: hostName);
  final controller = workspace.open(target);
  if (connectSynchronously) {
    await tester.runAsync(controller.connect);
  }
  beforePump?.call(workspace);

  final Widget page = TerminalPage(
    workspace: workspace,
    themeController: theme,
    sftpRepository: sftpRepository ?? NoNetworkSftpRepository(),
    deps: deps,
  );
  final Widget root = wrapApp != null ? wrapApp(page) : MaterialApp(home: page);

  await tester.pumpWidget(root);
  await tester.pump();
  if (settleDuration > Duration.zero) {
    await tester.pump(settleDuration);
  }

  return (
    workspace: workspace,
    controller: controller,
    themeController: theme,
  );
}

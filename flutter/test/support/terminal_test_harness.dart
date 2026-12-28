import 'package:fake_async/fake_async.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:vt/vt.dart';

import 'core_doubles.dart';
import 'room_doubles.dart';
import 'sftp_doubles.dart';
import 'terminal_doubles.dart';

export 'pump_helpers.dart';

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

/// Configures the test view physical size and DPR and automatically resets
/// both in [addTearDown].
void setTestViewport(
  WidgetTester tester,
  Size size, {
  double devicePixelRatio = 1.0,
}) {
  tester.view.physicalSize = size;
  tester.view.devicePixelRatio = devicePixelRatio;
  addTearDown(() {
    tester.view.resetPhysicalSize();
    tester.view.resetDevicePixelRatio();
  });
}

/// Shorthand for constructing an SFTP file entry in terminal file tests.
SftpEntry sftpFile(String path, String name, {int? size = 100}) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.file, size: size);

/// Shorthand for constructing an SFTP directory entry in terminal file tests.
SftpEntry sftpDir(String path, String name) =>
    SftpEntry(name: name, path: path, kind: SftpEntryKind.directory);

/// Extracts the visible grid text of [terminal] line by line.
String terminalGridText(VtTerminal terminal) {
  final buffer = StringBuffer();
  for (var row = 0; row < terminal.rows; row++) {
    for (var col = 0; col < terminal.cols; col++) {
      final text = terminal.gridRef(GridPoint.active(col, row))?.text ?? ' ';
      buffer.write(text.isEmpty ? ' ' : text);
    }
    buffer.writeln();
  }
  return buffer.toString();
}

/// Pumps an arbitrary terminal widget wrapped in a [MaterialApp] (and optional
/// [Scaffold], [SizedBox], and [MediaQuery]) without duplicating harness code.
Future<void> pumpTerminalApp(
  WidgetTester tester,
  Widget child, {
  bool scaffold = true,
  Size? boxSize,
  Size? viewportSize,
  double devicePixelRatio = 1.0,
  double? bottomInset,
  ThemeData? theme,
  bool settle = false,
  Duration? pumpDuration,
}) async {
  if (viewportSize != null) {
    setTestViewport(tester, viewportSize, devicePixelRatio: devicePixelRatio);
  }
  final Widget body = boxSize != null
      ? Center(
          child: SizedBox(
            width: boxSize.width,
            height: boxSize.height,
            child: child,
          ),
        )
      : child;
  final Widget home = scaffold ? Scaffold(body: body) : body;
  Widget app = MaterialApp(theme: theme, home: home);
  if (bottomInset != null) {
    final size = viewportSize ?? const Size(800, 600);
    app = MediaQuery(
      data: MediaQueryData(
        size: size,
        viewInsets: EdgeInsets.only(bottom: bottomInset),
      ),
      child: app,
    );
  }
  await tester.pumpWidget(app);
  if (settle) {
    await tester.pumpAndSettle();
  } else if (pumpDuration != null) {
    await tester.pump(pumpDuration);
  } else {
    await tester.pump();
  }
}

/// Creates and connects a [TerminalSessionController] backed by [session]
/// (or [repository]) and registers automatic disposal in [addTearDown].
Future<TerminalSessionController> connectTerminalController({
  SshTerminalSession? session,
  SshTerminalRepository? repository,
  RoomTarget? host,
  String hostName = 'workstation-a',
  TerminalCtrlPollingPolicy pollingPolicy =
      const TerminalCtrlPollingPolicy.fixed(Duration(minutes: 5)),
  List<RoomAgent> snapshotAgents = const [],
  ValueChanged<String>? onTabCloseStarted,
  ValueChanged<String>? onTabCloseRolledBack,
  VoidCallback? onLastTabCloseRolledBack,
  Duration switchRedrawGrace = const Duration(milliseconds: 500),
  Duration switchResetGrace = const Duration(milliseconds: 1200),
  bool waitInitialPoll = true,
}) async {
  final effectiveRepo =
      repository ??
      FakeTerminalRepository.immediate(session ?? FakeTerminalSession());
  final controller = TerminalSessionController(
    host: host ?? buildHost(hostName, name: hostName),
    repository: effectiveRepo,
    pollingPolicy: pollingPolicy,
    snapshotAgents: snapshotAgents,
    onTabCloseStarted: onTabCloseStarted,
    onTabCloseRolledBack: onTabCloseRolledBack,
    onLastTabCloseRolledBack: onLastTabCloseRolledBack,
    switchRedrawGrace: switchRedrawGrace,
    switchResetGrace: switchResetGrace,
  );
  addTearDown(controller.dispose);
  await controller.connect();
  if (waitInitialPoll) {
    await Future<void>.delayed(Duration.zero);
  }
  return controller;
}

/// Advances a bounded number of frames (useful for completing route/sheet
/// animations without paying for unbounded `pumpAndSettle` polling).
Future<void> pumpTransition(
  WidgetTester tester, {
  Duration duration = const Duration(milliseconds: 350),
}) async {
  await tester.pump();
  await tester.pump(duration);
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
  TerminalWorkspaceController? workspace,
  RoomTarget? host,
  String hostName = 'workstation-a',
  ThemeController? themeController,
  ThemePreferencesRepository? themePreferences,
  bool loadTheme = true,
  bool? inputLineMode,
  SftpRepository? sftpRepository,
  TerminalPageDeps deps = const TerminalPageDeps(),
  Size? viewportSize,
  double devicePixelRatio = 1.0,
  double? bottomInset,
  ThemeData? theme,
  Duration settleDuration = const Duration(milliseconds: 300),
  bool connectSynchronously = false,
  void Function(TerminalWorkspaceController workspace)? beforePump,
  Widget Function(Widget child)? wrapApp,
}) async {
  if (viewportSize != null) {
    setTestViewport(tester, viewportSize, devicePixelRatio: devicePixelRatio);
  }

  final themeCtrl =
      themeController ??
      ThemeController(themePreferences ?? InMemoryThemePreferences());
  if (themeController == null && loadTheme) {
    await themeCtrl.load();
  }
  if (inputLineMode != null) {
    await themeCtrl.setTerminalInputLineMode(inputLineMode);
  }

  final effectiveWorkspace =
      workspace ??
      (() {
        final repo =
            repository ??
            FakeTerminalRepository.immediate(session ?? FakeTerminalSession());
        final created = TerminalWorkspaceController(repo);
        addTearDown(created.dispose);
        return created;
      })();

  final controller =
      effectiveWorkspace.activeSession ??
      effectiveWorkspace.open(host ?? buildHost(hostName, name: hostName));
  if (connectSynchronously) {
    await tester.runAsync(controller.connect);
  }
  beforePump?.call(effectiveWorkspace);

  final Widget page = TerminalPage(
    workspace: effectiveWorkspace,
    themeController: themeCtrl,
    sftpRepository: sftpRepository ?? NoNetworkSftpRepository(),
    deps: deps,
  );
  Widget root = wrapApp != null
      ? wrapApp(page)
      : MaterialApp(theme: theme, home: page);
  if (bottomInset != null && wrapApp == null) {
    final size = viewportSize ?? const Size(800, 600);
    root = MediaQuery(
      data: MediaQueryData(
        size: size,
        viewInsets: EdgeInsets.only(bottom: bottomInset),
      ),
      child: root,
    );
  }

  await tester.pumpWidget(root);
  await tester.pump();
  if (settleDuration > Duration.zero) {
    await tester.pump(settleDuration);
  }

  return (
    workspace: effectiveWorkspace,
    controller: controller,
    themeController: themeCtrl,
  );
}

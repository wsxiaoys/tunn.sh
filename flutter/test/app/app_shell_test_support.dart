import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';

import '../support/core_doubles.dart';
import '../support/room_doubles.dart';
import '../support/sftp_doubles.dart';
import '../support/terminal_doubles.dart';

/// Drives a bounded number of frames for [AppShell] widget tests.
///
/// The room header's NAT probe is not injected by [AppShell], so its spinner
/// never settles under `pumpAndSettle`.
Future<void> settleAppShell(
  WidgetTester tester, {
  int frames = 25,
  Duration step = const Duration(milliseconds: 20),
}) async {
  for (var i = 0; i < frames; i++) {
    await tester.pump(step);
  }
}

/// Creates and initializes a paired [RoomController] ready for [AppShell] tests.
Future<RoomController> readyRoomController({
  RoomClient? client,
  RoomInfo? info,
  RoomRepository? repository,
}) async {
  final controller = RoomController(
    repository ?? InMemoryRoomRepository(paired: true),
    client ?? FakeRoomClient(info: info),
  );
  await controller.init();
  return controller;
}

/// Builds a [MaterialApp] wrapping [AppShell] with no-network test defaults.
///
/// When [workspaceController] is omitted, a fresh
/// [TerminalWorkspaceController] is created and registered with [addTearDown].
Widget buildAppShell({
  required RoomController roomController,
  SshTerminalRepository? terminalRepository,
  TerminalWorkspaceController? workspaceController,
  ThemeController? themeController,
  SftpRepository? sftpRepository,
  BrowserStorageRepository? browserStorage,
  AppShellDeps deps = const AppShellDeps(),
  ThemeData? theme,
}) {
  final repo = terminalRepository ?? FakeTerminalRepository.noNetwork();
  final workspace =
      workspaceController ??
      (() {
        final created = TerminalWorkspaceController(repo);
        addTearDown(created.dispose);
        return created;
      })();
  return MaterialApp(
    theme: theme,
    home: AppShell(
      roomController: roomController,
      terminalRepository: repo,
      workspaceController: workspace,
      themeController:
          themeController ?? ThemeController(InMemoryThemePreferences()),
      sftpRepository: sftpRepository ?? NoNetworkSftpRepository(),
      browserStorage:
          browserStorage ?? BrowserStorageRepository(MemoryKvStore()),
      deps: deps,
    ),
  );
}

/// Pumps [buildAppShell] and settles the initial frames.
Future<void> mountAppShell(
  WidgetTester tester, {
  required RoomController roomController,
  SshTerminalRepository? terminalRepository,
  TerminalWorkspaceController? workspaceController,
  ThemeController? themeController,
  SftpRepository? sftpRepository,
  BrowserStorageRepository? browserStorage,
  AppShellDeps deps = const AppShellDeps(),
  ThemeData? theme,
  int frames = 25,
  Duration step = const Duration(milliseconds: 20),
}) async {
  await tester.pumpWidget(
    buildAppShell(
      roomController: roomController,
      terminalRepository: terminalRepository,
      workspaceController: workspaceController,
      themeController: themeController,
      sftpRepository: sftpRepository,
      browserStorage: browserStorage,
      deps: deps,
      theme: theme,
    ),
  );
  await settleAppShell(tester, frames: frames, step: step);
}

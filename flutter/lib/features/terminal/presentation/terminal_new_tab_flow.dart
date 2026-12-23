import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_recovery_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

/// Opens the New-tab flow for [session], matching the pre-existing phone path:
/// control-channel degraded / snapshot-tab sessions go to the recovery sheet
/// first, otherwise the new-tab sheet opens. Shared by the compact terminal
/// page and the iPad shell's sidebar/header/hardware-shortcut entry points.
///
/// Returns true when the new-tab sheet was shown, false when the recovery
/// sheet handled the request instead.
Future<bool> showTerminalNewTabFlow({
  required BuildContext context,
  required TerminalSessionController session,
  required ThemeController themeController,
}) async {
  final linkDown = session.tunnelRoute?.linkDown ?? false;
  if (!linkDown && (session.isCtrlDegraded || session.isUsingSnapshotTabs)) {
    await showTerminalRecoverySheet(
      context: context,
      session: session,
      mode: TerminalRecoveryMode.ctrlDegraded,
      palette: themeController.palette,
      brightness: Theme.of(context).brightness,
    );
    return false;
  }
  await showTerminalNewTabSheet(
    context: context,
    session: session,
    palette: themeController.palette,
    brightness: Theme.of(context).brightness,
    lastUsedHarness: themeController.terminalLastHarness,
    onHarnessSelected: (harness) {
      unawaited(themeController.setTerminalLastHarness(harness));
    },
    recentFolders: themeController.terminalRecentFoldersFor(session.host.id),
    onDirectorySelected: (dir) {
      unawaited(
        themeController.recordTerminalRecentFolder(session.host.id, dir),
      );
    },
  );
  return true;
}

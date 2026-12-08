import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

/// Why an in-progress tab switch is currently waiting.
enum TerminalSwitchBlocker {
  /// Session is connected and its link is up; waiting on the muxer switch.
  none,

  /// The initial SSH connection to the node is still being established.
  connecting,

  /// The session is alive in the resume engine, but the underlying transport
  /// link is detached and redialing.
  linkReconnecting,
}

/// Exclusive visual state for the terminal surface overlay stack.
///
/// Resolving every connection/reconnecting/tab-switch flag into a single sealed
/// state guarantees that at most one primary loading/status indicator can ever
/// render over the terminal at once.
sealed class TerminalOverlayState {
  const TerminalOverlayState();
}

/// Live terminal with no overlay or banner.
final class TerminalOverlayLive extends TerminalOverlayState {
  const TerminalOverlayLive();
}

/// Live terminal with the non-destructive top reconnecting banner.
final class TerminalOverlayReconnectingBanner extends TerminalOverlayState {
  const TerminalOverlayReconnectingBanner();
}

/// Live terminal with a non-destructive top banner while `tunn.ctrl:0` is
/// degraded and retrying (shell/TUI remains intact underneath).
final class TerminalOverlayCtrlDegradedBanner extends TerminalOverlayState {
  const TerminalOverlayCtrlDegradedBanner({
    required this.usingSnapshotTabs,
  });

  final bool usingSnapshotTabs;
}

/// Full-bleed scrim covering the terminal while switching/opening a target tab.
final class TerminalOverlaySwitching extends TerminalOverlayState {
  const TerminalOverlaySwitching({
    required this.tabTitle,
    required this.blocker,
    this.previewSnippet,
    this.previewTimestamp,
    this.previewAlertState,
  });

  final String? tabTitle;
  final TerminalSwitchBlocker blocker;
  final String? previewSnippet;
  final String? previewTimestamp;
  final AgentState? previewAlertState;
}

/// Full-bleed disconnect / automatic reconnect overlay.
final class TerminalOverlayDisconnected extends TerminalOverlayState {
  const TerminalOverlayDisconnected({
    required this.isReconnecting,
    required this.failed,
  });

  final bool isReconnecting;
  final bool failed;
}

/// Maps [session]'s raw connection, link, reconnect, and tab-switch flags to a
/// single exclusive [TerminalOverlayState].
///
/// Priority:
/// 1. Disconnected / failed / silent auto-reconnect dial (`isReconnecting`
///    keeps the overlay stable across the `connecting` phase so retries never
///    flash the dead buffer).
/// 2. Full-surface tab switch (merges `linkReconnecting` or initial
///    `connecting` into one causal overlay instead of stacking a second
///    banner).
/// 3. Non-destructive `linkReconnecting` banner when the live shell is visible.
/// 4. Non-destructive `showCtrlDegradedNotice` banner when `tunn.ctrl:0` is
///    degraded and retrying while the live shell stays visible underneath.
/// 5. Live terminal.
TerminalOverlayState resolveTerminalOverlayState(
  TerminalSessionController session,
) {
  final status = session.status;
  if (status == TerminalConnectionStatus.disconnected ||
      status == TerminalConnectionStatus.failed ||
      (status == TerminalConnectionStatus.connecting &&
          session.isReconnecting)) {
    return TerminalOverlayDisconnected(
      isReconnecting: session.isReconnecting,
      failed: status == TerminalConnectionStatus.failed,
    );
  }

  if (session.isSwitchingTab) {
    final blocker = session.linkReconnecting
        ? TerminalSwitchBlocker.linkReconnecting
        : status == TerminalConnectionStatus.connecting
        ? TerminalSwitchBlocker.connecting
        : TerminalSwitchBlocker.none;
    return TerminalOverlaySwitching(
      tabTitle: session.switchingTabTitle,
      blocker: blocker,
      previewSnippet: session.switchingPreviewSnippet,
      previewTimestamp: session.switchingPreviewTimestamp,
      previewAlertState: session.switchingPreviewAlertState,
    );
  }

  if (session.linkReconnecting) {
    return const TerminalOverlayReconnectingBanner();
  }

  if (session.showCtrlDegradedNotice) {
    return TerminalOverlayCtrlDegradedBanner(
      usingSnapshotTabs: session.isUsingSnapshotTabs,
    );
  }

  return const TerminalOverlayLive();
}

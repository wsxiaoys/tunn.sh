import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

/// Carries the reads, writes, and callbacks that `TerminalTabActionRunner`
/// needs from its host so the runner can be constructed against a fake
/// without the coordinator.
class TerminalTabActionDeps {
  const TerminalTabActionDeps({
    required this.cwdTracker,
    required this.switchTracker,
    required this.isConnected,
    required this.isDisposed,
    required this.getAux,
    required this.getStatusEpoch,
    required this.getMuxer,
    required this.isCtrlDegraded,
    required this.isUsingSnapshotTabs,
    required this.getLiveTabs,
    required this.getMutableTabs,
    required this.getEffectiveTabs,
    required this.getActiveTab,
    required this.findTab,
    required this.setLiveTabs,
    required this.setOptimisticSnapshotTabs,
    required this.getExpectedBlockedTabId,
    required this.setExpectedBlockedTabId,
    required this.applyState,
    required this.onCancelTabSwitch,
    required this.onReconcileTabs,
    required this.onNotifyStatus,
    required this.emitEvent,
    this.onTabCloseStarted,
    this.onTabCloseRolledBack,
  });

  final TerminalOptimisticCwdTracker cwdTracker;
  final TerminalTabSwitchTracker switchTracker;
  final bool Function() isConnected;
  final bool Function() isDisposed;
  final SshSessionAux? Function() getAux;
  final int Function() getStatusEpoch;
  final String Function() getMuxer;
  final bool Function() isCtrlDegraded;
  final bool Function() isUsingSnapshotTabs;
  final List<TerminalTab> Function() getLiveTabs;
  final List<TerminalTab> Function() getMutableTabs;
  final List<TerminalTab> Function() getEffectiveTabs;
  final TerminalTab? Function() getActiveTab;
  final TerminalTab? Function(String id) findTab;
  final void Function(List<TerminalTab> tabs) setLiveTabs;
  final void Function(List<TerminalTab>? tabs) setOptimisticSnapshotTabs;
  final String? Function() getExpectedBlockedTabId;
  final void Function(String? id) setExpectedBlockedTabId;
  final void Function(TermState state, {required bool applyTabs}) applyState;
  final VoidCallback onCancelTabSwitch;
  final VoidCallback onReconcileTabs;
  final VoidCallback onNotifyStatus;
  final void Function(String kind, Map<String, Object?> fields) emitEvent;
  final void Function(String tabId)? onTabCloseStarted;
  final void Function(String tabId)? onTabCloseRolledBack;
}

import 'dart:async';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/remote_git_branch_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_optimistic_cwd_tracker.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_deps.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_action_runner.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_tab_switch_tracker.dart';

class _TabActionCall {
  const _TabActionCall({
    required this.action,
    this.id,
    this.cwd,
    this.harness,
    this.prompt,
  });

  final TerminalTabAction action;
  final String? id;
  final String? cwd;
  final String? harness;
  final String? prompt;
}

class _FakeSessionAux implements SshSessionAux {
  _FakeSessionAux(this._reply);

  final Future<TermState?> _reply;
  final List<_TabActionCall> tabActionCalls = <_TabActionCall>[];
  int resetCtrlBackoffCalls = 0;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) {
    tabActionCalls.add(
      _TabActionCall(
        action: action,
        id: id,
        cwd: cwd,
        harness: harness,
        prompt: prompt,
      ),
    );
    return _reply;
  }

  @override
  void resetCtrlBackoff() {
    resetCtrlBackoffCalls += 1;
  }

  @override
  Future<TermState?> fetchState() async => null;

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(exitCode: 1, stdout: '', stderr: '');

  @override
  Future<SftpSession> openSftp() => throw UnimplementedError();
}

void main() {
  test(
    'TerminalTabActionRunner selectTab updates optimistic tabs, notifies status, calls aux.tabAction, and applies returned state without a coordinator',
    () async {
      final replyCompleter = Completer<TermState?>();
      final fakeAux = _FakeSessionAux(replyCompleter.future);

      var liveTabs = <TerminalTab>[
        const TerminalTab(id: 'a', title: 'alpha', active: true),
        const TerminalTab(id: 'b', title: 'beta'),
      ];
      List<TerminalTab>? optimisticSnapshotTabs;
      String? expectedBlockedTabId;
      var notifyCount = 0;
      final appliedStates = <(TermState, bool)>[];
      final emittedEvents = <(String, Map<String, Object?>)>[];

      final branchResolver = RemoteGitBranchResolver(onBranchChanged: () {});
      addTearDown(branchResolver.dispose);

      final cwdTracker = TerminalOptimisticCwdTracker(
        branchResolver: branchResolver,
        isConnected: () => true,
        getAux: () => fakeAux,
        getStatusEpoch: () => 1,
        isDisposed: () => false,
        onCwdChanged: (_) {},
      );

      final switchTracker = TerminalTabSwitchTracker(
        switchRedrawGrace: const Duration(milliseconds: 50),
        onNotifyStatus: () => notifyCount += 1,
        onCleared: cwdTracker.clearPreSwitchCwd,
      );
      addTearDown(switchTracker.dispose);

      TerminalTab? activeTab() {
        for (final tab in liveTabs) {
          if (tab.active) {
            return tab;
          }
        }
        return liveTabs.isEmpty ? null : liveTabs.first;
      }

      TerminalTab? findTab(String id) {
        for (final tab in liveTabs) {
          if (tab.id == id) {
            return tab;
          }
        }
        return null;
      }

      final deps = TerminalTabActionDeps(
        cwdTracker: cwdTracker,
        switchTracker: switchTracker,
        session: TerminalTabActionSession(
          isConnected: () => true,
          isDisposed: () => false,
          getAux: () => fakeAux,
          getStatusEpoch: () => 1,
          getMuxer: () => 'herdr',
          isCtrlDegraded: () => false,
        ),
        tabs: TerminalTabActionTabs(
          isUsingSnapshotTabs: () => false,
          getLiveTabs: () => liveTabs,
          getMutableTabs: () => optimisticSnapshotTabs ?? liveTabs,
          getEffectiveTabs: () => liveTabs,
          getActiveTab: activeTab,
          findTab: findTab,
          setLiveTabs: (next) => liveTabs = next,
          setOptimisticSnapshotTabs: (next) => optimisticSnapshotTabs = next,
          getExpectedBlockedTabId: () => expectedBlockedTabId,
          setExpectedBlockedTabId: (id) => expectedBlockedTabId = id,
        ),
        hooks: TerminalTabActionHooks(
          applyState: (state, {required bool applyTabs}) {
            appliedStates.add((state, applyTabs));
            if (applyTabs) {
              liveTabs = state.tabs;
            }
          },
          onCancelTabSwitch: () => switchTracker.clear(notify: true),
          onReconcileTabs: () {},
          onNotifyStatus: () => notifyCount += 1,
          emitEvent: (kind, fields) => emittedEvents.add((kind, fields)),
        ),
      );

      final runner = TerminalTabActionRunner(deps: deps);

      final selectFuture = runner.selectTab('b');

      // Optimistic write-back and status notification happen before the aux
      // reply completes.
      expect(liveTabs.where((t) => t.active).map((t) => t.id), ['b']);
      expect(notifyCount, greaterThan(0));
      expect(fakeAux.tabActionCalls, hasLength(1));
      expect(fakeAux.tabActionCalls.single.action, TerminalTabAction.select);
      expect(fakeAux.tabActionCalls.single.id, 'b');

      const returnedState = TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(id: 'a', title: 'alpha'),
          TerminalTab(id: 'b', title: 'beta', active: true),
        ],
      );
      replyCompleter.complete(returnedState);

      final ok = await selectFuture;
      expect(ok, isTrue);
      expect(appliedStates, hasLength(1));
      expect(appliedStates.single.$1, same(returnedState));
      expect(appliedStates.single.$2, isTrue);
      expect(emittedEvents.last.$1, 'tab_action');
      expect(emittedEvents.last.$2['ok'], isTrue);
      expect(emittedEvents.last.$2['active_after'], 'b');
    },
  );
}

import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/app/app_shell.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/browser/data/browser_storage_repository.dart';
import 'package:tunn_app/features/room/data/secure_room_repository.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart';
import 'package:tunn_app/features/terminal/data/kv_compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/ssh_session_aux.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/test_ssh_key.dart';

class _TabbedAuxSession extends FakeTerminalSession
    implements SshSessionAux {
  _TabbedAuxSession({
    required this.state,
    this.fetchGate,
    this.newTabGate,
    this.sftp,
  });

  TermState? state;
  Completer<TermState?>? fetchGate;
  Completer<TermState?>? newTabGate;
  final SftpSession? sftp;

  @override
  Future<TermState?> fetchState() async {
    final gate = fetchGate;
    if (gate != null) {
      final resolved = await gate.future;
      state = resolved;
      return resolved;
    }
    return state;
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? cwd,
    String? harness,
    String? prompt,
  }) async {
    final current = state;
    if (current == null) {
      return null;
    }
    if (action == TerminalTabAction.select && id != null) {
      state = TermState(
        cwd: current.cwd,
        muxer: current.muxer,
        tabs: [
          for (final tab in current.tabs)
            TerminalTab(
              id: tab.id,
              title: tab.title,
              active: tab.id == id,
            ),
        ],
      );
    } else if (action == TerminalTabAction.newTab) {
      final gate = newTabGate;
      if (gate != null) {
        final resolved = await gate.future;
        state = resolved;
        return resolved;
      }
    }
    return state;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

  @override
  Future<void> releaseSize() async {}

  @override
  void resetCtrlBackoff() {}

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async =>
      sftp ?? FakeSftpSession(home: '/home/u', tree: {'/home/u': <SftpEntry>[]});
}

class _DelayedLoadDraftRepository implements ComposeDraftRepository {
  _DelayedLoadDraftRepository(this._inner, this.loadGate);

  final ComposeDraftRepository _inner;
  final Completer<void> loadGate;

  @override
  Future<Map<String, String>> load() async {
    await loadGate.future;
    return _inner.load();
  }

  @override
  Future<void> save(Map<String, String> drafts) => _inner.save(drafts);

  @override
  Future<void> clear() => _inner.clear();
}

TermState _twoTabState({String activeId = 'tab-1'}) {
  return TermState(
    cwd: '/workspace',
    muxer: 'herdr',
    tabs: [
      TerminalTab(
        id: 'tab-1',
        title: 'shell-1',
        active: activeId == 'tab-1',
      ),
      TerminalTab(
        id: 'tab-2',
        title: 'shell-2',
        active: activeId == 'tab-2',
      ),
    ],
  );
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  installNoopWakelock();

  TextField composeField(WidgetTester tester) =>
      tester.widget<TextField>(find.byType(TextField));

  TextEditingController composeController(WidgetTester tester) =>
      composeField(tester).controller!;

  Future<
    ({MemoryKvStore kv, KvComposeDraftRepository repo, ComposeDraftStore store})
  >
  createDraftStore({
    MemoryKvStore? kv,
    Map<String, String>? initial,
    Completer<void>? loadGate,
    Duration? debounceDuration,
    bool preload = true,
  }) async {
    final storeKv = kv ?? MemoryKvStore();
    final repo = KvComposeDraftRepository(storeKv);
    if (initial != null) {
      await repo.save(initial);
    }
    final ComposeDraftRepository effectiveRepo = loadGate == null
        ? repo
        : _DelayedLoadDraftRepository(repo, loadGate);
    final store = debounceDuration != null
        ? ComposeDraftStore(
            repository: effectiveRepo,
            debounceDuration: debounceDuration,
          )
        : ComposeDraftStore(repository: effectiveRepo);
    addTearDown(store.dispose);
    if (preload && loadGate == null) {
      await store.load();
    }
    return (kv: storeKv, repo: repo, store: store);
  }

  TerminalWorkspaceController createWorkspace(
    SshTerminalRepository repository,
  ) {
    final workspace = TerminalWorkspaceController(repository);
    addTearDown(workspace.dispose);
    return workspace;
  }

  Future<ThemeController> pumpDraftTerminal(
    WidgetTester tester, {
    required TerminalWorkspaceController workspace,
    required ComposeDraftStore draftStore,
    ThemeController? themeController,
    SftpRepository? sftpRepository,
    TerminalUploadFilePicker? uploadFilePicker,
    Duration? settle = const Duration(milliseconds: 100),
  }) async {
    final theme =
        themeController ?? ThemeController(InMemoryThemePreferences());
    if (themeController == null) {
      await theme.load();
    }
    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: theme,
          sftpRepository: sftpRepository ?? NoNetworkSftpRepository(),
          deps: TerminalPageDeps(
            draftStore: draftStore,
            uploadFilePicker: uploadFilePicker,
          ),
        ),
      ),
    );
    await tester.pump();
    if (settle != null) {
      await tester.pump(settle);
    }
    return theme;
  }

  testWidgets(
    'switching tabs on the same node isolates drafts and restores cursor at end',
    (tester) async {
      final drafts = await createDraftStore();
      final workspace = createWorkspace(
        FakeTerminalRepository.counting((_) => _TabbedAuxSession(state: _twoTabState())),
      );
      final controller = workspace.open(buildHost('workstation-a'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      expect(controller.effectiveActiveTabId, 'tab-1');

      await tester.enterText(find.byType(TextField), 'git diff --stat');
      await tester.pump();

      await controller.selectTab('tab-2');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));

      expect(composeController(tester).text, '');

      await tester.enterText(find.byType(TextField), 'cargo test');
      await tester.pump();

      await controller.selectTab('tab-1');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));

      expect(composeController(tester).text, 'git diff --stat');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'git diff --stat'.length),
      );

      await controller.selectTab('tab-2');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));

      expect(composeController(tester).text, 'cargo test');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'cargo test'.length),
      );
    },
  );

  testWidgets(
    'switching nodes isolates drafts and restores cursor at end',
    (tester) async {
      final drafts = await createDraftStore();
      final hostA = buildHost('box-a');
      final hostB = buildHost('box-b');
      final sessionA = _TabbedAuxSession(state: _twoTabState());
      final sessionB = _TabbedAuxSession(state: _twoTabState());
      final workspace = createWorkspace(
        FakeTerminalRepository.mapped(
          <String, SshTerminalSession>{hostA.id: sessionA, hostB.id: sessionB},
          fallback: (_) => FakeTerminalSession(),
        ),
      );
      final ctrlA = workspace.open(hostA);
      final ctrlB = workspace.open(hostB);
      workspace.activate(ctrlA);

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'draft on box-a');
      await tester.pump();

      workspace.activate(ctrlB);
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));
      expect(composeController(tester).text, '');

      await tester.enterText(find.byType(TextField), 'draft on box-b');
      await tester.pump();

      workspace.activate(ctrlA);
      await tester.pump();
      expect(composeController(tester).text, 'draft on box-a');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'draft on box-a'.length),
      );
    },
  );

  testWidgets(
    'initial hydration migrates live typed text seamlessly and removes hostId: key',
    (tester) async {
      final drafts = await createDraftStore();
      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        settle: const Duration(milliseconds: 50),
      );

      // Type before tab state arrives (`host-1:`).
      await tester.enterText(find.byType(TextField), 'typed early');
      await tester.pump();
      expect(drafts.store.draftFor('host-1:'), 'typed early');

      // Now tab hydration lands (`host-1:tab-1`).
      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      expect(composeController(tester).text, 'typed early');
      expect(drafts.store.draftFor('host-1:'), isNull);
      expect(drafts.store.draftFor('host-1:tab-1'), 'typed early');
    },
  );

  testWidgets(
    'initial hydration preserves existing saved draft for target tab',
    (tester) async {
      final drafts = await createDraftStore(
        initial: <String, String>{'host-1:tab-1': 'saved tab draft'},
      );
      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        settle: const Duration(milliseconds: 50),
      );

      // Even if the user types briefly before hydration, target's saved draft wins.
      await tester.enterText(find.byType(TextField), 'brief note');
      await tester.pump();

      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      expect(composeController(tester).text, 'saved tab draft');
      expect(drafts.store.draftFor('host-1:tab-1'), 'saved tab draft');
      // Transient hostId: scope must be dropped so it cannot linger as a zombie.
      expect(drafts.store.draftFor('host-1:'), isNull);
    },
  );

  testWidgets(
    'pre-load hydration yields to existing disk draft once cold load finishes',
    (tester) async {
      final loadGate = Completer<void>();
      final drafts = await createDraftStore(
        initial: <String, String>{'host-1:tab-1': 'saved tab draft'},
        loadGate: loadGate,
      );
      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        settle: const Duration(milliseconds: 50),
      );

      // Type while both TermState and disk load are still pending.
      await tester.enterText(find.byType(TextField), 'brief');
      await tester.pump();

      // TermState arrives before disk load completes.
      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      expect(composeController(tester).text, 'brief');

      // Disk load completes and restores the existing saved draft for tab-1.
      loadGate.complete();
      await tester.pump();
      await tester.pump();

      expect(composeController(tester).text, 'saved tab draft');
      expect(drafts.store.draftFor('host-1:tab-1'), 'saved tab draft');
      expect(drafts.store.draftFor('host-1:'), isNull);
    },
  );

  testWidgets(
    'switching tabs before cold load finishes preserves untouched disk drafts',
    (tester) async {
      final loadGate = Completer<void>();
      final drafts = await createDraftStore(
        initial: <String, String>{
          'host-1:tab-1': 'important draft 1',
          'host-1:tab-2': 'important draft 2',
        },
        loadGate: loadGate,
      );
      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      final ctrl = workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        settle: const Duration(milliseconds: 50),
      );
      expect(ctrl.effectiveActiveTabId, 'tab-1');
      expect(composeController(tester).text, '');

      // Switch to tab-2 before disk load finishes without typing on tab-1.
      await ctrl.selectTab('tab-2');
      await tester.pump();
      expect(ctrl.effectiveActiveTabId, 'tab-2');

      // Cold load finishes: tab-2 restores its draft and tab-1 is NOT deleted.
      loadGate.complete();
      await tester.pump();
      await tester.pump();

      expect(composeController(tester).text, 'important draft 2');
      expect(drafts.store.draftFor('host-1:tab-1'), 'important draft 1');
      expect(drafts.store.draftFor('host-1:tab-2'), 'important draft 2');

      await ctrl.selectTab('tab-1');
      await tester.pump();
      expect(composeController(tester).text, 'important draft 1');
    },
  );

  testWidgets(
    'switching away after pre-load hydration before load finishes does not clobber disk draft',
    (tester) async {
      final loadGate = Completer<void>();
      final drafts = await createDraftStore(
        initial: <String, String>{
          'host-1:tab-1': 'saved disk draft',
          'host-1:tab-2': 'tab 2 disk draft',
        },
        loadGate: loadGate,
      );
      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      final ctrl = workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        settle: const Duration(milliseconds: 50),
      );

      // Type on host-1: before TermState and before disk load complete.
      await tester.enterText(find.byType(TextField), 'brief');
      await tester.pump();

      // Hydrate host-1: -> host-1:tab-1 while disk load is still pending.
      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      expect(ctrl.effectiveActiveTabId, 'tab-1');
      expect(composeController(tester).text, 'brief');

      // Switch to tab-2 before disk load finishes without editing tab-1.
      await ctrl.selectTab('tab-2');
      await tester.pump();

      // Disk load completes: tab-1's existing disk draft must win over 'brief'.
      loadGate.complete();
      await tester.pump();
      await tester.pump();

      expect(drafts.store.draftFor('host-1:tab-1'), 'saved disk draft');
      expect(composeController(tester).text, 'tab 2 disk draft');
    },
  );

  testWidgets(
    'optimistic newTab placeholder migrates live text when real tab ID lands',
    (tester) async {
      final drafts = await createDraftStore();
      final newTabGate = Completer<TermState?>();
      final session = _TabbedAuxSession(
        state: _twoTabState(),
        newTabGate: newTabGate,
      );
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      final ctrl = workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'tab 1 draft');
      await tester.pump();

      // Create a new tab: optimistic placeholder tab activates immediately.
      final newTabFuture = ctrl.newTab();
      await tester.pump();
      expect(ctrl.effectiveActiveTabId, startsWith('tunn-pending-tab:'));
      expect(composeController(tester).text, '');

      // Type while the remote newTab RPC is still in flight.
      await tester.enterText(find.byType(TextField), 'npm test');
      await tester.pump();

      // Real tab ID lands -> draft migrates seamlessly and placeholder is dropped.
      newTabGate.complete(
        const TermState(
          cwd: '/home/u',
          muxer: 'rex',
          tabs: [
            TerminalTab(id: 'tab-1', title: 'one'),
            TerminalTab(id: 'tab-2', title: 'two'),
            TerminalTab(id: 'tab-3', title: 'three', active: true),
          ],
        ),
      );
      await newTabFuture;
      await tester.pump();

      expect(composeController(tester).text, 'npm test');
      expect(drafts.store.draftFor('host-1:tab-3'), 'npm test');
      expect(drafts.store.draftFor('host-1:tab-1'), 'tab 1 draft');
      expect(
        drafts.store.drafts.keys.where((k) => k.contains('tunn-pending-tab:')),
        isEmpty,
      );
    },
  );

  testWidgets(
    'disconnect and reconnect preserve compose text without wiping or losing edits',
    (tester) async {
      final drafts = await createDraftStore();
      final reconnectFetchGate = Completer<TermState?>();
      final workspace = createWorkspace(
        FakeTerminalRepository.counting(
          (count) => count == 0
              ? _TabbedAuxSession(state: _twoTabState())
              : _TabbedAuxSession(state: null, fetchGate: reconnectFetchGate),
        ),
      );
      final ctrl = workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'git commit -m "wip"');
      await tester.pump();

      // Disconnect clears TermState tabs (effectiveActiveTabId -> null), but
      // the compose bar must stay anchored on host-1:tab-1 without wiping.
      await tester.runAsync(ctrl.disconnect);
      await tester.pump();
      expect(ctrl.effectiveActiveTabId, isNull);
      expect(composeController(tester).text, 'git commit -m "wip"');

      // Typing while disconnected updates the anchored tab-1 draft directly.
      await tester.enterText(find.byType(TextField), 'git commit -m "wip2"');
      await tester.pump();
      expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip2"');
      expect(drafts.store.draftFor('host-1:'), isNull);

      // Reconnect completes SSH handshake while fetchState() is still in flight
      // (isConnected == true, isReconnecting == false, effectiveActiveTabId == null):
      // compose bar must stay anchored and keep edits made during this RTT.
      await tester.runAsync(ctrl.reconnect);
      await tester.pump();
      expect(ctrl.isConnected, isTrue);
      expect(ctrl.isReconnecting, isFalse);
      expect(ctrl.effectiveActiveTabId, isNull);
      expect(composeController(tester).text, 'git commit -m "wip2"');

      await tester.enterText(find.byType(TextField), 'git commit -m "wip3"');
      await tester.pump();
      expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip3"');
      expect(drafts.store.draftFor('host-1:'), isNull);

      // Live TermState arrives: tab-1 is confirmed with the latest in-flight edit.
      reconnectFetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));
      expect(ctrl.effectiveActiveTabId, 'tab-1');
      expect(composeController(tester).text, 'git commit -m "wip3"');
      expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip3"');
    },
  );

  testWidgets(
    'clear while TerminalPage is open immediately clears field and never resurrects draft',
    (tester) async {
      final drafts = await createDraftStore();
      final sessionA = _TabbedAuxSession(state: _twoTabState());
      final sessionB = _TabbedAuxSession(state: _twoTabState());
      final workspace = createWorkspace(
        FakeTerminalRepository.mapped(
          {'box-a': sessionA, 'box-b': sessionB},
          fallback: (_) => FakeTerminalSession(),
        ),
      );
      final ctrlA = workspace.open(buildHost('box-a'));
      final ctrlB = workspace.open(buildHost('box-b'));
      workspace.activate(ctrlA);

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'top secret token');
      await tester.pump();
      await drafts.store.flush();
      expect(await drafts.repo.load(), isNotEmpty);

      // Clear while TerminalPage is still mounted (e.g. room disconnect).
      await drafts.store.clear();
      await tester.pump();
      expect(composeController(tester).text, '');

      // Switching sessions and disposing must NOT resurrect the cleared draft.
      workspace.activate(ctrlB);
      await tester.pump();
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();

      expect(drafts.store.drafts, isEmpty);
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );

  testWidgets(
    'non-muxer host persists and restores draft under hostId: scope across reopen',
    (tester) async {
      final first = await createDraftStore();
      final session = FakeTerminalSession();
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      workspace.open(buildHost('plain-host'));

      final theme = await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: first.store,
      );

      await tester.enterText(find.byType(TextField), 'ls -la /var/log');
      await tester.pump();

      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();
      expect(await first.repo.load(), <String, String>{
        'plain-host:': 'ls -la /var/log',
      });

      final second = await createDraftStore(kv: first.kv);
      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: second.store,
        themeController: theme,
        settle: null,
      );
      expect(composeController(tester).text, 'ls -la /var/log');
    },
  );

  testWidgets(
    'Send and Insert without Enter immediately delete persisted draft from KvStore',
    (tester) async {
      final drafts = await createDraftStore();
      final workspace = createWorkspace(
        FakeTerminalRepository.counting((_) => _TabbedAuxSession(state: _twoTabState())),
      );
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'echo one');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await drafts.repo.load(), <String, String>{
        'host-1:tab-1': 'echo one',
      });

      // Tap Send: must delete immediately without waiting for debounce.
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
      await tester.pump(const Duration(milliseconds: 200));

      // Now test Insert without Enter.
      await tester.enterText(find.byType(TextField), 'echo two');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await drafts.repo.load(), <String, String>{
        'host-1:tab-1': 'echo two',
      });

      await tester.tap(find.byTooltip('Insert without Enter'));
      await tester.pump();
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );

  testWidgets(
    'clearing compose field to empty or whitespace deletes persisted draft',
    (tester) async {
      final drafts = await createDraftStore();
      final workspace = createWorkspace(
        FakeTerminalRepository.counting((_) => _TabbedAuxSession(state: _twoTabState())),
      );
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'ls -la');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await drafts.repo.load(), <String, String>{
        'host-1:tab-1': 'ls -la',
      });

      await tester.enterText(find.byType(TextField), '   ');
      await tester.pump(const Duration(milliseconds: 350));
      expect(drafts.store.draftFor('host-1:tab-1'), isNull);
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );

  testWidgets(
    'upload path insertion saves draft and survives tab switch and reopen',
    (tester) async {
      final drafts = await createDraftStore();
      final sftpSession = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': <SftpEntry>[]},
      );
      final session = _TabbedAuxSession(
        state: _twoTabState(),
        sftp: sftpSession,
      );
      final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
      final controller = workspace.open(buildHost('host-1'));

      final theme = await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
        sftpRepository: FakeSftpRepository(sftpSession),
        uploadFilePicker: (_) async => [
          SftpUploadFile(
            source: () => Stream.value(Uint8List.fromList([1, 2, 3])),
            name: 'notes.txt',
            size: 3,
          ),
        ],
      );

      await tester.scrollUntilVisible(
        find.byIcon(Icons.add_photo_alternate_rounded),
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
      await tester.tap(find.byIcon(Icons.add_photo_alternate_rounded));
      await tester.pump();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      final inserted = composeController(tester).text;
      expect(inserted, contains('notes.txt'));
      expect(inserted.endsWith(' '), isTrue);

      // Switch to tab-2 and back to tab-1.
      await controller.selectTab('tab-2');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(composeController(tester).text, '');

      await controller.selectTab('tab-1');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 500));
      expect(composeController(tester).text, inserted);

      // Dispose and reopen with a fresh ComposeDraftStore backed by same KvStore.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();

      final reloaded = await createDraftStore(kv: drafts.kv);
      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: reloaded.store,
        themeController: theme,
        sftpRepository: FakeSftpRepository(sftpSession),
        settle: null,
      );
      expect(composeController(tester).text, inserted);
    },
  );

  testWidgets(
    'app background immediately flushes pending debounced draft to KvStore',
    (tester) async {
      final drafts = await createDraftStore(
        debounceDuration: const Duration(seconds: 5),
      );
      final workspace = createWorkspace(
        FakeTerminalRepository.counting((_) => _TabbedAuxSession(state: _twoTabState())),
      );
      workspace.open(buildHost('host-1'));

      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: drafts.store,
      );

      await tester.enterText(find.byType(TextField), 'pending background save');
      await tester.pump();
      // Still within the 5s debounce window, so KvStore has not been written.
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();

      expect(await drafts.repo.load(), <String, String>{
        'host-1:tab-1': 'pending background save',
      });
    },
  );

  testWidgets(
    'dispose and restart restores draft with cursor at end for both pre-loaded and cold async load',
    (tester) async {
      final first = await createDraftStore(
        debounceDuration: const Duration(seconds: 5),
      );
      final workspace = createWorkspace(
        FakeTerminalRepository.counting((_) => _TabbedAuxSession(state: _twoTabState())),
      );
      workspace.open(buildHost('host-1'));

      final theme = await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: first.store,
      );

      await tester.enterText(find.byType(TextField), 'survives restart');
      await tester.pump();

      // Disposing TerminalPage flushes even though debounce hasn't fired.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();
      expect(await first.repo.load(), <String, String>{
        'host-1:tab-1': 'survives restart',
      });

      // 1) Pre-loaded restart.
      final preloaded = await createDraftStore(kv: first.kv);
      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: preloaded.store,
        themeController: theme,
        settle: null,
      );

      expect(composeController(tester).text, 'survives restart');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'survives restart'.length),
      );

      // 2) Cold async load restart.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();

      final loadGate = Completer<void>();
      final cold = await createDraftStore(kv: first.kv, loadGate: loadGate);
      await pumpDraftTerminal(
        tester,
        workspace: workspace,
        draftStore: cold.store,
        themeController: theme,
        settle: null,
      );
      expect(composeController(tester).text, '');

      loadGate.complete();
      await tester.pump();
      await tester.pump();

      expect(composeController(tester).text, 'survives restart');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'survives restart'.length),
      );
    },
  );

  testWidgets(
    'AppShell disconnect and SecureRoomRepository clearIdentity wipe persisted drafts',
    (tester) async {
      final drafts = await createDraftStore();
      drafts.store.setDraft('workstation-a:tab-1', 'sensitive draft');
      await drafts.store.flush();
      expect(await drafts.repo.load(), isNotEmpty);

      final identity = const TestSshKeyService().generateEd25519(
        comment: 'test',
      );
      final roomRepo = InMemoryRoomRepository(
        identity: RoomIdentity(
          privateKeyPem: identity.privateKeyPem,
          publicKeyOpenSsh: identity.details.publicKeyOpenSsh,
          fingerprintSha256: identity.details.fingerprintSha256,
          comment: identity.details.comment,
        ),
        paired: true,
      );
      final roomClient = FakeRoomClient(
        info: const RoomInfo(
          room: 'room-1',
          self: 'client',
          nodes: [
            RoomNode(
              name: 'workstation-a',
              platform: 'linux',
              online: true,
            ),
          ],
        ),
      );
      final roomController = RoomController(roomRepo, roomClient);
      addTearDown(roomController.dispose);

      final workspace = createWorkspace(FakeTerminalRepository.noNetwork());

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: roomController,
            terminalRepository: FakeTerminalRepository.noNetwork(),
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            deps: AppShellDeps(
              controllers: AppShellControllers(composeDraftStore: drafts.store),
            ),
          ),
        ),
      );
      for (var i = 0; i < 10; i++) {
        await tester.pump(const Duration(milliseconds: 20));
      }
      expect(roomController.status, RoomStatus.ready);

      // Disconnecting via RoomController transitions status -> needsSetup and
      // AppShell clears the persisted compose drafts.
      await roomController.disconnect();
      await tester.pump();
      await tester.pump();

      expect(drafts.store.drafts, isEmpty);
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);

      // Also verify SecureRoomRepository.clearIdentity callback wiring pattern.
      drafts.store.setDraft('workstation-a:tab-2', 'another draft');
      await drafts.store.flush();
      expect(await drafts.repo.load(), isNotEmpty);

      final secureRepo = SecureRoomRepository(
        InMemorySecureStorage(),
        drafts.kv,
        const TestSshKeyService(),
        onClearIdentity: (_, _) => drafts.store.clear(),
      );
      await secureRepo.clearIdentity();

      expect(drafts.store.drafts, isEmpty);
      expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );
}

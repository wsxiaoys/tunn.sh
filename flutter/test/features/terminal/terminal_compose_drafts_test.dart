import 'dart:async';
import 'dart:typed_data';

import 'package:conduit/app/app_shell.dart';
import 'package:conduit/core/domain/room_target.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/features/app_lock/presentation/app_lock_controller.dart';
import 'package:conduit/features/browser/data/browser_storage_repository.dart';
import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:conduit/features/room/data/secure_room_repository.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/presentation/room_controller.dart';
import 'package:conduit/features/sftp/domain/sftp_entry.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/sftp/domain/sftp_upload_file.dart';
import 'package:conduit/features/terminal/data/kv_compose_draft_repository.dart';
import 'package:conduit/features/terminal/domain/compose_draft_repository.dart';
import 'package:conduit/features/terminal/domain/compose_draft_store.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:wakelock_plus_platform_interface/wakelock_plus_platform_interface.dart';

import '../../support/test_doubles.dart';

class _NoopWakelock extends WakelockPlusPlatformInterface {
  @override
  Future<void> toggle({required bool enable}) async {}

  @override
  Future<bool> get enabled async => false;
}

class _TabbedAuxSession extends TrackableTerminalSession
    implements SshSessionAux {
  _TabbedAuxSession({required this.state, this.fetchGate, this.sftp});

  TermState? state;
  Completer<TermState?>? fetchGate;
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
    }
    return state;
  }

  @override
  Future<void> focus() async {}

  @override
  Future<void> blur() async {}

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

class _PerHostTerminalRepository implements SshTerminalRepository {
  _PerHostTerminalRepository(this._sessionsByHostId);

  final Map<String, SshTerminalSession> _sessionsByHostId;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
    String? initialTabId,
  }) async {
    return _sessionsByHostId[host.id] ?? TrackableTerminalSession();
  }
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
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  TextField composeField(WidgetTester tester) =>
      tester.widget<TextField>(find.byType(TextField));

  TextEditingController composeController(WidgetTester tester) =>
      composeField(tester).controller!;

  testWidgets(
    'switching tabs on the same node isolates drafts and restores cursor at end',
    (tester) async {
      final kv = MemoryKvStore();
      final draftStore = ComposeDraftStore(
        repository: KvComposeDraftRepository(kv),
      );
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      final host = buildHost('workstation-a');
      final controller = workspace.open(host);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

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
      final kv = MemoryKvStore();
      final draftStore = ComposeDraftStore(
        repository: KvComposeDraftRepository(kv),
      );
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final hostA = buildHost('box-a');
      final hostB = buildHost('box-b');
      final sessionA = _TabbedAuxSession(state: _twoTabState());
      final sessionB = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        _PerHostTerminalRepository(<String, SshTerminalSession>{
          hostA.id: sessionA,
          hostB.id: sessionB,
        }),
      );
      addTearDown(workspace.dispose);
      final ctrlA = workspace.open(hostA);
      final ctrlB = workspace.open(hostB);
      workspace.activate(ctrlA);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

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
      final kv = MemoryKvStore();
      final draftStore = ComposeDraftStore(
        repository: KvComposeDraftRepository(kv),
      );
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      // Type before tab state arrives (`host-1:`).
      await tester.enterText(find.byType(TextField), 'typed early');
      await tester.pump();
      expect(draftStore.draftFor('host-1:'), 'typed early');

      // Now tab hydration lands (`host-1:tab-1`).
      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      expect(composeController(tester).text, 'typed early');
      expect(draftStore.draftFor('host-1:'), isNull);
      expect(draftStore.draftFor('host-1:tab-1'), 'typed early');
    },
  );

  testWidgets(
    'initial hydration preserves existing saved draft for target tab',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      await repo.save(<String, String>{
        'host-1:tab-1': 'saved tab draft',
      });
      final draftStore = ComposeDraftStore(repository: repo);
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final fetchGate = Completer<TermState?>();
      final session = _TabbedAuxSession(state: null, fetchGate: fetchGate);
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      // Even if the user types briefly before hydration, target's saved draft wins.
      await tester.enterText(find.byType(TextField), 'brief note');
      await tester.pump();

      fetchGate.complete(_twoTabState());
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));

      expect(composeController(tester).text, 'saved tab draft');
      expect(draftStore.draftFor('host-1:tab-1'), 'saved tab draft');
    },
  );

  testWidgets(
    'Send and Insert without Enter immediately delete persisted draft from KvStore',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      final draftStore = ComposeDraftStore(repository: repo);
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      await tester.enterText(find.byType(TextField), 'echo one');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await repo.load(), <String, String>{'host-1:tab-1': 'echo one'});

      // Tap Send: must delete immediately without waiting for debounce.
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
      await tester.pump(const Duration(milliseconds: 200));

      // Now test Insert without Enter.
      await tester.enterText(find.byType(TextField), 'echo two');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await repo.load(), <String, String>{'host-1:tab-1': 'echo two'});

      await tester.tap(find.byTooltip('Insert without Enter'));
      await tester.pump();
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );

  testWidgets(
    'clearing compose field to empty or whitespace deletes persisted draft',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      final draftStore = ComposeDraftStore(repository: repo);
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      await tester.enterText(find.byType(TextField), 'ls -la');
      await tester.pump(const Duration(milliseconds: 350));
      expect(await repo.load(), <String, String>{'host-1:tab-1': 'ls -la'});

      await tester.enterText(find.byType(TextField), '   ');
      await tester.pump(const Duration(milliseconds: 350));
      expect(draftStore.draftFor('host-1:tab-1'), isNull);
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );

  testWidgets(
    'upload path insertion saves draft and survives tab switch and reopen',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      final draftStore = ComposeDraftStore(repository: repo);
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final sftpSession = FakeSftpSession(
        home: '/home/u',
        tree: {'/home/u': <SftpEntry>[]},
      );
      final session = _TabbedAuxSession(
        state: _twoTabState(),
        sftp: sftpSession,
      );
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      final controller = workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: FakeSftpRepository(sftpSession),
            draftStore: draftStore,
            uploadFilePicker: () async => [
              SftpUploadFile(
                source: () => Stream.value(Uint8List.fromList([1, 2, 3])),
                name: 'shot.png',
                size: 3,
              ),
            ],
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      await tester.scrollUntilVisible(
        find.byIcon(Icons.upload_file_rounded),
        80,
        scrollable: find
            .descendant(
              of: find.byType(TerminalKeyboardBar),
              matching: find.byType(Scrollable),
            )
            .first,
      );
      await tester.tap(find.byIcon(Icons.upload_file_rounded));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));
      await tester.tap(find.text('Upload'));
      await tester.pump();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 350));

      final inserted = composeController(tester).text;
      expect(inserted, contains('shot.png'));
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

      final reloadedStore = ComposeDraftStore(repository: repo);
      addTearDown(reloadedStore.dispose);
      await reloadedStore.load();

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: FakeSftpRepository(sftpSession),
            draftStore: reloadedStore,
          ),
        ),
      );
      await tester.pump();
      expect(composeController(tester).text, inserted);
    },
  );

  testWidgets(
    'app background immediately flushes pending debounced draft to KvStore',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      final draftStore = ComposeDraftStore(
        repository: repo,
        debounceDuration: const Duration(seconds: 5),
      );
      addTearDown(draftStore.dispose);
      await draftStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: draftStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      await tester.enterText(find.byType(TextField), 'pending background save');
      await tester.pump();
      // Still within the 5s debounce window, so KvStore has not been written.
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);

      tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
      await tester.pump();

      expect(await repo.load(), <String, String>{
        'host-1:tab-1': 'pending background save',
      });
    },
  );

  testWidgets(
    'dispose and restart restores draft with cursor at end for both pre-loaded and cold async load',
    (tester) async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);
      final firstStore = ComposeDraftStore(
        repository: repo,
        debounceDuration: const Duration(seconds: 5),
      );
      addTearDown(firstStore.dispose);
      await firstStore.load();

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();

      final session = _TabbedAuxSession(state: _twoTabState());
      final workspace = TerminalWorkspaceController(
        ImmediateTerminalRepository(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('host-1'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: firstStore,
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      await tester.enterText(find.byType(TextField), 'survives restart');
      await tester.pump();

      // Disposing TerminalPage flushes even though debounce hasn't fired.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();
      expect(await repo.load(), <String, String>{
        'host-1:tab-1': 'survives restart',
      });

      // 1) Pre-loaded restart.
      final preloadedStore = ComposeDraftStore(repository: repo);
      addTearDown(preloadedStore.dispose);
      await preloadedStore.load();

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: preloadedStore,
          ),
        ),
      );
      await tester.pump();

      expect(composeController(tester).text, 'survives restart');
      expect(
        composeController(tester).selection,
        const TextSelection.collapsed(offset: 'survives restart'.length),
      );

      // 2) Cold async load restart.
      await tester.pumpWidget(const MaterialApp(home: SizedBox.shrink()));
      await tester.pump();

      final loadGate = Completer<void>();
      final coldStore = ComposeDraftStore(
        repository: _DelayedLoadDraftRepository(repo, loadGate),
      );
      addTearDown(coldStore.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            draftStore: coldStore,
          ),
        ),
      );
      await tester.pump();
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
      final kv = MemoryKvStore();
      final draftRepo = KvComposeDraftRepository(kv);
      final draftStore = ComposeDraftStore(repository: draftRepo);
      addTearDown(draftStore.dispose);
      await draftStore.load();

      draftStore.setDraft('workstation-a:tab-1', 'sensitive draft');
      await draftStore.flush();
      expect(await draftRepo.load(), isNotEmpty);

      final identity = const Dartssh2SshKeyService().generateEd25519(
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

      final workspace = TerminalWorkspaceController(
        NoNetworkTerminalRepository(),
      );
      addTearDown(workspace.dispose);
      final lockController = AppLockController(AlwaysAuthenticates());
      await lockController.unlock();

      await tester.pumpWidget(
        MaterialApp(
          home: AppShell(
            roomController: roomController,
            terminalRepository: NoNetworkTerminalRepository(),
            workspaceController: workspace,
            themeController: ThemeController(InMemoryThemePreferences()),
            lockController: lockController,
            sftpRepository: NoNetworkSftpRepository(),
            browserStorage: BrowserStorageRepository(MemoryKvStore()),
            composeDraftStore: draftStore,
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

      expect(draftStore.drafts, isEmpty);
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);

      // Also verify SecureRoomRepository.clearIdentity callback wiring pattern.
      draftStore.setDraft('workstation-a:tab-2', 'another draft');
      await draftStore.flush();
      expect(await draftRepo.load(), isNotEmpty);

      final secureRepo = SecureRoomRepository(
        InMemorySecureStorage(),
        kv,
        const Dartssh2SshKeyService(),
        onClearIdentity: (_, _) => draftStore.clear(),
      );
      await secureRepo.clearIdentity();

      expect(draftStore.drafts, isEmpty);
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
    },
  );
}

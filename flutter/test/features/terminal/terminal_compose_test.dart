import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';
import 'dart:ui' as ui;

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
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
import 'package:tunn_app/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/ssh_terminal_session.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../app/app_shell_test_support.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';
import '../../support/test_ssh_key.dart';

ControllableAuxSession _tabbedAuxSession({
  required TermState? state,
  Completer<TermState?>? fetchGate,
  Completer<TermState?>? newTabGate,
  SftpSession? sftp,
}) => ControllableAuxSession(
  state: state,
  onFetchState: fetchGate == null ? null : () => fetchGate.future,
  onTabAction: newTabGate == null
      ? null
      : (action, {id, cwd, harness, prompt}) async =>
            action == TerminalTabAction.newTab ? newTabGate.future : state,
  sftpSession:
      sftp ?? FakeSftpSession(home: '/home/u', tree: {'/home/u': <SftpEntry>[]}),
);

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

TermState _twoTabState({String activeId = 'tab-1'}) => TermState(
  cwd: '/workspace',
  muxer: 'herdr',
  tabs: [
    TerminalTab(id: 'tab-1', title: 'shell-1', active: activeId == 'tab-1'),
    TerminalTab(id: 'tab-2', title: 'shell-2', active: activeId == 'tab-2'),
  ],
);

Future<Uint8List> _createTinyPng() async {
  final recorder = ui.PictureRecorder();
  Canvas(recorder).drawRect(
    const Rect.fromLTWH(0, 0, 16, 16),
    Paint()..color = const Color(0xFF2288FF),
  );
  final picture = recorder.endRecording();
  final image = await picture.toImage(16, 16);
  try {
    final data = await image.toByteData(format: ui.ImageByteFormat.png);
    return data!.buffer.asUint8List();
  } finally {
    image.dispose();
    picture.dispose();
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  installNoopWakelock();

  TextField composeField(WidgetTester tester) => tester.widget<TextField>(find.byType(TextField));
  TextEditingController composeController(WidgetTester tester) => composeField(tester).controller!;
  List<String> sentStrings(FakeTerminalSession wire) => wire.sent.map(utf8.decode).toList();

  Future<void> enterCompose(WidgetTester tester, String text, {Duration? after}) async {
    await tester.enterText(find.byType(TextField), text);
    await tester.pump(after ?? Duration.zero);
  }

  Future<void> updateEditing(
    WidgetTester tester,
    String text, {
    int? offset,
    TextSelection? selection,
  }) async {
    tester.testTextInput.updateEditingValue(
      TextEditingValue(
        text: text,
        selection: selection ?? TextSelection.collapsed(offset: offset ?? text.length),
      ),
    );
    await tester.pump();
  }

  void expectCompose(WidgetTester tester, String text, {bool cursorAtEnd = false}) {
    final ctrl = composeController(tester);
    expect(ctrl.text, text);
    if (cursorAtEnd) expect(ctrl.selection, TextSelection.collapsed(offset: text.length));
  }

  Future<void> unmountPage(WidgetTester tester) =>
      pumpTerminalApp(tester, const SizedBox.shrink(), scaffold: false);

  Future<({MemoryKvStore kv, KvComposeDraftRepository repo, ComposeDraftStore store})>
  createDraftStore({
    MemoryKvStore? kv,
    Map<String, String>? initial,
    Completer<void>? loadGate,
    Duration? debounceDuration,
    bool preload = true,
  }) async {
    final storeKv = kv ?? MemoryKvStore();
    final repo = KvComposeDraftRepository(storeKv);
    if (initial != null) await repo.save(initial);
    final ComposeDraftRepository effectiveRepo =
        loadGate == null ? repo : _DelayedLoadDraftRepository(repo, loadGate);
    final store = debounceDuration != null
        ? ComposeDraftStore(repository: effectiveRepo, debounceDuration: debounceDuration)
        : ComposeDraftStore(repository: effectiveRepo);
    addTearDown(store.dispose);
    if (preload && loadGate == null) await store.load();
    return (kv: storeKv, repo: repo, store: store);
  }

  TerminalWorkspaceController createWorkspace(SshTerminalRepository repo) {
    final workspace = TerminalWorkspaceController(repo);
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
  }) async => (await pumpTerminalPage(
    tester,
    workspace: workspace,
    themeController: themeController,
    inputLineMode: true,
    sftpRepository: sftpRepository,
    deps: TerminalPageDeps(draftStore: draftStore, uploadFilePicker: uploadFilePicker),
    settleDuration: settle ?? Duration.zero,
  )).themeController;

  Future<({
    MemoryKvStore kv,
    KvComposeDraftRepository repo,
    ComposeDraftStore store,
    TerminalWorkspaceController workspace,
    TerminalSessionController controller,
    ThemeController theme,
  })> pumpTabbedDraftPage(
    WidgetTester tester, {
    String hostId = 'host-1',
    TermState? state,
    bool hasInitialState = true,
    Completer<TermState?>? fetchGate,
    Completer<TermState?>? newTabGate,
    Map<String, String>? initialDrafts,
    Completer<void>? loadGate,
    Duration? debounceDuration,
    Duration? settle = const Duration(milliseconds: 100),
    SftpSession? sftp,
    TerminalUploadFilePicker? uploadFilePicker,
  }) async {
    final drafts = await createDraftStore(
      initial: initialDrafts,
      loadGate: loadGate,
      debounceDuration: debounceDuration,
    );
    final session = _tabbedAuxSession(
      state: hasInitialState ? (state ?? _twoTabState()) : null,
      fetchGate: fetchGate,
      newTabGate: newTabGate,
      sftp: sftp,
    );
    final workspace = createWorkspace(FakeTerminalRepository.immediate(session));
    final controller = workspace.open(buildHost(hostId));
    final theme = await pumpDraftTerminal(
      tester,
      workspace: workspace,
      draftStore: drafts.store,
      sftpRepository: sftp == null ? null : FakeSftpRepository(sftp),
      uploadFilePicker: uploadFilePicker,
      settle: settle,
    );
    return (
      kv: drafts.kv,
      repo: drafts.repo,
      store: drafts.store,
      workspace: workspace,
      controller: controller,
      theme: theme,
    );
  }

  Future<({
    TextEditingController controller,
    List<String> sent,
    List<String> inserted,
    List<String> largePastes,
  })> pumpComposeBar(
    WidgetTester tester, {
    void Function(Uint8List bytes, String mimeType, String? uri)? onImageInserted,
    bool focusField = false,
  }) async {
    final controller = TextEditingController();
    addTearDown(controller.dispose);
    final sent = <String>[];
    final inserted = <String>[];
    final largePastes = <String>[];
    await pumpTerminalApp(
      tester,
      TerminalComposeInputBar(
        palette: AppPalette.tunn,
        brightness: Brightness.dark,
        controller: controller,
        onSend: sent.add,
        onInsert: inserted.add,
        modifiersArmed: () => false,
        onModifierChord: (_) {},
        onImageInserted: onImageInserted,
        onLargeTextPasted: largePastes.add,
      ),
    );
    if (focusField) {
      await tester.tap(find.byType(TextField));
      await tester.pump();
    }
    return (controller: controller, sent: sent, inserted: inserted, largePastes: largePastes);
  }

  Future<({FakeTerminalSession session, FakeSftpSession sftp, TerminalSessionController controller})>
  pumpSftpComposePage(WidgetTester tester, {required String hostName}) async {
    final session = FakeTerminalSession();
    final sftp = FakeSftpSession(home: '/home/u', tree: {'/home/u': []});
    final harness = await pumpTerminalPage(
      tester,
      session: session,
      hostName: hostName,
      loadTheme: false,
      inputLineMode: true,
      sftpRepository: FakeSftpRepository(sftp),
      connectSynchronously: true,
      settleDuration: Duration.zero,
    );
    return (session: session, sftp: sftp, controller: harness.controller);
  }

  testWidgets('switching tabs on the same node isolates drafts and restores cursor at end', (
    tester,
  ) async {
    final h = await pumpTabbedDraftPage(tester, hostId: 'workstation-a');
    expect(h.controller.effectiveActiveTabId, 'tab-1');

    await enterCompose(tester, 'git diff --stat');
    await h.controller.selectTab('tab-2');
    await pumpTransition(tester, duration: const Duration(milliseconds: 500));
    expectCompose(tester, '');

    await enterCompose(tester, 'cargo test');
    await h.controller.selectTab('tab-1');
    await pumpTransition(tester, duration: const Duration(milliseconds: 500));
    expectCompose(tester, 'git diff --stat', cursorAtEnd: true);

    await h.controller.selectTab('tab-2');
    await pumpTransition(tester, duration: const Duration(milliseconds: 500));
    expectCompose(tester, 'cargo test', cursorAtEnd: true);
  });

  testWidgets('switching nodes isolates drafts and restores cursor at end', (
    tester,
  ) async {
    final drafts = await createDraftStore();
    final hostA = buildHost('box-a');
    final hostB = buildHost('box-b');
    final workspace = createWorkspace(
      FakeTerminalRepository.mapped(
        <String, SshTerminalSession>{
          hostA.id: _tabbedAuxSession(state: _twoTabState()),
          hostB.id: _tabbedAuxSession(state: _twoTabState()),
        },
        fallback: (_) => FakeTerminalSession(),
      ),
    );
    final ctrlA = workspace.open(hostA);
    final ctrlB = workspace.open(hostB);
    workspace.activate(ctrlA);
    await pumpDraftTerminal(tester, workspace: workspace, draftStore: drafts.store);

    await enterCompose(tester, 'draft on box-a');
    workspace.activate(ctrlB);
    await pumpTransition(tester, duration: const Duration(milliseconds: 100));
    expectCompose(tester, '');

    await enterCompose(tester, 'draft on box-b');
    workspace.activate(ctrlA);
    await tester.pump();
    expectCompose(tester, 'draft on box-a', cursorAtEnd: true);
  });

  testWidgets('initial hydration migrates live typed text seamlessly and removes hostId: key', (
    tester,
  ) async {
    final fetchGate = Completer<TermState?>();
    final h = await pumpTabbedDraftPage(
      tester,
      hasInitialState: false,
      fetchGate: fetchGate,
      settle: const Duration(milliseconds: 50),
    );

    await enterCompose(tester, 'typed early');
    expect(h.store.draftFor('host-1:'), 'typed early');

    fetchGate.complete(_twoTabState());
    await pumpTransition(tester, duration: const Duration(milliseconds: 50));

    expectCompose(tester, 'typed early');
    expect(h.store.draftFor('host-1:'), isNull);
    expect(h.store.draftFor('host-1:tab-1'), 'typed early');
  });

  testWidgets('initial hydration preserves existing saved draft for target tab', (
    tester,
  ) async {
    final fetchGate = Completer<TermState?>();
    final h = await pumpTabbedDraftPage(
      tester,
      hasInitialState: false,
      fetchGate: fetchGate,
      initialDrafts: const {'host-1:tab-1': 'saved tab draft'},
      settle: const Duration(milliseconds: 50),
    );

    await enterCompose(tester, 'brief note');
    fetchGate.complete(_twoTabState());
    await pumpTransition(tester, duration: const Duration(milliseconds: 50));

    expectCompose(tester, 'saved tab draft');
    expect(h.store.draftFor('host-1:tab-1'), 'saved tab draft');
    expect(h.store.draftFor('host-1:'), isNull);
  });

  testWidgets('pre-load hydration yields to existing disk draft once cold load finishes', (
    tester,
  ) async {
    final loadGate = Completer<void>();
    final fetchGate = Completer<TermState?>();
    final h = await pumpTabbedDraftPage(
      tester,
      hasInitialState: false,
      fetchGate: fetchGate,
      loadGate: loadGate,
      initialDrafts: const {'host-1:tab-1': 'saved tab draft'},
      settle: const Duration(milliseconds: 50),
    );

    await enterCompose(tester, 'brief');
    fetchGate.complete(_twoTabState());
    await pumpTransition(tester, duration: const Duration(milliseconds: 50));
    expectCompose(tester, 'brief');

    loadGate.complete();
    await tester.pump();
    await tester.pump();

    expectCompose(tester, 'saved tab draft');
    expect(h.store.draftFor('host-1:tab-1'), 'saved tab draft');
    expect(h.store.draftFor('host-1:'), isNull);
  });

  testWidgets('switching tabs before cold load finishes preserves untouched disk drafts', (
    tester,
  ) async {
    final loadGate = Completer<void>();
    final h = await pumpTabbedDraftPage(
      tester,
      loadGate: loadGate,
      initialDrafts: const {
        'host-1:tab-1': 'important draft 1',
        'host-1:tab-2': 'important draft 2',
      },
      settle: const Duration(milliseconds: 50),
    );
    expect(h.controller.effectiveActiveTabId, 'tab-1');
    expectCompose(tester, '');

    await h.controller.selectTab('tab-2');
    await tester.pump();
    expect(h.controller.effectiveActiveTabId, 'tab-2');

    loadGate.complete();
    await tester.pump();
    await tester.pump();

    expectCompose(tester, 'important draft 2');
    expect(h.store.draftFor('host-1:tab-1'), 'important draft 1');
    expect(h.store.draftFor('host-1:tab-2'), 'important draft 2');

    await h.controller.selectTab('tab-1');
    await tester.pump();
    expectCompose(tester, 'important draft 1');
  });

  testWidgets('switching away after pre-load hydration before load finishes does not clobber disk draft', (
    tester,
  ) async {
    final loadGate = Completer<void>();
    final fetchGate = Completer<TermState?>();
    final h = await pumpTabbedDraftPage(
      tester,
      hasInitialState: false,
      fetchGate: fetchGate,
      loadGate: loadGate,
      initialDrafts: const {
        'host-1:tab-1': 'saved disk draft',
        'host-1:tab-2': 'tab 2 disk draft',
      },
      settle: const Duration(milliseconds: 50),
    );

    await enterCompose(tester, 'brief');
    fetchGate.complete(_twoTabState());
    await pumpTransition(tester, duration: const Duration(milliseconds: 50));
    expect(h.controller.effectiveActiveTabId, 'tab-1');
    expectCompose(tester, 'brief');

    await h.controller.selectTab('tab-2');
    await tester.pump();

    loadGate.complete();
    await tester.pump();
    await tester.pump();

    expect(h.store.draftFor('host-1:tab-1'), 'saved disk draft');
    expectCompose(tester, 'tab 2 disk draft');
  });

  testWidgets('optimistic newTab placeholder migrates live text when real tab ID lands', (
    tester,
  ) async {
    final newTabGate = Completer<TermState?>();
    final h = await pumpTabbedDraftPage(tester, newTabGate: newTabGate);

    await enterCompose(tester, 'tab 1 draft');
    final newTabFuture = h.controller.newTab();
    await tester.pump();
    expect(h.controller.effectiveActiveTabId, startsWith('tunn-pending-tab:'));
    expectCompose(tester, '');

    await enterCompose(tester, 'npm test');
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

    expectCompose(tester, 'npm test');
    expect(h.store.draftFor('host-1:tab-3'), 'npm test');
    expect(h.store.draftFor('host-1:tab-1'), 'tab 1 draft');
    expect(h.store.drafts.keys.where((k) => k.contains('tunn-pending-tab:')), isEmpty);
  });

  testWidgets('disconnect and reconnect preserve compose text without wiping or losing edits', (
    tester,
  ) async {
    final drafts = await createDraftStore();
    final reconnectFetchGate = Completer<TermState?>();
    final workspace = createWorkspace(
      FakeTerminalRepository.counting(
        (count) => count == 0
            ? _tabbedAuxSession(state: _twoTabState())
            : _tabbedAuxSession(state: null, fetchGate: reconnectFetchGate),
      ),
    );
    final ctrl = workspace.open(buildHost('host-1'));
    await pumpDraftTerminal(tester, workspace: workspace, draftStore: drafts.store);

    await enterCompose(tester, 'git commit -m "wip"');

    // Disconnect clears TermState tabs; compose stays anchored on host-1:tab-1.
    await tester.runAsync(ctrl.disconnect);
    await tester.pump();
    expect(ctrl.effectiveActiveTabId, isNull);
    expectCompose(tester, 'git commit -m "wip"');

    await enterCompose(tester, 'git commit -m "wip2"');
    expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip2"');
    expect(drafts.store.draftFor('host-1:'), isNull);

    // Reconnect completes SSH handshake while fetchState() is still in flight.
    await tester.runAsync(ctrl.reconnect);
    await tester.pump();
    expect(ctrl.isConnected, isTrue);
    expect(ctrl.isReconnecting, isFalse);
    expect(ctrl.effectiveActiveTabId, isNull);
    expectCompose(tester, 'git commit -m "wip2"');

    await enterCompose(tester, 'git commit -m "wip3"');
    expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip3"');
    expect(drafts.store.draftFor('host-1:'), isNull);

    reconnectFetchGate.complete(_twoTabState());
    await pumpTransition(tester, duration: const Duration(milliseconds: 100));
    expect(ctrl.effectiveActiveTabId, 'tab-1');
    expectCompose(tester, 'git commit -m "wip3"');
    expect(drafts.store.draftFor('host-1:tab-1'), 'git commit -m "wip3"');
  });

  testWidgets('clear while TerminalPage is open immediately clears field and never resurrects draft', (
    tester,
  ) async {
    final drafts = await createDraftStore();
    final workspace = createWorkspace(
      FakeTerminalRepository.mapped(
        {
          'box-a': _tabbedAuxSession(state: _twoTabState()),
          'box-b': _tabbedAuxSession(state: _twoTabState()),
        },
        fallback: (_) => FakeTerminalSession(),
      ),
    );
    final ctrlA = workspace.open(buildHost('box-a'));
    final ctrlB = workspace.open(buildHost('box-b'));
    workspace.activate(ctrlA);
    await pumpDraftTerminal(tester, workspace: workspace, draftStore: drafts.store);

    await enterCompose(tester, 'top secret token');
    await drafts.store.flush();
    expect(await drafts.repo.load(), isNotEmpty);

    await drafts.store.clear();
    await tester.pump();
    expectCompose(tester, '');

    workspace.activate(ctrlB);
    await tester.pump();
    await unmountPage(tester);

    expect(drafts.store.drafts, isEmpty);
    expect(await drafts.kv.read(KvComposeDraftRepository.storageKey), isNull);
  });

  testWidgets('non-muxer host persists and restores draft under hostId: scope across reopen', (
    tester,
  ) async {
    final first = await createDraftStore();
    final workspace = createWorkspace(
      FakeTerminalRepository.immediate(FakeTerminalSession()),
    );
    workspace.open(buildHost('plain-host'));
    final theme = await pumpDraftTerminal(
      tester,
      workspace: workspace,
      draftStore: first.store,
    );

    await enterCompose(tester, 'ls -la /var/log');
    await unmountPage(tester);
    expect(await first.repo.load(), const {'plain-host:': 'ls -la /var/log'});

    final second = await createDraftStore(kv: first.kv);
    await pumpDraftTerminal(
      tester,
      workspace: workspace,
      draftStore: second.store,
      themeController: theme,
      settle: null,
    );
    expectCompose(tester, 'ls -la /var/log');
  });

  testWidgets('Send, Insert without Enter, and clearing to whitespace delete persisted draft', (
    tester,
  ) async {
    final h = await pumpTabbedDraftPage(tester);

    await enterCompose(tester, 'echo one', after: const Duration(milliseconds: 350));
    expect(await h.repo.load(), const {'host-1:tab-1': 'echo one'});

    await tester.tap(find.byTooltip('Send'));
    await tester.pump();
    expect(await h.kv.read(KvComposeDraftRepository.storageKey), isNull);
    await tester.pump(const Duration(milliseconds: 200));

    await enterCompose(tester, 'echo two', after: const Duration(milliseconds: 350));
    expect(await h.repo.load(), const {'host-1:tab-1': 'echo two'});

    await tester.tap(find.byTooltip('Insert without Enter'));
    await tester.pump();
    expect(await h.kv.read(KvComposeDraftRepository.storageKey), isNull);

    await enterCompose(tester, 'ls -la', after: const Duration(milliseconds: 350));
    expect(await h.repo.load(), const {'host-1:tab-1': 'ls -la'});

    await enterCompose(tester, '   ', after: const Duration(milliseconds: 350));
    expect(h.store.draftFor('host-1:tab-1'), isNull);
    expect(await h.kv.read(KvComposeDraftRepository.storageKey), isNull);
  });

  testWidgets('upload path insertion saves draft and survives tab switch and reopen', (
    tester,
  ) async {
    final sftpSession = FakeSftpSession(home: '/home/u', tree: {'/home/u': <SftpEntry>[]});
    final h = await pumpTabbedDraftPage(
      tester,
      sftp: sftpSession,
      uploadFilePicker: (_) async => [
        SftpUploadFile(
          source: () => Stream.value(Uint8List.fromList([1, 2, 3])),
          name: 'notes.txt',
          size: 3,
        ),
      ],
    );

    await tester.scrollUntilVisible(
      find.byIcon(Icons.image_rounded),
      80,
      scrollable: find
          .descendant(of: find.byType(TerminalKeyboardBar), matching: find.byType(Scrollable))
          .first,
    );
    await tester.tap(find.byIcon(Icons.image_rounded));
    await tester.pump();
    await pumpTransition(tester);

    final inserted = composeController(tester).text;
    expect(inserted, contains('notes.txt'));
    expect(inserted.endsWith(' '), isTrue);

    await h.controller.selectTab('tab-2');
    await pumpTransition(tester, duration: const Duration(milliseconds: 500));
    expectCompose(tester, '');

    await h.controller.selectTab('tab-1');
    await pumpTransition(tester, duration: const Duration(milliseconds: 500));
    expectCompose(tester, inserted);

    await unmountPage(tester);
    final reloaded = await createDraftStore(kv: h.kv);
    await pumpDraftTerminal(
      tester,
      workspace: h.workspace,
      draftStore: reloaded.store,
      themeController: h.theme,
      sftpRepository: FakeSftpRepository(sftpSession),
      settle: null,
    );
    expectCompose(tester, inserted);
  });

  testWidgets('app background immediately flushes pending debounced draft to KvStore', (
    tester,
  ) async {
    final h = await pumpTabbedDraftPage(tester, debounceDuration: const Duration(seconds: 5));

    await enterCompose(tester, 'pending background save');
    expect(await h.kv.read(KvComposeDraftRepository.storageKey), isNull);

    tester.binding.handleAppLifecycleStateChanged(AppLifecycleState.paused);
    await tester.pump();
    expect(await h.repo.load(), const {'host-1:tab-1': 'pending background save'});
  });

  testWidgets(
    'dispose and restart restores draft with cursor at end for both pre-loaded and cold async load',
    (tester) async {
      final h = await pumpTabbedDraftPage(tester, debounceDuration: const Duration(seconds: 5));

      await enterCompose(tester, 'survives restart');
      await unmountPage(tester);
      expect(await h.repo.load(), const {'host-1:tab-1': 'survives restart'});

      // 1) Pre-loaded restart.
      final preloaded = await createDraftStore(kv: h.kv);
      await pumpDraftTerminal(
        tester,
        workspace: h.workspace,
        draftStore: preloaded.store,
        themeController: h.theme,
        settle: null,
      );
      expectCompose(tester, 'survives restart', cursorAtEnd: true);

      // 2) Cold async load restart.
      await unmountPage(tester);
      final loadGate = Completer<void>();
      final cold = await createDraftStore(kv: h.kv, loadGate: loadGate);
      await pumpDraftTerminal(
        tester,
        workspace: h.workspace,
        draftStore: cold.store,
        themeController: h.theme,
        settle: null,
      );
      expectCompose(tester, '');

      loadGate.complete();
      await tester.pump();
      await tester.pump();
      expectCompose(tester, 'survives restart', cursorAtEnd: true);
    },
  );

  testWidgets('AppShell disconnect and SecureRoomRepository clearIdentity wipe persisted drafts', (
    tester,
  ) async {
    final drafts = await createDraftStore();
    drafts.store.setDraft('workstation-a:tab-1', 'sensitive draft');
    await drafts.store.flush();
    expect(await drafts.repo.load(), isNotEmpty);

    final identity = const TestSshKeyService().generateEd25519(comment: 'test');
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
          RoomNode(name: 'workstation-a', platform: 'linux', status: NodeStatus.online),
        ],
      ),
    );
    final roomController = RoomController(roomRepo, roomClient);
    addTearDown(roomController.dispose);

    await mountAppShell(
      tester,
      roomController: roomController,
      workspaceController: createWorkspace(FakeTerminalRepository.noNetwork()),
      composeDraftStore: drafts.store,
      frames: 10,
    );
    expect(roomController.status, RoomStatus.ready);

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
  });

  group('compose image paste', () {
    late Uint8List tinyPng;

    setUpAll(() async {
      tinyPng = await _createTinyPng();
    });

    testWidgets('TerminalComposeInputBar has no extra upload button and forwards pasted images', (
      tester,
    ) async {
      Uint8List? receivedBytes;
      String? receivedMime;
      String? receivedUri;
      await pumpComposeBar(
        tester,
        onImageInserted: (bytes, mimeType, uri) {
          receivedBytes = bytes;
          receivedMime = mimeType;
          receivedUri = uri;
        },
      );

      expect(
        find.descendant(of: find.byType(TerminalComposeInputBar), matching: find.byType(IconButton)),
        findsNWidgets(2),
      );
      expect(find.byTooltip('Insert without Enter'), findsOneWidget);
      expect(find.byTooltip('Send'), findsOneWidget);

      final config = composeField(tester).contentInsertionConfiguration;
      expect(config, isNotNull);
      expect(config!.allowedMimeTypes, containsAll(['image/png', 'image/jpeg']));

      // Empty payload is ignored; valid image fires onImageInserted.
      config.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/empty.png',
          data: Uint8List(0),
        ),
      );
      expect(receivedBytes, isNull);

      config.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/pasted.png',
          data: tinyPng,
        ),
      );
      expect(receivedBytes, equals(tinyPng));
      expect(receivedMime, 'image/png');
      expect(receivedUri, 'content://clipboard/pasted.png');
    });

    testWidgets('pasting an image into TerminalPage compose bar opens markup, uploads PNG, and inserts path', (
      tester,
    ) async {
      final h = await pumpSftpComposePage(tester, hostName: 'h1');
      composeField(tester).contentInsertionConfiguration!.onContentInserted(
        KeyboardInsertedContent(
          mimeType: 'image/png',
          uri: 'content://clipboard/clip.png',
          data: tinyPng,
        ),
      );

      await pumpUntilFound(tester, find.byKey(const ValueKey('markup-canvas')));
      expect(find.text('Upload'), findsOneWidget);

      await tester.tap(find.byKey(const ValueKey('markup-confirm')));
      await pumpUntilFound(tester, find.byType(TerminalComposeInputBar));
      await tester.pump(const Duration(milliseconds: 350));

      expect(h.sftp.writtenFiles.keys, hasLength(1));
      expect(h.sftp.writtenFiles.keys.single, endsWith('/clip.png'));
      expect(
        composeController(tester).text,
        matches(RegExp(r'^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/clip\.png $')),
      );
      await tester.pump(const Duration(milliseconds: 300));
    });
  });

  group('compose large paste', () {
    group('isLargeComposePaste', () {
      test('checks character and line threshold boundaries for LF, CRLF, CR, and mixed', () {
        expect(isLargeComposePaste(''), isFalse);
        expect(isLargeComposePaste('a' * composeLargePasteCharThreshold), isFalse);
        expect(isLargeComposePaste('a' * (composeLargePasteCharThreshold + 1)), isTrue);

        String linesWith(String sep, int count) =>
            List<String>.generate(count, (i) => 'line$i').join(sep);
        for (final sep in const ['\n', '\r\n', '\r']) {
          expect(isLargeComposePaste(linesWith(sep, composeLargePasteLineThreshold - 1)), isFalse);
          expect(isLargeComposePaste(linesWith(sep, composeLargePasteLineThreshold)), isTrue);
        }
        const nineLinesMixed = 'a\r\nb\nc\rd\r\ne\nf\rg\r\nh\ni';
        expect(isLargeComposePaste(nineLinesMixed), isFalse);
        expect(isLargeComposePaste('$nineLinesMixed\rj'), isTrue);
      });
    });

    group('TerminalComposeInputBar', () {
      testWidgets('large single-line and multi-line pastes call onLargeTextPasted without mutating or auto-sending', (
        tester,
      ) async {
        final h = await pumpComposeBar(tester, focusField: true);

        final singleLine = 'x' * (composeLargePasteCharThreshold + 1);
        await updateEditing(tester, singleLine);
        expect(h.largePastes, [singleLine]);
        expect(h.controller.text, isEmpty);
        expect(h.sent, isEmpty);

        h.largePastes.clear();
        final multiLine = List<String>.generate(
          composeLargePasteLineThreshold,
          (i) => 'row $i',
        ).join('\n');
        await updateEditing(tester, multiLine);
        expect(h.largePastes, [multiLine]);
        expect(h.controller.text, isEmpty);
        expect(h.sent, isEmpty);
      });

      testWidgets('large paste into existing text or over selection passes only pasted substring and preserves text/selection', (
        tester,
      ) async {
        final h = await pumpComposeBar(tester, focusField: true);
        final payload = List<String>.generate(12, (i) => 'log-$i').join('\n');

        const initialText = 'explain  please';
        const initialSelection = TextSelection.collapsed(offset: 8);
        await updateEditing(tester, initialText, selection: initialSelection);
        expect(h.controller.text, initialText);

        await updateEditing(tester, 'explain $payload please', offset: 8 + payload.length);
        expect(h.largePastes, [payload]);
        expect(h.controller.text, initialText);
        expect(h.controller.selection, initialSelection);

        h.largePastes.clear();
        const selectionOverWord = TextSelection(baseOffset: 0, extentOffset: 7);
        await updateEditing(tester, initialText, selection: selectionOverWord);

        final bigSingleLine = 'Z' * 520;
        await updateEditing(tester, '$bigSingleLine  please', offset: bigSingleLine.length);
        expect(h.largePastes, [bigSingleLine]);
        expect(h.controller.text, initialText);
        expect(h.controller.selection, selectionOverWord);
      });

      testWidgets('small single-line and multi-line pastes stay editable and Send/Insert preserve newlines', (
        tester,
      ) async {
        final h = await pumpComposeBar(tester, focusField: true);

        const small = 'git status --short';
        await updateEditing(tester, small);
        expect(h.controller.text, small);
        expect(h.largePastes, isEmpty);
        expect(h.sent, isEmpty);

        const snippet = 'line one\nline two\nline three';
        await updateEditing(tester, snippet);
        expect(h.controller.text, snippet);
        expect(h.largePastes, isEmpty);
        expect(h.sent, isEmpty);

        await tester.tap(find.byTooltip('Send'));
        await tester.pump();
        expect(h.sent, [snippet]);
        expect(h.controller.text, isEmpty);

        await updateEditing(tester, snippet);
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();
        expect(h.inserted, [snippet]);
        expect(h.controller.text, isEmpty);
      });

      testWidgets('single newline insertion (Gboard Enter) still triggers onSend', (
        tester,
      ) async {
        final h = await pumpComposeBar(tester, focusField: true);

        await updateEditing(tester, 'ls -la');
        await updateEditing(tester, 'ls -la\n');
        expect(h.sent, ['ls -la']);
        expect(h.controller.text, isEmpty);
        expect(h.largePastes, isEmpty);

        await updateEditing(tester, 'first\nsecond');
        expect(h.sent, ['ls -la']);
        await updateEditing(tester, 'first\nsecond\r\n');
        expect(h.sent, ['ls -la', 'first\nsecond']);
        expect(h.controller.text, isEmpty);
      });

      testWidgets('collapsed-cursor large paste sharing leading chars with trailing text preserves exact indentation', (
        tester,
      ) async {
        final h = await pumpComposeBar(tester, focusField: true);
        h.controller.value = const TextEditingValue(
          text: 'review please',
          selection: TextSelection.collapsed(offset: 6),
        );
        await tester.pump();

        final indentedPaste = [
          for (var i = 1; i <= 10; i++) '  indented line $i',
        ].join('\n');
        await updateEditing(tester, 'review$indentedPaste please', offset: 6 + indentedPaste.length);

        expect(h.largePastes, [indentedPaste]);
        expect(h.controller.text, 'review please');
        expect(h.controller.selection, const TextSelection.collapsed(offset: 6));
      });
    });

    group('TerminalPage large-paste upload & multi-line bracketed paste', () {
      testWidgets('pasting large text uploads paste-*.txt with exact UTF-8 bytes and inserts quoted path', (
        tester,
      ) async {
        final h = await pumpSftpComposePage(tester, hostName: 'h1');
        await tester.tap(find.byType(TextField));
        await tester.pump();

        final largePayload = [
          for (var i = 1; i <= 12; i++) 'line $i: café — 日本語',
        ].join('\n');
        await updateEditing(tester, largePayload);

        await pumpUntilCondition(tester, () => h.sftp.writtenFiles.isNotEmpty);
        await tester.pump(const Duration(milliseconds: 350));

        expect(h.sftp.writtenFiles.keys, hasLength(1));
        final uploadedPath = h.sftp.writtenFiles.keys.single;
        expect(
          uploadedPath,
          matches(RegExp(r'^/home/u/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt$')),
        );
        expect(h.sftp.writtenFiles[uploadedPath], equals(utf8.encode(largePayload)));
        expect(
          composeController(tester).text,
          matches(RegExp(r'^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt $')),
        );
        expect(h.session.sent, isEmpty);
        await tester.pump(const Duration(milliseconds: 300));
      });

      testWidgets('existing compose text around cursor is preserved around inserted upload path', (
        tester,
      ) async {
        final h = await pumpSftpComposePage(tester, hostName: 'h2');
        await tester.tap(find.byType(TextField));
        await tester.pump();

        const initialText = 'review carefully';
        await updateEditing(tester, initialText, offset: 6);

        final largePayload = 'A' * 600;
        await updateEditing(tester, 'review$largePayload carefully', offset: 6 + largePayload.length);
        expectCompose(tester, initialText);

        await pumpUntilCondition(tester, () => h.sftp.writtenFiles.isNotEmpty);
        await tester.pump(const Duration(milliseconds: 350));

        expect(
          composeController(tester).text,
          matches(RegExp(r'^review ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt carefully$')),
        );
        await tester.pump(const Duration(milliseconds: 300));
      });

      testWidgets('small multi-line paste + Send and Insert use bracketed paste when mode 2004 is active', (
        tester,
      ) async {
        final h = await pumpSftpComposePage(tester, hostName: 'h3');
        h.controller.writeTerminal('\x1b[?2004h');
        await tester.pump();
        await tester.tap(find.byType(TextField));
        await tester.pump();

        const snippet = 'echo one\necho two\necho three';
        await updateEditing(tester, snippet);
        expect(h.session.sent, isEmpty);
        expectCompose(tester, snippet);

        await tester.tap(find.byTooltip('Send'));
        await pumpTransition(tester, duration: const Duration(milliseconds: 150));
        expect(sentStrings(h.session), ['\x1b[200~$snippet\x1b[201~', '\r']);

        h.session.sent.clear();
        await updateEditing(tester, snippet);
        await tester.tap(find.byTooltip('Insert without Enter'));
        await pumpTransition(tester, duration: const Duration(milliseconds: 150));
        expect(sentStrings(h.session), ['\x1b[200~$snippet\x1b[201~']);
      });
    });
  });

  group('compose send & scroll', () {
    void writeLines(TerminalSessionController session, int count, {String prefix = 'line'}) {
      for (var i = 0; i < count; i++) {
        session.writeTerminal('$prefix $i\r\n');
      }
    }

    void expectPinnedAtBottom(ScrollController sc, VtTerminalViewState vs) {
      expect(sc.offset, closeTo(sc.position.maxScrollExtent, 0.5));
      expect(vs.isStickingToBottom, isTrue);
    }

    Future<({
      FakeTerminalSession wireSession,
      ScrollController scrollController,
      VtTerminalViewState viewState,
      TerminalSessionController session,
    })> pumpComposeTerminal(WidgetTester tester) async {
      final wireSession = FakeTerminalSession();
      final harness = await pumpTerminalPage(
        tester,
        session: wireSession,
        hostName: 'agent-node',
        inputLineMode: true,
        theme: ThemeData(platform: TargetPlatform.iOS),
        viewportSize: const Size(390, 600),
      );
      writeLines(harness.controller, 140, prefix: 'history');
      await tester.pump();

      final sc = tester.widget<VtTerminalView>(find.byType(VtTerminalView)).scrollController!;
      final vs = tester.state<VtTerminalViewState>(find.byType(VtTerminalView));
      expect(sc.position.maxScrollExtent, greaterThan(0));
      expectPinnedAtBottom(sc, vs);
      return (wireSession: wireSession, scrollController: sc, viewState: vs, session: harness.controller);
    }

    testWidgets('compose Send and Insert without Enter snap viewport to bottom and re-arm follow-bottom', (
      tester,
    ) async {
      // 1) Send -> snaps immediately, sends text + delayed Enter, keeps following.
      final h1 = await pumpComposeTerminal(tester);
      final initialMax1 = h1.scrollController.position.maxScrollExtent;
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await pumpTransition(tester);
      expect(h1.scrollController.offset, lessThan(initialMax1 - 50));
      expect(h1.viewState.isStickingToBottom, isFalse);

      await enterCompose(tester, 'hello from compose');
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();
      expectPinnedAtBottom(h1.scrollController, h1.viewState);

      await tester.pump(const Duration(milliseconds: 150));
      expect(sentStrings(h1.wireSession), containsAll(['hello from compose', '\r']));
      writeLines(h1.session, 30, prefix: 'reply');
      await tester.pump();
      expectPinnedAtBottom(h1.scrollController, h1.viewState);

      // 2) Insert without Enter -> snaps immediately, sends text without Enter, keeps following.
      final h2 = await pumpComposeTerminal(tester);
      final initialMax2 = h2.scrollController.position.maxScrollExtent;
      await tester.drag(find.byType(TerminalSurface), const Offset(0, 200));
      await pumpTransition(tester);
      expect(h2.scrollController.offset, lessThan(initialMax2 - 50));
      expect(h2.viewState.isStickingToBottom, isFalse);

      await enterCompose(tester, 'partial command');
      await tester.tap(find.byTooltip('Insert without Enter'));
      await tester.pump();
      expectPinnedAtBottom(h2.scrollController, h2.viewState);

      final writes = sentStrings(h2.wireSession);
      expect(writes, contains('partial command'));
      expect(writes, isNot(contains('\r')));
      writeLines(h2.session, 30, prefix: 'echo');
      await tester.pump();
      expectPinnedAtBottom(h2.scrollController, h2.viewState);
    });

    testWidgets('compose Send cancels pending Enter on dispose and flushes pending Enter on rapid consecutive Sends', (
      tester,
    ) async {
      // 1) Rapid consecutive Sends flush pending Enter before the second line.
      final h1 = await pumpComposeTerminal(tester);
      await enterCompose(tester, 'first line');
      await tester.tap(find.byTooltip('Send'));
      await tester.pump(const Duration(milliseconds: 30));
      await enterCompose(tester, 'second line');
      await tester.tap(find.byTooltip('Send'));
      await tester.pump(const Duration(milliseconds: 150));
      expect(sentStrings(h1.wireSession), equals(['first line', '\r', 'second line', '\r']));

      // 2) Disposing TerminalPage before the 120 ms timer cancels delayed Enter.
      final h2 = await pumpComposeTerminal(tester);
      await enterCompose(tester, 'before dispose');
      await tester.tap(find.byTooltip('Send'));
      await tester.pump();
      await unmountPage(tester);
      await tester.pump(const Duration(milliseconds: 200));
      expect(sentStrings(h2.wireSession), contains('before dispose'));
      expect(sentStrings(h2.wireSession), isNot(contains('\r')));
    });
  });
}

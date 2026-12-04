import 'dart:async';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_repository.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_conversation_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_opening_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:flutter/foundation.dart';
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

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  /// A session that reports whatever harness the test sets, and can hold its
  /// state reply so the loading state can be observed.
  TerminalSessionController controllerFor(
    _HarnessSession session, {
    DefaultView defaultView = DefaultView.chat,
    Duration openingViewTimeout = const Duration(milliseconds: 400),
    Duration statePollInterval = const Duration(seconds: 3),
    Duration connectDelay = Duration.zero,
  }) {
    return TerminalSessionController(
      host: buildHost('open'),
      repository: _DelayedTerminalRepository(session, connectDelay),
      defaultView: defaultView,
      openingViewTimeout: openingViewTimeout,
      statePollInterval: statePollInterval,
    );
  }

  Future<ThemeController> loadedTheme(DefaultView defaultView) async {
    final controller = ThemeController(
      InMemoryThemePreferences(
        ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.catppuccin,
          defaultView: defaultView,
        ),
      ),
    );
    await controller.load();
    return controller;
  }

  Future<void> settle() =>
      Future<void>.delayed(const Duration(milliseconds: 20));

  group('default view', () {
    test('defaults to Chat and persists across a reload', () async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);
      final controller = ThemeController(repository);
      await controller.load();

      expect(controller.defaultView, DefaultView.chat);

      await controller.setDefaultView(DefaultView.terminal);

      final reloaded = ThemeController(repository);
      await reloaded.load();
      expect(reloaded.defaultView, DefaultView.terminal);
    });

    test('a session whose shell runs an agent opens in Chat', () async {
      final session = _HarnessSession()..harness = 'claude';
      final controller = controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();

      expect(controller.activeHarness, 'claude');
      expect(controller.isOpeningViewPending, isFalse);
      expect(controller.isChatView, isTrue);
    });

    test('a session whose focused tab runs an agent opens in Chat', () async {
      final session = _HarnessSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: '1', title: 'api', harness: 'codex', active: true),
          TerminalTab(id: '2', title: 'logs'),
        ];
      final controller = controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();

      expect(controller.isChatView, isTrue);
    });

    test('a session without a harness opens in the terminal', () async {
      final session = _HarnessSession();
      final controller = controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();

      expect(controller.isOpeningViewPending, isFalse);
      expect(controller.isChatView, isFalse);
    });

    test(
      'a muxer session without a harness opens in the terminal whatever the preference',
      () async {
        final session = _HarnessSession()
          ..muxer = 'zellij'
          ..tabs = const [TerminalTab(id: '1', title: 'zsh', active: true)];
        final controller = controllerFor(session);
        addTearDown(controller.dispose);

        await controller.connect();
        await settle();

        expect(controller.isChatView, isFalse);
      },
    );

    test('the Terminal preference opens in the terminal with an agent', () async {
      final session = _HarnessSession()..harness = 'claude';
      final controller = controllerFor(session, defaultView: DefaultView.terminal);
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();

      expect(controller.activeHarness, 'claude');
      expect(controller.isChatView, isFalse);
    });

    test('a manual switch after open is not overridden', () async {
      final session = _HarnessSession()..harness = 'claude';
      final controller = controllerFor(
        session,
        statePollInterval: const Duration(milliseconds: 20),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();
      expect(controller.isChatView, isTrue);

      // The user goes back to the terminal; later polls still report the agent.
      controller.closeChatView();
      expect(controller.isChatView, isFalse);

      await Future<void>.delayed(const Duration(milliseconds: 120));
      expect(controller.isChatView, isFalse);
    });

    test('the loading state ends on its timeout when no state arrives', () async {
      final session = _HarnessSession()..holdState = true;
      final controller = controllerFor(
        session,
        openingViewTimeout: const Duration(milliseconds: 30),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.isOpeningViewPending, isTrue);

      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(controller.isOpeningViewPending, isFalse);
      expect(controller.isChatView, isFalse);
    });

    test('a connect slower than the timeout still opens in Chat', () async {
      final session = _HarnessSession()..harness = 'pi';
      final controller = controllerFor(
        session,
        openingViewTimeout: const Duration(milliseconds: 30),
        connectDelay: const Duration(milliseconds: 80),
      );
      addTearDown(controller.dispose);

      final connecting = controller.connect();
      // The handshake outlasts the (previously pre-armed) timeout: the opening
      // view must stay undecided, because the timeout is now armed only once
      // the connect succeeds — an early fire would settle on the terminal with
      // no harness yet known.
      await Future<void>.delayed(const Duration(milliseconds: 60));
      expect(controller.isOpeningViewPending, isTrue);

      await connecting;
      await settle();
      expect(controller.activeHarness, 'pi');
      expect(controller.isOpeningViewPending, isFalse);
      expect(controller.isChatView, isTrue);
    });

    test('the Terminal preference settles on connect, not on the timeout', () async {
      final session = _HarnessSession()
        ..harness = 'claude'
        ..holdState = true;
      final controller = controllerFor(
        session,
        defaultView: DefaultView.terminal,
        openingViewTimeout: const Duration(seconds: 30),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      // No harness check is needed to open in Terminal, so the loading state
      // clears the moment the connect lands even though the held state never
      // arrives and the timeout is still far away.
      expect(controller.isOpeningViewPending, isFalse);
      expect(controller.isChatView, isFalse);
    });

    test('switching tabs follows manual view choice while recovering from shell fallback', () async {
      final session = _HarnessSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: 'shell', title: 'zsh', active: true),
          TerminalTab(id: 'agent1', title: 'claude', harness: 'claude'),
          TerminalTab(id: 'agent2', title: 'codex', harness: 'codex'),
        ];
      final controller = controllerFor(session);
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();
      expect(controller.isChatView, isFalse);

      // Switching to an agent tab opens Chat by default.
      await controller.selectTab('agent1');
      expect(controller.isChatView, isTrue);

      // Switching to the shell tab is an involuntary fallback to Terminal.
      await controller.selectTab('shell');
      expect(controller.isChatView, isFalse);

      // Returning to an agent tab restores Chat because the user never left it.
      await controller.selectTab('agent1');
      expect(controller.isChatView, isTrue);

      // Manually switching to Terminal sticks across subsequent tab switches.
      controller.closeChatView();
      expect(controller.isChatView, isFalse);
      await controller.selectTab('agent2');
      expect(controller.isChatView, isFalse);
      await controller.selectTab('shell');
      expect(controller.isChatView, isFalse);
      await controller.selectTab('agent1');
      expect(controller.isChatView, isFalse);

      // Manually opening Chat restores sticky Chat across shell fallbacks.
      controller.openChatView();
      expect(controller.isChatView, isTrue);
      await controller.selectTab('shell');
      expect(controller.isChatView, isFalse);
      await controller.selectTab('agent2');
      expect(controller.isChatView, isTrue);
    });

    test('switching from a shell tab to an agent tab stays in Terminal when default is Terminal', () async {
      final session = _HarnessSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: 'shell', title: 'zsh', active: true),
          TerminalTab(id: 'agent1', title: 'claude', harness: 'claude'),
          TerminalTab(id: 'agent2', title: 'codex', harness: 'codex'),
        ];
      final controller = controllerFor(
        session,
        defaultView: DefaultView.terminal,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      await settle();
      expect(controller.isChatView, isFalse);

      await controller.selectTab('agent1');
      expect(controller.isChatView, isFalse);

      // Once the user manually opens Chat, shell fallback recovers to Chat.
      controller.openChatView();
      expect(controller.isChatView, isTrue);
      await controller.selectTab('shell');
      expect(controller.isChatView, isFalse);
      await controller.selectTab('agent2');
      expect(controller.isChatView, isTrue);

      // Closing Chat returns to sticky Terminal.
      controller.closeChatView();
      expect(controller.isChatView, isFalse);
      await controller.selectTab('agent1');
      expect(controller.isChatView, isFalse);
    });
  });

  group('opening view in the terminal page', () {
    Future<TerminalWorkspaceController> pumpPage(
      WidgetTester tester,
      _HarnessSession session,
      ThemeController themeController, {
      Duration connectDelay = Duration.zero,
    }) async {
      tester.view.physicalSize = const Size(390 * 3, 844 * 3);
      tester.view.devicePixelRatio = 3.0;
      addTearDown(tester.view.reset);
      final workspace = TerminalWorkspaceController(
        _DelayedTerminalRepository(session, connectDelay),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('gate'));
      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
            uploadManifestRepository: InMemoryUploadManifest(),
          ),
        ),
      );
      await tester.pump();
      return workspace;
    }

    testWidgets('the loading state covers the surface until the state arrives', (
      tester,
    ) async {
      final session = _HarnessSession()
        ..harness = 'claude'
        ..holdState = true;
      final themeController = await loadedTheme(DefaultView.chat);
      await pumpPage(tester, session, themeController);
      await tester.pump(const Duration(milliseconds: 100));

      // Pending: a spinner over the palette's terminal surface, naming the
      // host — never a blank terminal.
      expect(find.byKey(terminalOpeningViewKey), findsOneWidget);
      expect(find.byType(CircularProgressIndicator), findsOneWidget);
      expect(find.text('Connecting…'), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(terminalOpeningViewKey),
          matching: find.text('Host gate'),
        ),
        findsOneWidget,
      );
      expect(find.byType(TerminalConversationView), findsNothing);

      // The first state lands: chat-first takes over.
      session.releaseState();
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.byKey(terminalOpeningViewKey), findsNothing);
      expect(find.byType(TerminalConversationView), findsOneWidget);
      expect(find.byType(TerminalSurface), findsOneWidget);
    });

    testWidgets('a chat-first session opens with no terminal flash', (
      tester,
    ) async {
      final session = _HarnessSession()..harness = 'claude';
      final themeController = await loadedTheme(DefaultView.chat);
      await pumpPage(tester, session, themeController);
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.byKey(terminalOpeningViewKey), findsNothing);
      expect(find.byType(TerminalConversationView), findsOneWidget);
    });

    testWidgets('the same session opens in the terminal under Terminal', (
      tester,
    ) async {
      final session = _HarnessSession()..harness = 'claude';
      final themeController = await loadedTheme(DefaultView.terminal);
      await pumpPage(tester, session, themeController);
      await tester.pump(const Duration(milliseconds: 100));

      expect(find.byKey(terminalOpeningViewKey), findsNothing);
      expect(find.byType(TerminalConversationView), findsNothing);
      expect(find.byType(TerminalSurface), findsOneWidget);
    });

    testWidgets('the loading state covers a slow connect with no flash', (
      tester,
    ) async {
      final session = _HarnessSession()..harness = 'pi';
      final themeController = await loadedTheme(DefaultView.chat);
      await pumpPage(
        tester,
        session,
        themeController,
        connectDelay: const Duration(milliseconds: 600),
      );
      await tester.pump(const Duration(milliseconds: 500));

      // The SSH handshake is still in flight and already past the old 400 ms
      // pre-connect window: the spinner covers the surface, never a blank
      // terminal.
      expect(find.byKey(terminalOpeningViewKey), findsOneWidget);
      expect(find.byType(TerminalConversationView), findsNothing);

      // Once the connect lands and the first state arrives, chat-first takes
      // over without ever flashing the terminal.
      await tester.pump(const Duration(milliseconds: 300));
      await tester.pump();
      expect(find.byKey(terminalOpeningViewKey), findsNothing);
      expect(find.byType(TerminalConversationView), findsOneWidget);
    });
  });
}

/// A repository that hands back [session] only after [delay], so a test can
/// make the SSH handshake outlast the opening-view timeout.
class _DelayedTerminalRepository implements SshTerminalRepository {
  _DelayedTerminalRepository(this.session, this.delay);

  final SshTerminalSession session;
  final Duration delay;

  @override
  Future<SshTerminalSession> connect(
    RoomTarget host, {
    required int columns,
    required int rows,
  }) async {
    if (delay > Duration.zero) {
      await Future<void>.delayed(delay);
    }
    return session;
  }
}

/// A connected session exposing [SshSessionAux] whose reported harness the test
/// controls, and whose state reply can be held back so the loading state is
/// observable.
class _HarnessSession implements SshTerminalSession, SshSessionAux {
  String _harness = '';
  String muxer = '';
  List<TerminalTab> tabs = const [];

  /// The harness the session reports: a single focused muxer tab, the muxer's
  /// per-tab signal (the agent layer is muxer-only).
  String get harness => _harness;

  set harness(String h) {
    _harness = h;
    muxer = h.isEmpty ? '' : 'herdr';
    tabs = h.isEmpty
        ? const []
        : [TerminalTab(id: 'w1:t1', title: 'agents', active: true, harness: h)];
  }

  /// Parks every `fetchState` until [releaseState], so the opening view stays
  /// undecided however long the test needs.
  bool holdState = false;
  final List<Completer<void>> _stateGates = [];
  final Completer<void> _done = Completer<void>();

  void releaseState() {
    for (final gate in _stateGates) {
      if (!gate.isCompleted) {
        gate.complete();
      }
    }
    _stateGates.clear();
  }

  @override
  Stream<List<int>> get stdout => const Stream.empty();

  @override
  Stream<List<int>> get stderr => const Stream.empty();

  @override
  Future<void> get done => _done.future;

  @override
  bool get isAlive => !_done.isCompleted;

  @override
  ValueListenable<TunnelRoute?>? get tunnelRoute => null;

  @override
  Future<void> send(List<int> data) async {}

  @override
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {}

  @override
  Future<void> close() async {
    if (!_done.isCompleted) {
      _done.complete();
    }
    releaseState();
  }

  @override
  Future<TermState?> fetchState() async {
    if (holdState) {
      final gate = Completer<void>();
      _stateGates.add(gate);
      await gate.future;
    }
    return TermState(
      cwd: '/home/u/project',
      muxer: muxer,
      tabs: tabs,
    );
  }

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async {
    if (action == TerminalTabAction.select && id != null) {
      tabs = [for (final t in tabs) t.copyWith(active: t.id == id)];
      return TermState(
        cwd: '/home/u/project',
        muxer: muxer,
        tabs: tabs,
      );
    }
    return null;
  }

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async => ConversationSnapshot(
    available: true,
    tabId: tabId ?? '',
    harness: harness,
    sessionId: 'session',
    model: 'model',
    status: const AgentStatus(state: AgentState.idle),
    cursor: '0',
    reset: true,
  );

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async => const ConversationSendResult.refused('unsupported');

  @override
  Future<ExecOutput> exec(String command, {Duration? timeout}) async =>
      const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();
}

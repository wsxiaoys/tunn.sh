import 'dart:convert';

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_files_panel.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
  Future<FakeTerminalSession> pumpInputLineTerminal(WidgetTester tester) async {
    final session = FakeTerminalSession();
    await pumpTerminalPage(
      tester,
      session: session,
      hostName: 'input-line',
      inputLineMode: true,
    );
    return session;
  }

  TextField composeField(WidgetTester tester) =>
      tester.widget<TextField>(find.byType(TextField));
  VtTerminalView vtView(WidgetTester tester) =>
      tester.widget<VtTerminalView>(find.byType(VtTerminalView));

  testWidgets('opens in Direct mode by default without the input field', (tester) async {
    final session = FakeTerminalSession();
    await pumpTerminalPage(tester, session: session, hostName: 'direct-mode');

    expect(find.byType(TextField), findsNothing);
    expect(find.byType(TerminalKeyboardBar), findsOneWidget);
    expect(vtView(tester).readOnly, isFalse);
    expect(session.sent, isEmpty);
  });

  testWidgets('Insert without Enter sends raw text; Send appends Enter', (tester) async {
    final session = await pumpInputLineTerminal(tester);
    final sendButton = find.widgetWithIcon(IconButton, Icons.send_rounded);
    final field = composeField(tester);
    expect(field.focusNode?.hasFocus ?? false, isFalse);

    void expectEmptySendDisabled() {
      expect(find.byTooltip('Send'), findsOneWidget);
      expect(find.byTooltip('Enter'), findsNothing);
      expect(tester.widget<IconButton>(sendButton).onPressed, isNull);
    }

    expectEmptySendDisabled();
    await tester.tap(find.byTooltip('Send'));
    await tester.pump();
    expect(session.sent, isEmpty);
    expect(field.focusNode?.hasFocus ?? false, isFalse);

    await tester.enterText(find.byType(TextField), 'git status');
    await tester.pump();
    expect(find.byTooltip('Send'), findsOneWidget);
    expect(find.byTooltip('Enter'), findsNothing);
    expect(tester.widget<IconButton>(sendButton).onPressed, isNotNull);

    await tester.tap(find.byTooltip('Insert without Enter'));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['git status']);
    expectEmptySendDisabled();

    await tester.enterText(find.byType(TextField), 'ls -la');
    await tester.pump();
    await tester.tap(find.byTooltip('Send'));
    await pumpTransition(tester, duration: const Duration(milliseconds: 200));
    expect(session.sent.map(String.fromCharCodes), ['git status', 'ls -la', '\r']);
    expectEmptySendDisabled();
  });

  testWidgets('submitting an empty compose field from the keyboard is a no-op', (tester) async {
    final session = await pumpInputLineTerminal(tester);
    await tester.tap(find.byType(TextField));
    await tester.pump();
    await tester.testTextInput.receiveAction(TextInputAction.send);
    await tester.pump();
    expect(session.sent, isEmpty);
  });

  testWidgets('keyboard bar Enter sends CR in compose mode without losing the draft', (tester) async {
    final session = await pumpInputLineTerminal(tester);
    await tester.enterText(find.byType(TextField), 'partial');
    await tester.pump();
    await tester.tap(find.byKey(keyboardBarEnterKey));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['\r']);
    expect(composeField(tester).controller?.text, 'partial');
  });

  testWidgets('header keyboard/input-line toggle switches modes, keeps draft, and schedules a single rebuild per tap', (
    tester,
  ) async {
    await pumpInputLineTerminal(tester);
    await tester.enterText(find.byType(TextField), 'draft text');
    await tester.pump();

    final prevRebuild = debugOnRebuildDirtyWidget;
    addTearDown(() => debugOnRebuildDirtyWidget = prevRebuild);
    var terminalPageRebuilds = 0;
    var scaffoldRebuilds = 0;
    debugOnRebuildDirtyWidget = (element, builtOnce) {
      if (element.widget is TerminalPage) terminalPageRebuilds += 1;
      if (element.widget is Scaffold) scaffoldRebuilds += 1;
      prevRebuild?.call(element, builtOnce);
    };

    await tester.tap(find.byTooltip('Hide input line'));
    await tester.pump();
    expect(terminalPageRebuilds, 0);
    expect(scaffoldRebuilds, 1);
    expect(find.byType(TextField), findsNothing);
    expect(find.byType(TerminalKeyboardBar), findsOneWidget);
    expect(vtView(tester).readOnly, isFalse);

    terminalPageRebuilds = 0;
    scaffoldRebuilds = 0;
    await tester.tap(find.byTooltip('Input line'));
    await tester.pump();
    expect(terminalPageRebuilds, 0);
    expect(scaffoldRebuilds, 1);
    expect(vtView(tester).readOnly, isTrue);
    expect(composeField(tester).controller?.text, 'draft text');
  });

  testWidgets('input-line toggle persists across TerminalPage recreation and app restart', (
    tester,
  ) async {
    final repository = ThemePreferencesRepository(MemoryKvStore());
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.immediate(FakeTerminalSession()),
    );
    addTearDown(workspace.dispose);
    workspace.open(buildHost('persist-input-line'));

    final (:themeController, workspace: _, controller: _) = await pumpTerminalPage(
      tester,
      workspace: workspace,
      themePreferences: repository,
    );
    expect(themeController.terminalInputLineMode, isFalse);
    expect(find.byType(TextField), findsNothing);

    await tester.tap(find.byTooltip('Input line'));
    await pumpTransition(tester);
    expect(find.byType(TextField), findsOneWidget);
    expect(themeController.terminalInputLineMode, isTrue);
    expect((await repository.load()).terminalInputLineMode, isTrue);

    // Unmount and recreate with a fresh ThemeController loaded from the same store.
    await pumpTerminalApp(tester, const SizedBox.shrink(), scaffold: false);
    final restarted = await pumpTerminalPage(
      tester,
      workspace: workspace,
      themePreferences: repository,
    );
    expect(restarted.themeController.terminalInputLineMode, isTrue);
    expect(find.byType(TextField), findsOneWidget);
    expect(vtView(tester).readOnly, isTrue);

    await tester.tap(find.byTooltip('Hide input line'));
    await pumpTransition(tester);
    expect(find.byType(TextField), findsNothing);
    expect(restarted.themeController.terminalInputLineMode, isFalse);
    expect((await repository.load()).terminalInputLineMode, isFalse);
  });

  testWidgets('header keeps Input line toggle while keyboard is up, and Hide keyboard / terminal tap dismiss focus', (
    tester,
  ) async {
    tester.view.viewInsets = const FakeViewPadding(bottom: 300);
    addTearDown(tester.view.resetViewInsets);
    await pumpInputLineTerminal(tester);

    expect(find.descendant(of: find.byType(TerminalHeader), matching: find.byIcon(Icons.keyboard_hide_rounded)), findsNothing);
    expect(find.descendant(of: find.byType(TerminalHeader), matching: find.byIcon(Icons.edit_note_rounded)), findsOneWidget);
    expect(find.descendant(of: find.byType(TerminalKeyboardBar), matching: find.byKey(keyboardBarDismissKey)), findsOneWidget);
    expect(find.descendant(of: find.byType(TerminalHeader), matching: find.byKey(keyboardBarDismissKey)), findsNothing);

    await tester.enterText(find.byType(TextField), 'hi');
    await tester.pump();
    final fieldNode = composeField(tester).focusNode!;
    expect(fieldNode.hasFocus, isTrue);

    await tester.tap(find.byTooltip('Hide keyboard'));
    await tester.pump();
    expect(fieldNode.hasFocus, isFalse);

    await tester.enterText(find.byType(TextField), 'there');
    await tester.pump();
    expect(fieldNode.hasFocus, isTrue);

    await tester.tap(find.byType(TerminalSurface));
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pump();
    expect(fieldNode.hasFocus, isFalse);

    // Header toggle still hides Input line while dismiss control stays on bar.
    await tester.tap(find.byTooltip('Hide input line'));
    await tester.pump();
    expect(find.byType(TextField), findsNothing);
    expect(find.byKey(keyboardBarDismissKey), findsOneWidget);
  });

  testWidgets('pinch zoom changes the terminal appearance font size', (tester) async {
    final (:themeController, workspace: _, controller: _) = await pumpTerminalPage(
      tester,
      hostName: 'zoom',
      settleDuration: Duration.zero,
    );
    final initialFontSize = themeController.terminalFontSize;
    final center = tester.getCenter(find.byType(TerminalSurface));
    final f1 = await tester.createGesture(pointer: 1);
    final f2 = await tester.createGesture(pointer: 2);

    await f1.down(center.translate(-40, 0));
    await f2.down(center.translate(40, 0));
    await tester.pump();
    await f1.moveTo(center.translate(-80, 0));
    await f2.moveTo(center.translate(80, 0));
    await tester.pump();
    await f1.up();
    await f2.up();
    await tester.pump(const Duration(milliseconds: 300));

    expect(themeController.terminalFontSize, greaterThan(initialFontSize));
  });

  testWidgets('armed Ctrl turns next typed char into a chord; unarmed char inserts normally', (
    tester,
  ) async {
    final session = await pumpInputLineTerminal(tester);

    await tester.enterText(find.byType(TextField), 'e');
    await tester.pump();
    expect(session.sent, isEmpty);
    expect(composeField(tester).controller?.text, 'e');

    await tester.enterText(find.byType(TextField), '');
    await tester.pump();
    await tester.tap(find.text('Ctrl'));
    await tester.pump();
    await tester.enterText(find.byType(TextField), 'c');
    await tester.pump();
    await tester.pump();

    expect(session.sent.map(String.fromCharCodes), ['\x03']);
    expect(composeField(tester).controller?.text, isEmpty);
  });

  testWidgets('mounts only the active session; a background session keeps its scrollback for re-attach', (
    tester,
  ) async {
    final workspace = TerminalWorkspaceController(FakeTerminalRepository.completing());
    addTearDown(workspace.dispose);
    final sessionA = workspace.open(buildHost('a'));
    final sessionB = workspace.open(buildHost('b'));
    await sessionA.connect();
    await sessionB.connect();
    sessionA.writeTerminal('scrollback-from-a\r\n');

    await pumpTerminalPage(tester, workspace: workspace, settleDuration: Duration.zero);

    expect(find.byType(TerminalSurface), findsOneWidget);
    expect(tester.widget<TerminalSurface>(find.byType(TerminalSurface)).session, same(sessionB));

    workspace.activate(sessionA);
    await tester.pump();
    expect(find.byType(TerminalSurface), findsOneWidget);
    final surface = tester.widget<TerminalSurface>(find.byType(TerminalSurface));
    expect(surface.session, same(sessionA));
    expect(surface.session.terminal, same(sessionA.terminal));
    expect(
      sessionA.viewport.update().viewportRows.map((r) => r.text).join('\n'),
      contains('scrollback-from-a'),
    );
  });

  test('terminal font size supports the wider zoom range', () async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    await themeController.setTerminalFontSize(terminalFontSizeMin - 1);
    expect(themeController.terminalFontSize, terminalFontSizeMin);
    await themeController.setTerminalFontSize(terminalFontSizeMax + 1);
    expect(themeController.terminalFontSize, terminalFontSizeMax);
  });

  group('terminal URL tap', () {
    Future<TerminalSessionController> pumpUrlTerminal(
      WidgetTester tester,
      String output,
      List<String> opened,
    ) async {
      final (:controller, workspace: _, themeController: _) = await pumpTerminalPage(
        tester,
        hostName: 'box',
        deps: TerminalPageDeps(
          onOpenBrowserUrl: (url, {initialCommentMode = false}) => opened.add(url),
        ),
      );
      controller.writeTerminal(output);
      await tester.pump();
      return controller;
    }

    Future<void> tapCell(WidgetTester tester, VtCellOffset cell) async {
      vtView(tester).onTapUp!(TapUpDetails(kind: PointerDeviceKind.touch), cell);
      await pumpTransition(tester);
    }

    testWidgets('tap on loopback URL opens confirmation sheet with rewritten URL and Open/Copy work', (
      tester,
    ) async {
      final opened = <String>[];
      final clipboard = <String>[];
      tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
        SystemChannels.platform,
        (call) async {
          if (call.method == 'Clipboard.setData') {
            clipboard.add((call.arguments as Map)['text'] as String);
          }
          return null;
        },
      );
      addTearDown(
        () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(SystemChannels.platform, null),
      );

      await pumpUrlTerminal(tester, 'VITE ready at http://localhost:5173\r\n', opened);
      await tapCell(tester, const VtCellOffset(20, 0));

      expect(find.ancestor(of: find.text('Open'), matching: find.byType(FilledButton)), findsOneWidget);
      expect(find.text('External'), findsNothing);
      expect(find.text('Copy'), findsOneWidget);
      expect(find.text('http://box.tunn:5173'), findsOneWidget);
      expect(find.text('Rewritten from http://localhost:5173'), findsOneWidget);
      expect(opened, isEmpty);

      await tester.tap(find.text('Copy'));
      await pumpTransition(tester);
      expect(clipboard, ['http://box.tunn:5173']);
      expect(find.text('URL copied'), findsOneWidget);
      expect(opened, isEmpty);

      await tapCell(tester, const VtCellOffset(20, 0));
      await tester.tap(find.text('Open'));
      await pumpTransition(tester);
      expect(opened, ['http://box.tunn:5173']);
    });

    testWidgets('public URL opens verbatim in system browser or in-app Browser', (tester) async {
      final opened = <String>[];
      final external = <String>[];
      debugExternalUrlHostApiOverride = FakeExternalUrlHostApi((url) async {
        external.add(url);
        return true;
      });
      addTearDown(() => debugExternalUrlHostApiOverride = null);
      await pumpUrlTerminal(tester, 'docs at https://example.com/guide\r\n', opened);

      await tapCell(tester, const VtCellOffset(12, 0));
      expect(find.text('https://example.com/guide'), findsOneWidget);
      expect(find.textContaining('Rewritten from'), findsNothing);
      expect(find.ancestor(of: find.text('Open'), matching: find.byType(FilledButton)), findsOneWidget);
      expect(find.ancestor(of: find.text('External'), matching: find.byType(OutlinedButton)), findsOneWidget);
      expect(find.text('Copy'), findsOneWidget);

      await tester.tap(find.text('External'));
      await pumpTransition(tester);
      expect(external, ['https://example.com/guide']);
      expect(opened, isEmpty);

      await tapCell(tester, const VtCellOffset(12, 0));
      await tester.tap(find.text('Open'));
      await pumpTransition(tester);
      expect(opened, ['https://example.com/guide']);
      expect(external, ['https://example.com/guide']);
    });

    testWidgets('tap away from URL or omitting onOpenBrowserUrl does not open sheet', (tester) async {
      final opened = <String>[];
      await pumpUrlTerminal(tester, 'VITE ready at http://localhost:5173\r\n', opened);
      await tapCell(tester, const VtCellOffset(0, 0));
      expect(find.text('Open'), findsNothing);
      expect(opened, isEmpty);

      final (:controller, workspace: _, themeController: _) = await pumpTerminalPage(tester, hostName: 'box');
      controller.writeTerminal('VITE ready at http://localhost:5173\r\n');
      await tester.pump();
      await tapCell(tester, const VtCellOffset(20, 0));
      expect(find.text('Open'), findsNothing);
      expect(find.text('Copy'), findsNothing);
    });
  });

  testWidgets('Files panel Insert path routes into compose box with smart spacing when Input line is active', (
    tester,
  ) async {
    final sftp = FakeSftpSession(
      home: '/home/u',
      tree: {'/home/u': [sftpFile('/home/u/my notes.md', 'my notes.md', size: null)]},
    );
    final session = ControllableAuxSession(sftpSession: sftp);
    await pumpTerminalPage(tester, session: session, hostName: 'files-compose', inputLineMode: true);

    await tester.enterText(find.byType(TextField), 'cat');
    await tester.pump();
    await tester.tap(find.byTooltip('Files'));
    await pumpTransition(tester);
    expect(find.byType(TerminalFilesPanel), findsOneWidget);
    expect(find.text('my notes.md'), findsOneWidget);

    await tester.tap(find.byTooltip('Insert path'));
    await pumpTransition(tester);
    expect(find.byType(TerminalFilesPanel), findsNothing);
    expect(session.sent, isEmpty);
    expect(composeField(tester).controller!.text, "cat '/home/u/my notes.md' ");
  });

  testWidgets(
    'transitioning a focused Direct-mode tab to blocked unfocuses terminal to show blocked keypad, and Show keyboard keeps focus across TermState polls',
    (tester) async {
      TermState paneState(String title, AgentStatus status) => TermState(
        muxer: 'herdr',
        tabs: [TerminalTab(id: 'pane-1', title: title, active: true, status: status)],
      );

      final session = ControllableAuxSession(
        state: paneState('agent', const AgentStatus(state: AgentState.working)),
      );
      final (:controller, workspace: _, themeController: _) = await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'blocked-direct',
      );

      final terminalFocusNode = vtView(tester).focusNode!;
      void syncKeyboardInsets() {
        tester.view.viewInsets = terminalFocusNode.hasFocus
            ? const FakeViewPadding(bottom: 300)
            : FakeViewPadding.zero;
      }
      terminalFocusNode.addListener(syncKeyboardInsets);
      addTearDown(() {
        terminalFocusNode.removeListener(syncKeyboardInsets);
        tester.view.resetViewInsets();
      });

      terminalFocusNode.requestFocus();
      await tester.pump();
      expect(terminalFocusNode.hasFocus, isTrue);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

      const blockedStatus = AgentStatus(
        state: AgentState.blocked,
        kind: AgentBlockedKind.permission,
        msg: 'Allow command?',
      );
      session.state = paneState('agent', blockedStatus);
      controller.refreshState();
      await pumpTransition(tester);
      expect(terminalFocusNode.hasFocus, isFalse);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
      await pumpTransition(tester);
      expect(terminalFocusNode.hasFocus, isTrue);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

      session.state = paneState('agent (still waiting)', blockedStatus);
      controller.refreshState();
      await pumpTransition(tester);
      expect(terminalFocusNode.hasFocus, isTrue);
    },
  );

  testWidgets('Direct mode opens soft keyboard on tap, sends typed bytes, and routes latched Ctrl/Alt chords', (
    tester,
  ) async {
    final session = FakeTerminalSession();
    await pumpTerminalPage(tester, session: session, hostName: 'direct-mode');
    expect(find.byType(TextField), findsNothing);

    FocusManager.instance.primaryFocus?.unfocus();
    await tester.pump();
    expect(tester.testTextInput.isVisible, isFalse);

    await tester.tap(find.byType(TerminalSurface));
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pump();
    expect(tester.testTextInput.isVisible, isTrue);

    tester.testTextInput.enterText('  ls');
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['ls']);

    await tester.tap(find.text('Ctrl'));
    await tester.pump();
    tester.testTextInput.enterText('  c');
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['ls', '\x03']);

    await tester.tap(find.text('Alt'));
    await tester.pump();
    tester.testTextInput.enterText(' ');
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['ls', '\x03', '\x1b\x7f']);

    await tester.tap(find.text('Alt'));
    await tester.pump();
    tester.testTextInput.enterText('  \n');
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['ls', '\x03', '\x1b\x7f', '\x1b\r']);
  });

  testWidgets('Compose mode does not open TextInput when tapping the terminal surface', (tester) async {
    await pumpInputLineTerminal(tester);
    expect(find.byType(TextField), findsOneWidget);
    expect(tester.testTextInput.isVisible, isFalse);

    await tester.tap(find.byType(TerminalSurface));
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pump();
    expect(tester.testTextInput.isVisible, isFalse);
  });

  testWidgets('keyboardInset compensates for bottom safe-area viewPadding when keyboard is up', (
    tester,
  ) async {
    addTearDown(tester.view.reset);
    for (final (paddingBottom, expectedInset) in const [(34.0, 266.0), (0.0, 300.0)]) {
      tester.view.devicePixelRatio = 1.0;
      tester.view.viewPadding = FakeViewPadding(bottom: paddingBottom);
      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      await pumpInputLineTerminal(tester);
      expect(vtView(tester).keyboardInset, expectedInset);
    }
  });

  group('TerminalBlockedKeypad default mode transitions', () {
    TermState twoTabBlockedState({
      required String activeId,
      bool tab2Blocked = true,
      bool tab1Blocked = false,
    }) => TermState(
      muxer: 'rex',
      tabs: [
        TerminalTab(
          id: 'tab-1',
          title: 'shell',
          active: activeId == 'tab-1',
          status: AgentStatus(
            state: tab1Blocked ? AgentState.blocked : AgentState.working,
            kind: tab1Blocked ? AgentBlockedKind.permission : null,
          ),
        ),
        TerminalTab(
          id: 'tab-2',
          title: 'claude',
          active: activeId == 'tab-2',
          status: AgentStatus(
            state: tab2Blocked ? AgentState.blocked : AgentState.working,
            kind: tab2Blocked ? AgentBlockedKind.permission : null,
          ),
        ),
      ],
    );

    Future<({ControllableAuxSession aux, TerminalWorkspaceController workspace})>
    pumpBlockedTerminalPage(
      WidgetTester tester, {
      required bool inputLineMode,
      TermState? initialState,
    }) async {
      addTearDown(installNoopWakelock());
      final aux = ControllableAuxSession(
        state: initialState ?? twoTabBlockedState(activeId: 'tab-2'),
      );
      final harness = await pumpTerminalPage(
        tester,
        session: aux,
        hostName: 'blocked-node',
        inputLineMode: inputLineMode,
        viewportSize: const Size(390, 844),
      );
      await pumpTransition(tester);
      return (aux: aux, workspace: harness.workspace);
    }

    testWidgets('Standard keys restores Compose bar only when Compose is enabled', (tester) async {
      // Compose enabled -> restores unfocused Compose bar.
      await pumpBlockedTerminalPage(tester, inputLineMode: true);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byType(TerminalComposeInputBar), findsNothing);

      await tester.tap(find.byKey(keyboardBarExitBlockedKey));
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);
      expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      expect(composeField(tester).focusNode?.hasFocus ?? false, isFalse);

      // Compose disabled -> keeps Compose bar hidden.
      await pumpBlockedTerminalPage(tester, inputLineMode: false);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byType(TerminalComposeInputBar), findsNothing);

      await tester.tap(find.byKey(keyboardBarExitBlockedKey));
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsNothing);
      expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
    });

    testWidgets('Compose enabled: Show keyboard opens and focuses Compose bar instead of raw terminal', (
      tester,
    ) async {
      await pumpBlockedTerminalPage(tester, inputLineMode: true);
      await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
      await pumpTransition(tester);

      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);
      expect(composeField(tester).focusNode?.hasFocus, isTrue);
      expect(vtView(tester).focusNode?.hasFocus ?? false, isFalse);
      expect(vtView(tester).readOnly, isTrue);
    });

    testWidgets('Compose disabled: Show keyboard focuses raw terminal and returns blocked keypad after soft keyboard dismisses', (
      tester,
    ) async {
      addTearDown(tester.view.resetViewInsets);
      await pumpBlockedTerminalPage(tester, inputLineMode: false);

      await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
      await pumpTransition(tester);
      expect(find.byType(TerminalComposeInputBar), findsNothing);
      expect(vtView(tester).focusNode?.hasFocus, isTrue);
      expect(vtView(tester).readOnly, isFalse);

      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

      tester.view.viewInsets = FakeViewPadding.zero;
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byType(TerminalComposeInputBar), findsNothing);
    });

    testWidgets('leaving blocked state or switching tabs resets restored Compose override so blocked keypad returns', (
      tester,
    ) async {
      final env = await pumpBlockedTerminalPage(
        tester,
        inputLineMode: true,
        initialState: twoTabBlockedState(activeId: 'tab-2', tab1Blocked: true),
      );
      final session = env.workspace.activeSession!;

      await tester.tap(find.byKey(keyboardBarExitBlockedKey));
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);

      await session.selectTab('tab-1');
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byType(TerminalComposeInputBar), findsNothing);

      await tester.tap(find.byKey(keyboardBarExitBlockedKey));
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);

      env.aux.state = twoTabBlockedState(activeId: 'tab-1');
      session.refreshState();
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
      expect(find.byType(TerminalComposeInputBar), findsOneWidget);

      env.aux.state = twoTabBlockedState(activeId: 'tab-1', tab1Blocked: true);
      session.refreshState();
      await pumpTransition(tester);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      expect(find.byType(TerminalComposeInputBar), findsNothing);
    });
  });

  group('narrow layout', () {
    Future<void> pumpTerminalChrome(WidgetTester tester, {double keyboardInset = 0}) async {
      tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
      if (keyboardInset > 0) {
        tester.view.viewInsets = FakeViewPadding(bottom: keyboardInset * 3);
      }
      addTearDown(tester.view.reset);

      final workspace = TerminalWorkspaceController(FakeTerminalRepository.noNetwork());
      addTearDown(workspace.dispose);
      final session = workspace.open(buildHost('narrow'));
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await pumpTerminalApp(
        tester,
        SafeArea(
          child: Column(
            children: [
              TerminalHeader(
                session: session,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
              ),
              const Expanded(child: SizedBox.expand()),
              TerminalKeyboardBar(
                controller: session,
                focusNode: focusNode,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                keyboardUp: keyboardInset > 0,
                onDismissKeyboard: () {},
                onOpenTabs: () {},
                rows: const [
                  TerminalKeyboardRow(
                    items: [
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.tab),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowLeft),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowDown),
                      TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowRight),
                    ],
                  ),
                ],
              ),
            ],
          ),
        ),
        viewportSize: const Size(390 * 3, 844 * 3),
        devicePixelRatio: 3.0,
      );
      await pumpTransition(tester);
    }

    testWidgets('terminal chrome fits an iPhone portrait and drawer reveals full arrow pad', (
      tester,
    ) async {
      await pumpTerminalChrome(tester);
      expect(tester.takeException(), isNull);
      for (final label in const ['Ctrl', 'Esc', 'Tab']) {
        expect(find.text(label), findsOneWidget);
      }
      expect(find.byKey(keyboardBarArrowsKey), findsNothing);
      expect(find.byIcon(Icons.keyboard_arrow_left_rounded), findsNothing);

      await tester.tap(find.byKey(keyboardBarToggleKey));
      await pumpTransition(tester);
      expect(tester.takeException(), isNull);
      final arrows = find.byKey(keyboardBarArrowsKey);
      expect(arrows, findsOneWidget);
      for (final icon in const [
        Icons.keyboard_arrow_up_rounded,
        Icons.keyboard_arrow_down_rounded,
        Icons.keyboard_arrow_left_rounded,
        Icons.keyboard_arrow_right_rounded,
      ]) {
        expect(find.descendant(of: arrows, matching: find.byIcon(icon)), findsOneWidget);
      }
    });

    testWidgets('keyboard bar keeps its controls with a soft-keyboard inset', (tester) async {
      await pumpTerminalChrome(tester, keyboardInset: 336);
      expect(tester.takeException(), isNull);
      for (final label in const ['Ctrl', 'Esc', 'Tab']) {
        expect(find.text(label), findsOneWidget);
      }
      final dismiss = find.byKey(keyboardBarDismissKey);
      expect(dismiss, findsOneWidget);
      expect(
        tester.getRect(dismiss).right,
        lessThanOrEqualTo(tester.getRect(find.byKey(keyboardBarToggleKey)).left),
      );
    });

    testWidgets('Input line page fits an iPhone portrait with the keyboard up', (tester) async {
      tester.view.padding = const FakeViewPadding(top: 47 * 3, bottom: 34 * 3);
      tester.view.viewInsets = const FakeViewPadding(bottom: 336 * 3);
      addTearDown(tester.view.reset);

      await pumpTerminalPage(
        tester,
        repository: FakeTerminalRepository.noNetwork(),
        host: buildHost('input-line-narrow'),
        inputLineMode: true,
        viewportSize: const Size(390 * 3, 844 * 3),
        devicePixelRatio: 3.0,
      );
      expect(tester.takeException(), isNull);
      expect(find.byType(TextField), findsOneWidget);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
    });
  });

  group('terminal contrast & surface interactions', () {
    test('OSC 10 / 11 color queries answer foreground/background and stay silent when unset', () {
      List<String> query(String seq, {bool setColors = true}) {
        final t = VtTerminal(cols: 80, rows: 24);
        if (setColors) {
          t
            ..colorForegroundDefault = const RgbColor(0xF6, 0xF6, 0xF6)
            ..colorBackgroundDefault = const RgbColor(0x16, 0x16, 0x16);
        }
        addTearDown(t.dispose);
        final out = <String>[];
        t.onWritePty = (bytes) => out.add(utf8.decode(bytes));
        t.write(Uint8List.fromList(utf8.encode(seq)));
        return out;
      }

      expect(query('\x1b]10;?\x07'), ['\x1b]10;rgb:f6f6/f6f6/f6f6\x07']);
      expect(query('\x1b]11;?\x1b\\'), ['\x1b]11;rgb:1616/1616/1616\x1b\\']);
      expect(query('\x1b]10;?\x07\x1b]11;?\x07', setColors: false), isEmpty);
    });

    Future<({FakeTerminalSession wire, TerminalSessionController controller, int Function() taps})>
    pumpReadOnlySurface(WidgetTester tester, String hostId) async {
      final wire = FakeTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost(hostId),
        repository: FakeTerminalRepository.immediate(wire),
      );
      addTearDown(controller.dispose);
      var taps = 0;
      await pumpTerminalApp(
        tester,
        TerminalSurface(
          session: controller,
          palette: AppPalette.tunn,
          brightness: Brightness.dark,
          fontFamily: 'monospace',
          fontSize: 13,
          onFontSizeChanged: (_) {},
          terminalMouseInput: true,
          focusNode: null,
          readOnly: true,
          onTapTerminal: () => taps++,
        ),
      );
      await tester.pump(const Duration(milliseconds: 300));
      return (wire: wire, controller: controller, taps: () => taps);
    }

    testWidgets('readOnly terminal reports mouse taps when tracking is on and falls through when off', (
      tester,
    ) async {
      final on = await pumpReadOnlySurface(tester, 'mouse-node');
      on.controller.writeTerminal('\x1b[?1000h\x1b[?1006h');
      await tester.pump();
      await tester.tap(find.byType(VtTerminalView));
      await pumpTransition(tester, duration: const Duration(milliseconds: 400));
      expect(on.wire.sent.map(utf8.decode).any((e) => e.startsWith('\x1b[<')), isTrue);
      expect(on.taps(), 1);

      final off = await pumpReadOnlySurface(tester, 'mouse-node-off');
      await tester.tap(find.byType(VtTerminalView));
      await pumpTransition(tester, duration: const Duration(milliseconds: 400));
      expect(off.wire.sent, isEmpty);
      expect(off.taps(), 1);
    });

    testWidgets('TerminalSurface orders TUI selection toolbar buttons as Copy, Select All, Comment', (
      tester,
    ) async {
      final controller = TerminalSessionController(
        host: buildHost('toolbar-order-node'),
        repository: FakeTerminalRepository.immediate(FakeTerminalSession()),
      );
      addTearDown(controller.dispose);
      String? commentedQuote;

      await pumpTerminalApp(
        tester,
        TerminalSurface(
          session: controller,
          palette: AppPalette.tunn,
          brightness: Brightness.dark,
          fontFamily: 'monospace',
          fontSize: 13,
          onFontSizeChanged: (_) {},
          terminalMouseInput: false,
          focusNode: null,
          onCommentSelection: (quote) => commentedQuote = quote,
        ),
        boxSize: const Size(640, 320),
      );
      await tester.pump(const Duration(milliseconds: 300));

      controller.writeTerminal('alpha bravo charlie\r\ndelta echo\r\n');
      await tester.pump();

      final vtState = tester.state<VtTerminalViewState>(find.byType(VtTerminalView));
      vtState.setSelection(const GridPoint.viewport(0, 0), const GridPoint.viewport(10, 0));
      await tester.pump(const Duration(milliseconds: 250));

      final items = tester
          .widget<AdaptiveTextSelectionToolbar>(find.byType(AdaptiveTextSelectionToolbar))
          .buttonItems!;
      expect(items.length, 3);
      expect(items[0].type, ContextMenuButtonType.copy);
      expect(items[1].type, ContextMenuButtonType.selectAll);
      expect(items[2].type, ContextMenuButtonType.custom);
      expect(items[2].label, 'Comment');

      await tester.tap(find.text('Comment'));
      await tester.pump();
      expect(commentedQuote, 'alpha bravo');
      expect(vtState.hasSelection, isFalse);
    });
  });
}

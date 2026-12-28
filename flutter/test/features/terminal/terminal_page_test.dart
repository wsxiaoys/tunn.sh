import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/core/theme/theme_preferences_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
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
  /// Pumps a [TerminalPage] in Input line mode with one connected session and
  /// returns the live [FakeTerminalSession] so tests can inspect what reached
  /// the wire.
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

  testWidgets('opens in Direct mode by default without the input field', (
    tester,
  ) async {
    final session = FakeTerminalSession();
    await pumpTerminalPage(tester, session: session, hostName: 'direct-mode');

    expect(find.byType(TextField), findsNothing);
    expect(find.byType(TerminalKeyboardBar), findsOneWidget);
    expect(
      tester.widget<VtTerminalView>(find.byType(VtTerminalView)).readOnly,
      isFalse,
    );
    expect(session.sent, isEmpty);
  });

  testWidgets(
    'compact phone always keeps the keyboard bar (Esc/Tab/Ctrl/Alt, [N], upload) when the iPad preference is OFF, and has no header toggle',
    (tester) async {
      final themeController = ThemeController(
        ThemePreferencesRepository(MemoryKvStore()),
      );
      await themeController.load();
      expect(themeController.terminalShowKeyboardBar, isFalse);
      final session = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [TerminalTab(id: 't-1', title: 'shell', active: true)],
        ),
      );

      await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'compact-keyboard-bar',
        themeController: themeController,
        inputLineMode: true,
        viewportSize: const Size(390, 844),
        connectSynchronously: true,
      );

      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(find.byType(TextField), findsOneWidget);
      expect(find.byTooltip('Hide input line'), findsOneWidget);
      expect(
        find.byKey(const Key('terminal_header_keyboard_bar_toggle')),
        findsNothing,
      );
      expect(find.byKey(const Key('terminalTabCountButton')), findsOneWidget);

      final barScrollable = find
          .descendant(
            of: find.byType(TerminalKeyboardBar),
            matching: find.byType(Scrollable),
          )
          .first;
      for (final key in [
        find.text('Esc'),
        find.byKey(keyboardBarTabKey),
        find.byIcon(Icons.image_rounded),
        find.text('Ctrl'),
        find.text('Alt'),
      ]) {
        await tester.scrollUntilVisible(key, 80, scrollable: barScrollable);
        expect(key, findsOneWidget);
      }
      expect(tester.takeException(), isNull);
    },
  );

  testWidgets('Insert without Enter sends raw text; Send appends Enter', (
    tester,
  ) async {
    final session = await pumpInputLineTerminal(tester);
    final sendButton = find.widgetWithIcon(IconButton, Icons.send_rounded);
    final field = tester.widget<TextField>(find.byType(TextField));
    expect(field.focusNode?.hasFocus ?? false, isFalse);

    // When empty, the right button stays Send (disabled) rather than Enter, and
    // tapping it is a no-op that does not pop the keyboard.
    expect(find.byTooltip('Send'), findsOneWidget);
    expect(find.byTooltip('Enter'), findsNothing);
    expect(tester.widget<IconButton>(sendButton).onPressed, isNull);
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
    expect(find.byTooltip('Send'), findsOneWidget);
    expect(find.byTooltip('Enter'), findsNothing);
    expect(tester.widget<IconButton>(sendButton).onPressed, isNull);

    await tester.enterText(find.byType(TextField), 'ls -la');
    await tester.pump();
    await tester.tap(find.byTooltip('Send'));
    await tester.pump();
    // Send delivers Enter as its own write a moment later.
    await tester.pump(const Duration(milliseconds: 200));
    expect(session.sent.map(String.fromCharCodes), [
      'git status',
      'ls -la',
      '\r',
    ]);
    expect(find.byTooltip('Send'), findsOneWidget);
    expect(find.byTooltip('Enter'), findsNothing);
    expect(tester.widget<IconButton>(sendButton).onPressed, isNull);
  });

  testWidgets(
    'submitting an empty compose field from the keyboard is a no-op',
    (tester) async {
      final session = await pumpInputLineTerminal(tester);

      await tester.tap(find.byType(TextField));
      await tester.pump();
      await tester.testTextInput.receiveAction(TextInputAction.send);
      await tester.pump();

      expect(session.sent, isEmpty);
    },
  );

  testWidgets(
    'keyboard bar Enter sends CR in compose mode without losing the draft',
    (tester) async {
      final session = await pumpInputLineTerminal(tester);

      await tester.enterText(find.byType(TextField), 'partial');
      await tester.pump();

      await tester.tap(find.byKey(keyboardBarEnterKey));
      await tester.pump();

      expect(session.sent.map(String.fromCharCodes), ['\r']);
      expect(
        tester.widget<TextField>(find.byType(TextField)).controller?.text,
        'partial',
      );
    },
  );

  testWidgets('header keyboard/input-line toggle switches modes and keeps the '
      'draft', (tester) async {
    await pumpInputLineTerminal(tester);

    await tester.enterText(find.byType(TextField), 'draft text');
    await tester.pump();

    // The keyboard is down and the input line is shown, so the button hides the
    // input line (it does not focus the terminal, so no keyboard comes up).
    await tester.tap(find.byTooltip('Hide input line'));
    await tester.pump();

    expect(find.byType(TextField), findsNothing);
    expect(find.byType(TerminalKeyboardBar), findsOneWidget);
    expect(
      tester.widget<VtTerminalView>(find.byType(VtTerminalView)).readOnly,
      isFalse,
    );

    // Now the input line is hidden, so the same button shows it again.
    await tester.tap(find.byTooltip('Input line'));
    await tester.pump();

    expect(
      tester.widget<VtTerminalView>(find.byType(VtTerminalView)).readOnly,
      isTrue,
    );
    expect(
      tester.widget<TextField>(find.byType(TextField)).controller?.text,
      'draft text',
    );
  });

  testWidgets(
    'header input-line toggle schedules a single TerminalPage rebuild per tap',
    (tester) async {
      await pumpInputLineTerminal(tester);

      final previousRebuildCallback = debugOnRebuildDirtyWidget;
      addTearDown(() => debugOnRebuildDirtyWidget = previousRebuildCallback);

      var terminalPageRebuilds = 0;
      var themeBuilderRebuilds = 0;
      debugOnRebuildDirtyWidget = (element, builtOnce) {
        if (element.widget is TerminalPage) {
          terminalPageRebuilds += 1;
        } else if (element.widget is Scaffold) {
          themeBuilderRebuilds += 1;
        }
        previousRebuildCallback?.call(element, builtOnce);
      };

      // Hide input line: themeController notifies once, TerminalPage state does
      // not also schedule a redundant setState rebuild.
      await tester.tap(find.byTooltip('Hide input line'));
      await tester.pump();
      expect(terminalPageRebuilds, 0);
      expect(themeBuilderRebuilds, 1);
      expect(find.byType(TextField), findsNothing);

      // Show input line again: again at most one rebuild.
      terminalPageRebuilds = 0;
      themeBuilderRebuilds = 0;
      await tester.tap(find.byTooltip('Input line'));
      await tester.pump();
      expect(terminalPageRebuilds, 0);
      expect(themeBuilderRebuilds, 1);
      expect(find.byType(TextField), findsOneWidget);
    },
  );

  testWidgets(
    'input-line toggle persists across TerminalPage recreation and app restart',
    (tester) async {
      final storage = MemoryKvStore();
      final repository = ThemePreferencesRepository(storage);
      final themeController = ThemeController(repository);
      await themeController.load();
      expect(themeController.terminalInputLineMode, isFalse);

      final session = FakeTerminalSession();
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(session),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('persist-input-line'));

      Future<void> pumpWithController(
        ThemeController controller, {
        required Key pageKey,
      }) async {
        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              key: pageKey,
              workspace: workspace,
              themeController: controller,
              sftpRepository: NoNetworkSftpRepository(),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 300));
      }

      await pumpWithController(
        themeController,
        pageKey: const ValueKey('page-1'),
      );
      expect(find.byType(TextField), findsNothing);

      // Turn ON Input line mode.
      await tester.tap(find.byTooltip('Input line'));
      await tester.pumpAndSettle();
      expect(find.byType(TextField), findsOneWidget);
      expect(themeController.terminalInputLineMode, isTrue);
      expect((await repository.load()).terminalInputLineMode, isTrue);

      // Recreate TerminalPage with a fresh ThemeController reloaded from the
      // same KvStore (simulating app restart) -> Input line stays ON.
      final restartedController = ThemeController(repository);
      await restartedController.load();
      expect(restartedController.terminalInputLineMode, isTrue);

      await pumpWithController(
        restartedController,
        pageKey: const ValueKey('page-2'),
      );
      expect(find.byType(TextField), findsOneWidget);
      expect(
        tester.widget<VtTerminalView>(find.byType(VtTerminalView)).readOnly,
        isTrue,
      );

      // Turn Input line back OFF -> persists false.
      await tester.tap(find.byTooltip('Hide input line'));
      await tester.pumpAndSettle();
      expect(find.byType(TextField), findsNothing);
      expect(restartedController.terminalInputLineMode, isFalse);
      expect((await repository.load()).terminalInputLineMode, isFalse);
    },
  );

  testWidgets(
    'the header keeps the Input line toggle while the keyboard is up',
    (tester) async {
      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      addTearDown(tester.view.resetViewInsets);

      await pumpInputLineTerminal(tester);

      // The header always renders the Input line glyph — never a keyboard-hide
      // one — even with the soft keyboard up.
      expect(
        find.descendant(
          of: find.byType(TerminalHeader),
          matching: find.byIcon(Icons.keyboard_hide_rounded),
        ),
        findsNothing,
      );
      expect(
        find.descendant(
          of: find.byType(TerminalHeader),
          matching: find.byIcon(Icons.edit_note_rounded),
        ),
        findsOneWidget,
      );

      // Tapping it toggles the Input line off (it does not merely dismiss the
      // keyboard), while the bar's own dismiss control is still present.
      await tester.tap(find.byTooltip('Hide input line'));
      await tester.pump();
      expect(find.byType(TextField), findsNothing);
      expect(find.byKey(keyboardBarDismissKey), findsOneWidget);
    },
  );

  testWidgets('Hide keyboard and tapping the terminal dismiss focus', (
    tester,
  ) async {
    tester.view.viewInsets = const FakeViewPadding(bottom: 300);
    addTearDown(tester.view.resetViewInsets);

    await pumpInputLineTerminal(tester);

    await tester.enterText(find.byType(TextField), 'hi');
    await tester.pump();
    final fieldNode = tester
        .widget<TextField>(find.byType(TextField))
        .focusNode!;
    expect(fieldNode.hasFocus, isTrue);

    expect(find.byTooltip('Hide keyboard'), findsOneWidget);
    // The dismiss control lives in the bottom key bar, not the header.
    expect(
      find.descendant(
        of: find.byType(TerminalKeyboardBar),
        matching: find.byKey(keyboardBarDismissKey),
      ),
      findsOneWidget,
    );
    expect(
      find.descendant(
        of: find.byType(TerminalHeader),
        matching: find.byKey(keyboardBarDismissKey),
      ),
      findsNothing,
    );
    await tester.tap(find.byTooltip('Hide keyboard'));
    await tester.pump();
    expect(fieldNode.hasFocus, isFalse);

    await tester.enterText(find.byType(TextField), 'there');
    await tester.pump();
    expect(fieldNode.hasFocus, isTrue);

    await tester.tap(find.byType(TerminalSurface));
    // Let the terminal's tap-recognition timer elapse so onTapUp fires.
    await tester.pump(const Duration(milliseconds: 400));
    await tester.pump();
    expect(fieldNode.hasFocus, isFalse);
  });

  testWidgets('pinch zoom changes the terminal appearance font size', (
    tester,
  ) async {
    final (
      :themeController,
      workspace: _,
      controller: _,
    ) = await pumpTerminalPage(
      tester,
      hostName: 'zoom',
      settleDuration: Duration.zero,
    );

    final initialFontSize = themeController.terminalFontSize;
    final terminalCenter = tester.getCenter(find.byType(TerminalSurface));
    final firstFinger = await tester.createGesture(pointer: 1);
    final secondFinger = await tester.createGesture(pointer: 2);

    await firstFinger.down(terminalCenter.translate(-40, 0));
    await secondFinger.down(terminalCenter.translate(40, 0));
    await tester.pump();
    await firstFinger.moveTo(terminalCenter.translate(-80, 0));
    await secondFinger.moveTo(terminalCenter.translate(80, 0));
    await tester.pump();
    await firstFinger.up();
    await secondFinger.up();
    await tester.pump(const Duration(milliseconds: 300));

    expect(themeController.terminalFontSize, greaterThan(initialFontSize));
  });

  testWidgets('armed Ctrl turns the next typed character into a chord', (
    tester,
  ) async {
    final session = await pumpInputLineTerminal(tester);

    await tester.tap(find.text('Ctrl'));
    await tester.pump();

    await tester.enterText(find.byType(TextField), 'c');
    await tester.pump();
    await tester.pump();

    // Ctrl+c, not a literal 'c', and the latch is consumed.
    expect(session.sent.map(String.fromCharCodes), ['\x03']);
    expect(
      tester.widget<TextField>(find.byType(TextField)).controller?.text,
      isEmpty,
    );
  });

  testWidgets('a typed character inserts normally when no modifier is armed', (
    tester,
  ) async {
    final session = await pumpInputLineTerminal(tester);

    await tester.enterText(find.byType(TextField), 'e');
    await tester.pump();

    expect(session.sent, isEmpty);
    expect(
      tester.widget<TextField>(find.byType(TextField)).controller?.text,
      'e',
    );
  });

  testWidgets('mounts only the active session; a background session keeps its '
      'scrollback for re-attach', (tester) async {
    final themeController = ThemeController(InMemoryThemePreferences());
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      FakeTerminalRepository.completing(),
    );
    addTearDown(workspace.dispose);
    final sessionA = workspace.open(buildHost('a'));
    final sessionB = workspace.open(buildHost('b'));
    // Both connected so re-mounting never reconnects (a connect clears the
    // buffer); A is left in the background with scrollback, B is active.
    await sessionA.connect();
    await sessionB.connect();
    sessionA.writeTerminal('scrollback-from-a\r\n');

    await tester.pumpWidget(
      MaterialApp(
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
        ),
      ),
    );
    await tester.pump();

    // Only one surface is mounted, bound to the active session.
    expect(find.byType(TerminalSurface), findsOneWidget);
    expect(
      tester.widget<TerminalSurface>(find.byType(TerminalSurface)).session,
      same(sessionB),
    );

    // Re-attaching to A mounts it fresh and repaints from A's persistent VT
    // buffer (the Terminal lives on the session, not the surface).
    workspace.activate(sessionA);
    await tester.pump();

    expect(find.byType(TerminalSurface), findsOneWidget);
    final surface = tester.widget<TerminalSurface>(
      find.byType(TerminalSurface),
    );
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
    /// Pumps a [TerminalPage] for a node named `box`, writes [output] to the
    /// session's terminal, and records every URL handed to `onOpenBrowserUrl`.
    Future<TerminalSessionController> pumpUrlTerminal(
      WidgetTester tester,
      String output,
      List<String> opened,
    ) async {
      final (
        :controller,
        workspace: _,
        themeController: _,
      ) = await pumpTerminalPage(
        tester,
        hostName: 'box',
        deps: TerminalPageDeps(
          onOpenBrowserUrl: (url, {initialCommentMode = false}) =>
              opened.add(url),
        ),
      );
      controller.writeTerminal(output);
      await tester.pump();
      return controller;
    }

    /// Drives the terminal's own tap handler at [cell], which normally comes
    /// from a real tap's pixel position.
    Future<void> tapCell(WidgetTester tester, VtCellOffset cell) async {
      final view = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      view.onTapUp!(TapUpDetails(kind: PointerDeviceKind.touch), cell);
      await tester.pumpAndSettle();
    }

    testWidgets(
      'a tap on a printed URL opens the confirmation sheet with the rewritten '
      'URL and Open hands it to the shell',
      (tester) async {
        final opened = <String>[];
        await pumpUrlTerminal(
          tester,
          'VITE ready at http://localhost:5173\r\n',
          opened,
        );

        await tapCell(tester, const VtCellOffset(20, 0));

        expect(find.text('Open'), findsOneWidget);
        expect(
          find.ancestor(
            of: find.text('Open'),
            matching: find.byType(FilledButton),
          ),
          findsOneWidget,
        );
        expect(find.text('External'), findsNothing);
        expect(find.text('Copy'), findsOneWidget);
        expect(find.text('http://box.tunn:5173'), findsOneWidget);
        expect(
          find.text('Rewritten from http://localhost:5173'),
          findsOneWidget,
        );
        expect(opened, isEmpty);

        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();

        expect(opened, ['http://box.tunn:5173']);
      },
    );

    testWidgets('Copy puts the rewritten URL on the clipboard', (tester) async {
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
        () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          SystemChannels.platform,
          null,
        ),
      );

      await pumpUrlTerminal(
        tester,
        'VITE ready at http://localhost:5173\r\n',
        opened,
      );
      await tapCell(tester, const VtCellOffset(20, 0));

      await tester.tap(find.text('Copy'));
      await tester.pumpAndSettle();

      expect(clipboard, ['http://box.tunn:5173']);
      expect(find.text('URL copied'), findsOneWidget);
      expect(opened, isEmpty);
    });

    testWidgets(
      'a public URL opens verbatim in either the system browser or the in-app Browser',
      (tester) async {
        final opened = <String>[];
        final external = <String>[];
        debugExternalUrlHostApiOverride = FakeExternalUrlHostApi((url) async {
          external.add(url);
          return true;
        });
        addTearDown(() => debugExternalUrlHostApiOverride = null);
        await pumpUrlTerminal(
          tester,
          'docs at https://example.com/guide\r\n',
          opened,
        );

        await tapCell(tester, const VtCellOffset(12, 0));

        expect(find.text('https://example.com/guide'), findsOneWidget);
        expect(find.textContaining('Rewritten from'), findsNothing);
        expect(find.text('Open'), findsOneWidget);
        expect(
          find.ancestor(
            of: find.text('Open'),
            matching: find.byType(FilledButton),
          ),
          findsOneWidget,
        );
        expect(find.text('External'), findsOneWidget);
        expect(
          find.ancestor(
            of: find.text('External'),
            matching: find.byType(OutlinedButton),
          ),
          findsOneWidget,
        );
        expect(find.text('Copy'), findsOneWidget);

        await tester.tap(find.text('External'));
        await tester.pumpAndSettle();

        expect(external, ['https://example.com/guide']);
        expect(opened, isEmpty);

        await tapCell(tester, const VtCellOffset(12, 0));

        expect(find.text('https://example.com/guide'), findsOneWidget);
        expect(find.text('Open'), findsOneWidget);
        expect(find.text('External'), findsOneWidget);
        expect(find.text('Copy'), findsOneWidget);

        await tester.tap(find.text('Open'));
        await tester.pumpAndSettle();

        expect(opened, ['https://example.com/guide']);
        expect(external, ['https://example.com/guide']);
      },
    );

    testWidgets('a tap away from a URL does not open the sheet', (
      tester,
    ) async {
      final opened = <String>[];
      await pumpUrlTerminal(
        tester,
        'VITE ready at http://localhost:5173\r\n',
        opened,
      );

      await tapCell(tester, const VtCellOffset(0, 0));

      expect(find.text('Open'), findsNothing);
      expect(opened, isEmpty);
    });

    testWidgets('omitting onOpenBrowserUrl disables tapping a printed URL', (
      tester,
    ) async {
      final (:controller, workspace: _, themeController: _) =
          await pumpTerminalPage(tester, hostName: 'box');
      controller.writeTerminal('VITE ready at http://localhost:5173\r\n');
      await tester.pump();

      // Tap directly on the printed URL; with onOpenBrowserUrl omitted (null),
      // no action sheet opens.
      await tapCell(tester, const VtCellOffset(20, 0));

      expect(find.text('Open'), findsNothing);
      expect(find.text('Copy'), findsNothing);
    });
  });

  testWidgets(
    'Files panel Insert path routes into compose box with smart spacing when Input line is active',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final sftp = FakeSftpSession(
        home: '/home/u',
        tree: {
          '/home/u': [
            const SftpEntry(
              name: 'my notes.md',
              path: '/home/u/my notes.md',
              kind: SftpEntryKind.file,
            ),
          ],
        },
      );
      final session = ControllableAuxSession(sftpSession: sftp);
      await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'files-compose',
        inputLineMode: true,
      );

      await tester.enterText(find.byType(TextField), 'cat');
      await tester.pump();

      await tester.tap(find.byTooltip('Files'));
      await tester.pumpAndSettle();
      expect(find.byType(TerminalFilesPanel), findsOneWidget);
      expect(find.text('my notes.md'), findsOneWidget);

      await tester.tap(find.byTooltip('Insert path'));
      await tester.pumpAndSettle();

      expect(find.byType(TerminalFilesPanel), findsNothing);
      expect(session.sent, isEmpty);
      final field = tester.widget<TextField>(find.byType(TextField));
      expect(field.controller!.text, "cat '/home/u/my notes.md' ");
    },
  );

  testWidgets(
    'transitioning a focused Direct-mode tab to blocked unfocuses the terminal to show the blocked keypad, and Show keyboard keeps focus across TermState polls',
    (tester) async {
      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      final session = ControllableAuxSession(
        state: const TermState(
          muxer: 'herdr',
          tabs: [
            TerminalTab(
              id: 'pane-1',
              title: 'agent',
              active: true,
              status: AgentStatus(state: AgentState.working),
            ),
          ],
        ),
      );
      final (
        :controller,
        workspace: _,
        themeController: _,
      ) = await pumpTerminalPage(
        tester,
        session: session,
        hostName: 'blocked-direct',
      );

      // Direct mode is the default; focus the terminal (simulating soft keyboard).
      final terminalFocusNode = tester
          .widget<VtTerminalView>(find.byType(VtTerminalView))
          .focusNode!;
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

      // Transition the active tab from working -> blocked.
      session.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 'pane-1',
            title: 'agent',
            active: true,
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Allow command?',
            ),
          ),
        ],
      );
      controller.refreshState();
      await tester.pumpAndSettle();

      expect(terminalFocusNode.hasFocus, isFalse);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

      // User explicitly taps "Show keyboard" while blocked -> regains focus.
      await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
      await tester.pumpAndSettle();
      expect(terminalFocusNode.hasFocus, isTrue);
      expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

      // Subsequent TermState poll while still blocked must NOT dismiss focus.
      session.state = const TermState(
        muxer: 'herdr',
        tabs: [
          TerminalTab(
            id: 'pane-1',
            title: 'agent (still waiting)',
            active: true,
            status: AgentStatus(
              state: AgentState.blocked,
              kind: AgentBlockedKind.permission,
              msg: 'Allow command?',
            ),
          ),
        ],
      );
      controller.refreshState();
      await tester.pumpAndSettle();

      expect(terminalFocusNode.hasFocus, isTrue);
    },
  );

  testWidgets(
    'Direct mode opens soft keyboard on tap, sends typed bytes, and routes latched Ctrl chords',
    (tester) async {
      final session = FakeTerminalSession();
      await pumpTerminalPage(tester, session: session, hostName: 'direct-mode');
      expect(find.byType(TextField), findsNothing);

      // Dismiss focus so the keyboard is closed, then tap the terminal surface
      // to verify tapping opens the soft keyboard.
      FocusManager.instance.primaryFocus?.unfocus();
      await tester.pump();
      expect(tester.testTextInput.isVisible, isFalse);

      await tester.tap(find.byType(TerminalSurface));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();
      expect(tester.testTextInput.isVisible, isTrue);

      // Type via the soft keyboard (deleteDetection seeds '  ').
      tester.testTextInput.enterText('  ls');
      await tester.pump();
      expect(session.sent.map(String.fromCharCodes), ['ls']);

      // Latch Ctrl on the keyboard bar, then type 'c' via soft keyboard -> Ctrl+C (0x03).
      await tester.tap(find.text('Ctrl'));
      await tester.pump();
      tester.testTextInput.enterText('  c');
      await tester.pump();
      expect(session.sent.map(String.fromCharCodes), ['ls', '\x03']);

      // Latch Alt on the keyboard bar, then press soft-keyboard Backspace -> Alt+Backspace (\x1b\x7f).
      await tester.tap(find.text('Alt'));
      await tester.pump();
      tester.testTextInput.enterText(' ');
      await tester.pump();
      expect(session.sent.map(String.fromCharCodes), [
        'ls',
        '\x03',
        '\x1b\x7f',
      ]);

      // Latch Alt again, then send soft-keyboard Enter (newline) -> Alt+Enter (\x1b\r).
      await tester.tap(find.text('Alt'));
      await tester.pump();
      tester.testTextInput.enterText('  \n');
      await tester.pump();
      expect(session.sent.map(String.fromCharCodes), [
        'ls',
        '\x03',
        '\x1b\x7f',
        '\x1b\r',
      ]);
    },
  );

  testWidgets(
    'Compose mode does not open TextInput when tapping the terminal surface',
    (tester) async {
      await pumpInputLineTerminal(tester);

      expect(find.byType(TextField), findsOneWidget);
      expect(tester.testTextInput.isVisible, isFalse);

      await tester.tap(find.byType(TerminalSurface));
      await tester.pump(const Duration(milliseconds: 400));
      await tester.pump();

      expect(tester.testTextInput.isVisible, isFalse);
    },
  );

  testWidgets(
    'keyboardInset compensates for bottom safe-area viewPadding when keyboard is up',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.viewPadding = const FakeViewPadding(bottom: 34);
      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      addTearDown(tester.view.resetDevicePixelRatio);
      addTearDown(tester.view.resetViewPadding);
      addTearDown(tester.view.resetViewInsets);

      await pumpInputLineTerminal(tester);

      final vt = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vt.keyboardInset, 266.0);
    },
  );

  testWidgets(
    'keyboardInset passes full viewInsets when bottom safe-area viewPadding is 0',
    (tester) async {
      tester.view.devicePixelRatio = 1.0;
      tester.view.viewPadding = const FakeViewPadding(bottom: 0);
      tester.view.viewInsets = const FakeViewPadding(bottom: 300);
      addTearDown(tester.view.resetDevicePixelRatio);
      addTearDown(tester.view.resetViewPadding);
      addTearDown(tester.view.resetViewInsets);

      await pumpInputLineTerminal(tester);

      final vt = tester.widget<VtTerminalView>(find.byType(VtTerminalView));
      expect(vt.keyboardInset, 300.0);
    },
  );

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

    Future<
      ({ControllableAuxSession aux, TerminalWorkspaceController workspace})
    >
    pumpBlockedTerminalPage(
      WidgetTester tester, {
      required bool inputLineMode,
      TermState? initialState,
    }) async {
      addTearDown(installNoopWakelock());
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);

      final themeController = ThemeController(InMemoryThemePreferences());
      await themeController.load();
      await themeController.setTerminalInputLineMode(inputLineMode);

      final aux = ControllableAuxSession(
        state: initialState ?? twoTabBlockedState(activeId: 'tab-2'),
      );
      final workspace = TerminalWorkspaceController(
        FakeTerminalRepository.immediate(aux),
      );
      addTearDown(workspace.dispose);
      workspace.open(buildHost('blocked-node'));

      await tester.pumpWidget(
        MaterialApp(
          home: TerminalPage(
            workspace: workspace,
            themeController: themeController,
            sftpRepository: NoNetworkSftpRepository(),
          ),
        ),
      );
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 300));
      await tester.pumpAndSettle();
      return (aux: aux, workspace: workspace);
    }

    testWidgets(
      'Compose enabled: tapping Standard keys hides blocked keypad and restores Compose bar',
      (tester) async {
        await pumpBlockedTerminalPage(tester, inputLineMode: true);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
        final field = tester.widget<TextField>(find.byType(TextField));
        expect(field.focusNode?.hasFocus ?? false, isFalse);
      },
    );

    testWidgets(
      'Compose disabled: tapping Standard keys hides blocked keypad and keeps Compose bar hidden',
      (tester) async {
        await pumpBlockedTerminalPage(tester, inputLineMode: false);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      },
    );

    testWidgets(
      'Compose enabled: tapping Show keyboard opens Compose bar and focuses it instead of raw terminal',
      (tester) async {
        await pumpBlockedTerminalPage(tester, inputLineMode: true);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);

        final composeField = tester.widget<TextField>(find.byType(TextField));
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(composeField.focusNode?.hasFocus, isTrue);
        expect(vtView.focusNode?.hasFocus ?? false, isFalse);
        expect(vtView.readOnly, isTrue);
      },
    );

    testWidgets(
      'Compose disabled: tapping Show keyboard focuses raw terminal and returns blocked keypad after soft keyboard dismisses',
      (tester) async {
        await pumpBlockedTerminalPage(tester, inputLineMode: false);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
        await tester.pumpAndSettle();

        expect(find.byType(TerminalComposeInputBar), findsNothing);
        final vtView = tester.widget<VtTerminalView>(
          find.byType(VtTerminalView),
        );
        expect(vtView.focusNode?.hasFocus, isTrue);
        expect(vtView.readOnly, isFalse);

        // Soft keyboard rises -> blocked keypad hides while typing.
        tester.view.viewInsets = const FakeViewPadding(bottom: 300);
        addTearDown(tester.view.resetViewInsets);
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

        // Soft keyboard dismisses while still blocked -> blocked keypad returns.
        tester.view.viewInsets = FakeViewPadding.zero;
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);
      },
    );

    testWidgets(
      'leaving blocked state or switching tabs resets restored Compose override so blocked keypad returns',
      (tester) async {
        final env = await pumpBlockedTerminalPage(
          tester,
          inputLineMode: true,
          initialState: twoTabBlockedState(
            activeId: 'tab-2',
            tab1Blocked: true,
          ),
        );
        final session = env.workspace.activeSession!;

        // 1. Dismiss blocked keypad on tab-2 -> Compose bar is restored.
        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);

        // 2. Switch to another blocked tab (tab-1) -> override resets and
        // blocked keypad shows again.
        await session.selectTab('tab-1');
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);

        // 3. Dismiss blocked keypad on tab-1 -> Compose bar is restored.
        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);

        // 4. Tab-1 unblocks -> Compose bar stays visible; then tab-1 blocks
        // again -> override was cleared so blocked keypad returns.
        env.aux.state = twoTabBlockedState(activeId: 'tab-1');
        session.refreshState();
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TerminalComposeInputBar), findsOneWidget);

        env.aux.state = twoTabBlockedState(
          activeId: 'tab-1',
          tab1Blocked: true,
        );
        session.refreshState();
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TerminalComposeInputBar), findsNothing);
      },
    );
  });
}

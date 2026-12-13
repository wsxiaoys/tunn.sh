import 'dart:convert';

import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_compose_input_bar.dart';
import '../../support/core_doubles.dart';
import '../../support/room_doubles.dart';
import '../../support/sftp_doubles.dart';
import '../../support/terminal_doubles.dart';

Future<void> _pumpUntilCondition(
  WidgetTester tester,
  bool Function() predicate, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (DateTime.now().isBefore(deadline)) {
    await tester.pump();
    if (predicate()) {
      return;
    }
    await tester.runAsync(
      () => Future<void>.delayed(const Duration(milliseconds: 10)),
    );
  }
  expect(predicate(), isTrue);
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('isLargeComposePaste', () {
    test('checks character threshold boundaries', () {
      expect(isLargeComposePaste(''), isFalse);
      expect(
        isLargeComposePaste('a' * composeLargePasteCharThreshold),
        isFalse,
      );
      expect(
        isLargeComposePaste('a' * (composeLargePasteCharThreshold + 1)),
        isTrue,
      );
    });

    test('checks line threshold boundaries for LF, CRLF, CR, and mixed', () {
      String linesWith(String sep, int count) =>
          List<String>.generate(count, (i) => 'line$i').join(sep);

      expect(
        isLargeComposePaste(linesWith('\n', composeLargePasteLineThreshold - 1)),
        isFalse,
      );
      expect(
        isLargeComposePaste(linesWith('\n', composeLargePasteLineThreshold)),
        isTrue,
      );

      expect(
        isLargeComposePaste(
          linesWith('\r\n', composeLargePasteLineThreshold - 1),
        ),
        isFalse,
      );
      expect(
        isLargeComposePaste(linesWith('\r\n', composeLargePasteLineThreshold)),
        isTrue,
      );

      expect(
        isLargeComposePaste(linesWith('\r', composeLargePasteLineThreshold - 1)),
        isFalse,
      );
      expect(
        isLargeComposePaste(linesWith('\r', composeLargePasteLineThreshold)),
        isTrue,
      );

      // Mixed line endings: 8 breaks -> 9 lines (false); 9 breaks -> 10 lines (true).
      const nineLinesMixed = 'a\r\nb\nc\rd\r\ne\nf\rg\r\nh\ni';
      const tenLinesMixed = '$nineLinesMixed\rj';
      expect(isLargeComposePaste(nineLinesMixed), isFalse);
      expect(isLargeComposePaste(tenLinesMixed), isTrue);
    });
  });

  group('TerminalComposeInputBar', () {
    Future<({
      TextEditingController controller,
      List<String> sent,
      List<String> inserted,
      List<String> largePastes,
    })> pumpBar(WidgetTester tester) async {
      final controller = TextEditingController();
      addTearDown(controller.dispose);
      final sent = <String>[];
      final inserted = <String>[];
      final largePastes = <String>[];

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalComposeInputBar(
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              controller: controller,
              onSend: sent.add,
              onInsert: inserted.add,
              modifiersArmed: () => false,
              onModifierChord: (_) {},
              onLargeTextPasted: largePastes.add,
            ),
          ),
        ),
      );
      await tester.tap(find.byType(TextField));
      await tester.pump();
      return (
        controller: controller,
        sent: sent,
        inserted: inserted,
        largePastes: largePastes,
      );
    }

    testWidgets(
      'large single-line paste calls onLargeTextPasted and leaves controller untouched',
      (tester) async {
        final h = await pumpBar(tester);
        final payload = 'x' * (composeLargePasteCharThreshold + 1);

        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: payload,
            selection: TextSelection.collapsed(offset: payload.length),
          ),
        );
        await tester.pump();

        expect(h.largePastes, [payload]);
        expect(h.controller.text, isEmpty);
        expect(h.sent, isEmpty);
      },
    );

    testWidgets(
      'large multi-line paste calls onLargeTextPasted with newlines intact and does not auto-send',
      (tester) async {
        final h = await pumpBar(tester);
        final payload = List<String>.generate(
          composeLargePasteLineThreshold,
          (i) => 'row $i',
        ).join('\n');

        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: payload,
            selection: TextSelection.collapsed(offset: payload.length),
          ),
        );
        await tester.pump();

        expect(h.largePastes, [payload]);
        expect(h.controller.text, isEmpty);
        expect(h.sent, isEmpty);
      },
    );

    testWidgets(
      'large paste into existing text or over selection passes only pasted substring and preserves text/selection',
      (tester) async {
        final h = await pumpBar(tester);
        final payload = List<String>.generate(12, (i) => 'log-$i').join('\n');

        // Insert into middle of existing text.
        const initialText = 'explain  please';
        const initialSelection = TextSelection.collapsed(offset: 8);
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: initialText,
            selection: initialSelection,
          ),
        );
        await tester.pump();
        expect(h.controller.text, initialText);

        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: 'explain $payload please',
            selection: TextSelection.collapsed(offset: 8 + payload.length),
          ),
        );
        await tester.pump();

        expect(h.largePastes, [payload]);
        expect(h.controller.text, initialText);
        expect(h.controller.selection, initialSelection);

        // Replace a selected range with a large single-line paste.
        h.largePastes.clear();
        const selectionOverWord = TextSelection(baseOffset: 0, extentOffset: 7);
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: initialText,
            selection: selectionOverWord,
          ),
        );
        await tester.pump();

        final bigSingleLine = 'Z' * 520;
        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: '$bigSingleLine  please',
            selection: TextSelection.collapsed(offset: bigSingleLine.length),
          ),
        );
        await tester.pump();

        expect(h.largePastes, [bigSingleLine]);
        expect(h.controller.text, initialText);
        expect(h.controller.selection, selectionOverWord);
      },
    );

    testWidgets('small single-line paste inserts normally', (tester) async {
      final h = await pumpBar(tester);
      const small = 'git status --short';

      tester.testTextInput.updateEditingValue(
        const TextEditingValue(
          text: small,
          selection: TextSelection.collapsed(offset: small.length),
        ),
      );
      await tester.pump();

      expect(h.controller.text, small);
      expect(h.largePastes, isEmpty);
      expect(h.sent, isEmpty);
    });

    testWidgets(
      'small multi-line paste stays editable without auto-sending and Send/Insert preserve newlines',
      (tester) async {
        final h = await pumpBar(tester);
        const snippet = 'line one\nline two\nline three';

        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: snippet,
            selection: TextSelection.collapsed(offset: snippet.length),
          ),
        );
        await tester.pump();

        expect(h.controller.text, snippet);
        expect(h.largePastes, isEmpty);
        expect(h.sent, isEmpty);

        await tester.tap(find.byTooltip('Send'));
        await tester.pump();

        expect(h.sent, [snippet]);
        expect(h.controller.text, isEmpty);

        // Same for Insert without Enter.
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: snippet,
            selection: TextSelection.collapsed(offset: snippet.length),
          ),
        );
        await tester.pump();
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();

        expect(h.inserted, [snippet]);
        expect(h.controller.text, isEmpty);
      },
    );

    testWidgets(
      'single newline insertion (Gboard Enter) still triggers onSend',
      (tester) async {
        final h = await pumpBar(tester);

        // Single-line draft + Enter ('\n').
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: 'ls -la',
            selection: TextSelection.collapsed(offset: 6),
          ),
        );
        await tester.pump();
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: 'ls -la\n',
            selection: TextSelection.collapsed(offset: 7),
          ),
        );
        await tester.pump();

        expect(h.sent, ['ls -la']);
        expect(h.controller.text, isEmpty);
        expect(h.largePastes, isEmpty);

        // Small multi-line draft + Enter ('\r\n') preserves internal newlines.
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: 'first\nsecond',
            selection: TextSelection.collapsed(offset: 12),
          ),
        );
        await tester.pump();
        expect(h.sent, ['ls -la']);

        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: 'first\nsecond\r\n',
            selection: TextSelection.collapsed(offset: 14),
          ),
        );
        await tester.pump();

        expect(h.sent, ['ls -la', 'first\nsecond']);
        expect(h.controller.text, isEmpty);
      },
    );

    testWidgets(
      'collapsed-cursor large paste sharing leading chars with trailing text preserves exact indentation',
      (tester) async {
        final h = await pumpBar(tester);

        // Collapsed cursor right before ' please' (offset 6).
        h.controller.value = const TextEditingValue(
          text: 'review please',
          selection: TextSelection.collapsed(offset: 6),
        );
        await tester.pump();

        // Pasted text starts with leading spaces matching the ' ' after cursor.
        final indentedPaste = [
          for (var i = 1; i <= 10; i++) '  indented line $i',
        ].join('\n');

        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: 'review$indentedPaste please',
            selection: TextSelection.collapsed(
              offset: 6 + indentedPaste.length,
            ),
          ),
        );
        await tester.pump();

        expect(h.largePastes, [indentedPaste]);
        expect(h.controller.text, 'review please');
        expect(h.controller.selection, const TextSelection.collapsed(offset: 6));
      },
    );
  });

  group('TerminalPage large-paste upload & multi-line bracketed paste', () {
    testWidgets(
      'pasting large text uploads paste-*.txt with exact UTF-8 bytes and inserts quoted path',
      (tester) async {
        addTearDown(installNoopWakelock());

        final terminalSession = FakeTerminalSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final sessionController = workspace.open(buildHost('h1'));
        await tester.runAsync(sessionController.connect);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
            ),
          ),
        );
        await tester.pump();

        await tester.tap(find.byType(TextField));
        await tester.pump();

        final largePayload = [
          for (var i = 1; i <= 12; i++) 'line $i: café — 日本語',
        ].join('\n');

        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: largePayload,
            selection: TextSelection.collapsed(offset: largePayload.length),
          ),
        );
        await tester.pump();

        await _pumpUntilCondition(
          tester,
          () => sftpSession.writtenFiles.isNotEmpty,
        );
        await tester.pump(const Duration(milliseconds: 350));

        expect(sftpSession.writtenFiles.keys, hasLength(1));
        final uploadedPath = sftpSession.writtenFiles.keys.single;
        expect(
          uploadedPath,
          matches(
            RegExp(
              r'^/home/u/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt$',
            ),
          ),
        );
        expect(
          sftpSession.writtenFiles[uploadedPath],
          equals(utf8.encode(largePayload)),
        );

        final field = tester.widget<TextField>(find.byType(TextField));
        expect(
          field.controller!.text,
          matches(
            RegExp(
              r'^~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt $',
            ),
          ),
        );
        expect(terminalSession.sent, isEmpty);

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'existing compose text around cursor is preserved around inserted upload path',
      (tester) async {
        addTearDown(installNoopWakelock());

        final terminalSession = FakeTerminalSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sftpSession = FakeSftpSession(
          home: '/home/u',
          tree: {'/home/u': []},
        );
        final sessionController = workspace.open(buildHost('h2'));
        await tester.runAsync(sessionController.connect);
        addTearDown(workspace.dispose);

        await tester.pumpWidget(
          MaterialApp(
            home: TerminalPage(
              workspace: workspace,
              themeController: themeController,
              sftpRepository: FakeSftpRepository(sftpSession),
            ),
          ),
        );
        await tester.pump();

        await tester.tap(find.byType(TextField));
        await tester.pump();

        // Start with existing text and cursor between "review" and "carefully".
        const initialText = 'review carefully';
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: initialText,
            selection: TextSelection.collapsed(offset: 6),
          ),
        );
        await tester.pump();

        final largePayload = 'A' * 600;
        tester.testTextInput.updateEditingValue(
          TextEditingValue(
            text: 'review$largePayload carefully',
            selection: TextSelection.collapsed(offset: 6 + largePayload.length),
          ),
        );
        await tester.pump();

        // Field stays intact while upload runs.
        final midField = tester.widget<TextField>(find.byType(TextField));
        expect(midField.controller!.text, initialText);

        await _pumpUntilCondition(
          tester,
          () => sftpSession.writtenFiles.isNotEmpty,
        );
        await tester.pump(const Duration(milliseconds: 350));

        final updatedField = tester.widget<TextField>(find.byType(TextField));
        expect(
          updatedField.controller!.text,
          matches(
            RegExp(
              r'^review ~/\.cache/tunn\.sh/uploads/\d{4}-\d{2}-\d{2}/paste-\d{8}-\d{6}\.txt carefully$',
            ),
          ),
        );

        await tester.pump(const Duration(milliseconds: 300));
      },
    );

    testWidgets(
      'small multi-line paste + Send and Insert use bracketed paste when mode 2004 is active',
      (tester) async {
        addTearDown(installNoopWakelock());

        final terminalSession = FakeTerminalSession();
        final workspace = TerminalWorkspaceController(
          FakeTerminalRepository.immediate(terminalSession),
        );
        final themeController = ThemeController(InMemoryThemePreferences());
        final sessionController = workspace.open(buildHost('h3'));
        await tester.runAsync(sessionController.connect);
        addTearDown(workspace.dispose);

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

        // Enable DEC bracketed paste mode (2004) in the terminal emulator.
        sessionController.writeTerminal('\x1b[?2004h');
        await tester.pump();

        await tester.tap(find.byType(TextField));
        await tester.pump();

        const snippet = 'echo one\necho two\necho three';
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: snippet,
            selection: TextSelection.collapsed(offset: snippet.length),
          ),
        );
        await tester.pump();

        // Remains in compose field without auto-sending.
        expect(terminalSession.sent, isEmpty);
        expect(
          tester.widget<TextField>(find.byType(TextField)).controller!.text,
          snippet,
        );

        // Tap Send -> bracketed paste followed by delayed Enter.
        await tester.tap(find.byTooltip('Send'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 150));

        expect(
          terminalSession.sent.map(utf8.decode).toList(),
          ['\x1b[200~$snippet\x1b[201~', '\r'],
        );

        // Tap Insert without Enter -> bracketed paste with no Enter.
        terminalSession.sent.clear();
        tester.testTextInput.updateEditingValue(
          const TextEditingValue(
            text: snippet,
            selection: TextSelection.collapsed(offset: snippet.length),
          ),
        );
        await tester.pump();
        await tester.tap(find.byTooltip('Insert without Enter'));
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 150));

        expect(
          terminalSession.sent.map(utf8.decode).toList(),
          ['\x1b[200~$snippet\x1b[201~'],
        );
      },
    );
  });
}

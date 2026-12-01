import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/domain/terminal_muxer.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  /// Builds the bar the terminal page builds: the shipped default key set, at
  /// phone width, with a herdr node so the muxer key is rendered too.
  Widget buildBar(
    TerminalSessionController controller,
    FocusNode focusNode, {
    List<TerminalKeyboardRow> rows = defaultTerminalKeyboardRows,
  }) {
    return MaterialApp(
      home: Scaffold(
        body: TerminalKeyboardBar(
          controller: controller,
          focusNode: focusNode,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          rows: rows,
          globalSnippets: const [],
          fullscreen: false,
          onToggleFullscreen: () {},
          onEnterMuxerScrollMode: () {},
          onExitMuxerScrollMode: () {},
          muxer: TerminalMuxer.herdr,
          muxerPrefixKey: MuxerPrefixKey.controlB,
          muxerScrollMode: false,
        ),
      ),
    );
  }

  void usePhoneViewport(WidgetTester tester) {
    tester.view.physicalSize = const Size(390, 844);
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);
  }

  Finder arrowIcon(IconData icon) => find.descendant(
    of: find.byKey(keyboardBarArrowsKey),
    matching: find.byIcon(icon),
  );

  testWidgets(
    'the drawer opens as a single row that hides symbols and arrows',
    (tester) async {
      usePhoneViewport(tester);
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('ovis-collapsed'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(buildBar(controller, focusNode));

      // A tap-and-scroll strip, one row tall.
      final collapsedHeight = tester
          .getSize(find.byType(TerminalKeyboardBar))
          .height;
      expect(collapsedHeight, lessThan(terminalKeyboardRowHeightDefault + 10));

      // The common keys are all reachable without opening the drawer.
      for (final label in const ['Esc', 'Tab', '^C', 'Ctrl', 'Alt', 'Herdr']) {
        expect(find.text(label), findsOneWidget, reason: label);
      }

      // Paste rides further along the collapsed strip: on a narrow phone it is
      // cut by the dock's divider until the strip is scrolled.
      await tester.scrollUntilVisible(
        find.byIcon(Icons.content_paste_rounded),
        120,
        scrollable: find.byType(Scrollable),
      );
      expect(find.byIcon(Icons.content_paste_rounded), findsOneWidget);

      // The shell symbols and the arrow pad stay behind the toggle.
      expect(find.byKey(keyboardBarSymbolsKey), findsNothing);
      expect(find.byKey(keyboardBarArrowsKey), findsNothing);
      for (final label in const ['|', '~', '/', '-']) {
        expect(find.text(label), findsNothing, reason: label);
      }
      expect(arrowIcon(Icons.keyboard_arrow_up_rounded), findsNothing);

      // The strip is never masked as a whole; it softens into the dock through
      // one short scrim confined to its trailing gutter, and the far-right
      // toggle lives beside the strip rather than on top of it.
      expect(find.byType(ShaderMask), findsNothing);
      final stripRect = tester.getRect(find.byType(Scrollable));
      final toggleRect = tester.getRect(find.byKey(keyboardBarToggleKey));
      expect(toggleRect.left, greaterThanOrEqualTo(stripRect.right));
      final fade = find.byKey(keyboardBarEdgeFadeKey);
      expect(fade, findsOneWidget);
      final fadeRect = tester.getRect(fade);
      expect(fadeRect.right, stripRect.right);
      expect(fadeRect.width, lessThanOrEqualTo(16));

      // Once the strip is scrolled to its end, the last key sits fully clear of
      // the scrim rather than washed out under it.
      await tester.drag(find.byType(Scrollable), const Offset(-2000, 0));
      await tester.pumpAndSettle();
      final lastKey = tester.getRect(find.byIcon(Icons.fullscreen_rounded));
      expect(lastKey.right, lessThanOrEqualTo(fadeRect.left));

      // The toggle is a plain, borderless up chevron, not a keycap and not the
      // cursor-arrow glyph.
      expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      expect(find.byTooltip('Expand keys'), findsOneWidget);
      final toggleIcon = find.descendant(
        of: find.byKey(keyboardBarToggleKey),
        matching: find.byType(Icon),
      );
      expect(toggleIcon, findsOneWidget);
      expect(tester.widget<Icon>(toggleIcon).icon, Icons.expand_less_rounded);
      expect(
        find.descendant(
          of: find.byKey(keyboardBarToggleKey),
          matching: find.byType(DecoratedBox),
        ),
        findsNothing,
      );
    },
  );

  testWidgets(
    'expanding splits the keys into two balanced rows beside the arrow pad',
    (tester) async {
      usePhoneViewport(tester);
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('ovis-expanded'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(buildBar(controller, focusNode));
      final collapsedHeight = tester
          .getSize(find.byType(TerminalKeyboardBar))
          .height;

      await tester.tap(find.byKey(keyboardBarToggleKey));
      await tester.pumpAndSettle();

      // Two rows now: the drawer really did grow the bar.
      final expandedHeight = tester
          .getSize(find.byType(TerminalKeyboardBar))
          .height;
      expect(expandedHeight, greaterThan(collapsedHeight + 30));

      // The plain down chevron replaced the up chevron.
      expect(find.byTooltip('Collapse keys'), findsOneWidget);
      expect(find.byTooltip('Expand keys'), findsNothing);
      expect(
        find.descendant(
          of: find.byKey(keyboardBarToggleKey),
          matching: find.byIcon(Icons.expand_more_rounded),
        ),
        findsOneWidget,
      );

      // Two scrolling rows, each softened into the dock by its own short scrim.
      final rowScrollables = find.byType(Scrollable);
      expect(rowScrollables, findsNWidgets(2));
      expect(find.byType(ShaderMask), findsNothing);
      expect(find.byKey(keyboardBarEdgeFadeKey), findsNWidgets(2));
      final topRow = rowScrollables.first;
      final bottomRow = rowScrollables.last;
      expect(
        tester.getCenter(topRow).dy,
        lessThan(tester.getCenter(bottomRow).dy),
      );

      // The top row leads with the primary keys, then the shell-symbol group.
      final symbols = find.byKey(keyboardBarSymbolsKey);
      expect(find.descendant(of: topRow, matching: symbols), findsOneWidget);
      for (final label in const ['Esc', 'Tab']) {
        expect(
          find.descendant(of: topRow, matching: find.text(label)),
          findsOneWidget,
          reason: label,
        );
      }
      expect(
        tester.getRect(find.text('Tab')).right,
        lessThan(tester.getRect(symbols).left),
      );
      for (final label in const ['|', '~', '/', '-', ':']) {
        final symbol = find.descendant(of: symbols, matching: find.text(label));
        await tester.scrollUntilVisible(symbol, 60, scrollable: topRow);
        expect(symbol, findsOneWidget, reason: label);
      }

      // The bottom row keeps the rest of the collapsed row, in order, with
      // nothing dropped: one-tap chords, modifiers, the muxer and the utilities.
      for (final label in const ['^C', 'Ctrl', 'Alt', 'Herdr']) {
        expect(
          find.descendant(of: bottomRow, matching: find.text(label)),
          findsOneWidget,
          reason: label,
        );
      }
      for (final icon in const [
        Icons.content_paste_rounded,
        Icons.upload_file_rounded,
        Icons.fullscreen_rounded,
      ]) {
        final key = find.descendant(of: bottomRow, matching: find.byIcon(icon));
        await tester.scrollUntilVisible(key, 120, scrollable: bottomRow);
        expect(key, findsOneWidget, reason: '$icon');
      }
      expect(
        find.descendant(of: bottomRow, matching: find.text('Esc')),
        findsNothing,
      );

      // And a true inverted-T pad: Up directly above Down, flanked left/right.
      expect(find.byKey(keyboardBarArrowsKey), findsOneWidget);
      final up = tester.getCenter(arrowIcon(Icons.keyboard_arrow_up_rounded));
      final down = tester.getCenter(
        arrowIcon(Icons.keyboard_arrow_down_rounded),
      );
      final left = tester.getCenter(
        arrowIcon(Icons.keyboard_arrow_left_rounded),
      );
      final right = tester.getCenter(
        arrowIcon(Icons.keyboard_arrow_right_rounded),
      );
      expect((up.dx - down.dx).abs(), lessThan(0.5));
      expect(up.dy, lessThan(down.dy));
      expect((left.dy - down.dy).abs(), lessThan(0.5));
      expect((right.dy - down.dy).abs(), lessThan(0.5));
      expect(left.dx, lessThan(down.dx));
      expect(down.dx, lessThan(right.dx));

      // The pad is pinned to the right-hand edge of the bar.
      final barRect = tester.getRect(find.byType(TerminalKeyboardBar));
      expect(right.dx, greaterThan(barRect.center.dx));

      // The rows line up with the pad: the top row (Esc / Tab) is level with Up,
      // the bottom row (^C …) with Left / Down / Right, and each row ends before
      // the dock column it sits beside.
      await tester.drag(topRow, const Offset(2000, 0));
      await tester.drag(bottomRow, const Offset(2000, 0));
      await tester.pumpAndSettle();
      expect(
        (tester.getCenter(find.text('Esc')).dy - up.dy).abs(),
        lessThan(0.5),
      );
      expect(
        (tester.getCenter(find.text('^C')).dy - down.dy).abs(),
        lessThan(0.5),
      );
      final upRect = tester.getRect(arrowIcon(Icons.keyboard_arrow_up_rounded));
      final leftRect = tester.getRect(
        arrowIcon(Icons.keyboard_arrow_left_rounded),
      );
      expect(tester.getRect(topRow).right, lessThan(upRect.left));
      expect(tester.getRect(bottomRow).right, lessThan(leftRect.left));

      // The toggle stays in the dock's top-right corner, in the same column it
      // had while collapsed, beside Up rather than over any key.
      final toggle = tester.getRect(find.byKey(keyboardBarToggleKey));
      expect((toggle.center.dy - up.dy).abs(), lessThan(0.5));
      expect(toggle.left, greaterThan(up.dx));

      // Tapping again folds it back to one row.
      await tester.tap(find.byKey(keyboardBarToggleKey));
      await tester.pumpAndSettle();
      expect(find.byKey(keyboardBarArrowsKey), findsNothing);
      expect(find.byKey(keyboardBarSymbolsKey), findsNothing);
      expect(
        tester.getSize(find.byType(TerminalKeyboardBar)).height,
        collapsedHeight,
      );
    },
  );

  testWidgets('a top-row key under the dock\'s empty slot stays tappable', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-top-row'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(buildBar(controller, focusNode));
    await tester.tap(find.byKey(keyboardBarToggleKey));
    await tester.pumpAndSettle();

    // At 390pt the top row runs on under the dock's empty slot left of Up;
    // the dock must let a tap there through to the symbol key beneath it.
    final dock = tester.getRect(find.byKey(keyboardBarArrowsKey));
    final up = tester.getRect(arrowIcon(Icons.keyboard_arrow_up_rounded));
    await tester.tapAt(Offset(dock.left + 4, up.center.dy));
    await tester.pump();

    expect(session.sent, isNotEmpty);
    expect(const [
      '|',
      '~',
      '/',
      '-',
      ':',
    ], contains(String.fromCharCodes(session.sent.last)));
  });

  testWidgets('one-tap ^C emits ETX without arming Ctrl', (tester) async {
    usePhoneViewport(tester);
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-ctrl-c'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(buildBar(controller, focusNode));

    await tester.tap(find.text('^C'));
    await tester.pump();

    expect(session.sent.map(String.fromCharCodes), ['\x03']);
    // The one-tap key is not the sticky Ctrl modifier.
    expect(controller.keyboard.ctrl, isFalse);
  });

  testWidgets('Paste reads the clipboard and sends it to the terminal', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final messenger = tester.binding.defaultBinaryMessenger;
    messenger.setMockMethodCallHandler(SystemChannels.platform, (call) async {
      if (call.method == 'Clipboard.getData') {
        return <String, dynamic>{'text': 'echo ovis'};
      }
      return null;
    });
    addTearDown(
      () => messenger.setMockMethodCallHandler(SystemChannels.platform, null),
    );
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-paste'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(buildBar(controller, focusNode));

    final pasteKey = find.byIcon(Icons.content_paste_rounded);
    await tester.scrollUntilVisible(
      pasteKey,
      120,
      scrollable: find.byType(Scrollable),
    );
    await tester.ensureVisible(pasteKey);
    await tester.pumpAndSettle();
    await tester.tap(pasteKey);
    await tester.pumpAndSettle();

    final sent = String.fromCharCodes(session.sent.expand((chunk) => chunk));
    expect(sent, contains('echo ovis'));
  });

  testWidgets('the drawer still renders custom keys and modifiers', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-custom'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(
      buildBar(
        controller,
        focusNode,
        rows: const [
          TerminalKeyboardRow(
            items: [
              TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
              TerminalKeyboardItem(
                id: 'custom:gs',
                kind: TerminalKeyboardItemKind.customText,
                label: 'gs',
                text: 'git status',
                submit: true,
              ),
              TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
            ],
          ),
        ],
      ),
    );

    expect(find.text('gs'), findsOneWidget);
    await tester.tap(find.text('gs'));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes).last, 'git status\r');

    await tester.tap(find.text('Ctrl'));
    await tester.pump();
    expect(controller.keyboard.ctrl, isTrue);
  });
}

import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';

import '../../support/test_doubles.dart';

void main() {
  /// Builds the bar the terminal page builds: the shipped default key set, at
  /// phone width.
  Widget buildBar(
    TerminalSessionController controller,
    FocusNode focusNode, {
    List<TerminalKeyboardRow> rows = defaultTerminalKeyboardRows,
    bool inputLineActive = false,
    bool keyboardUp = false,
    VoidCallback? onDismissKeyboard,
    VoidCallback? onOpenTabs,
    VoidCallback? onUpload,
  }) {
    return MaterialApp(
      home: Scaffold(
        body: TerminalKeyboardBar(
          controller: controller,
          focusNode: focusNode,
          palette: AppPalette.catppuccin,
          brightness: Brightness.dark,
          rows: rows,
          inputLineActive: inputLineActive,
          keyboardUp: keyboardUp,
          onDismissKeyboard: onDismissKeyboard,
          onOpenTabs: onOpenTabs,
          onUpload: onUpload,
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
    'collapsed, the default bar is one scrolling row of natural-width keys',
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

      await tester.pumpWidget(
        buildBar(controller, focusNode, onUpload: () {}),
      );

      // One row tall.
      final collapsedHeight = tester
          .getSize(find.byType(TerminalKeyboardBar))
          .height;
      expect(collapsedHeight, lessThan(terminalKeyboardRowHeightDefault + 10));

      // The keys keep their natural widths and the row scrolls horizontally
      // rather than compressing them into a shared slot.
      final strip = find.byType(Scrollable);
      expect(strip, findsOneWidget);
      final position = tester.state<ScrollableState>(strip).position;
      expect(position.maxScrollExtent, greaterThan(0));

      // The scrim that softens the scrolling strip into the toggle is present,
      // and the strip sits clear of the toggle.
      final fade = find.byKey(keyboardBarEdgeFadeKey);
      expect(fade, findsOneWidget);
      final toggleRect = tester.getRect(find.byKey(keyboardBarToggleKey));
      expect(tester.getRect(fade).right, lessThanOrEqualTo(toggleRect.left));
      expect(toggleRect.right, lessThanOrEqualTo(390));

      // Esc, Tab, Upload, Enter, ^C, Ctrl, Alt, Paste, Up, Down — in that
      // order, each reachable by scrolling right, none narrowed below its
      // natural minimum (the text and icon keys are 44pt wide).
      final order = <Finder>[
        find.text('Esc'),
        find.text('Tab'),
        find.byIcon(Icons.upload_file_rounded),
        find.byIcon(Icons.keyboard_return_rounded),
        find.text('^C'),
        find.text('Ctrl'),
        find.text('Alt'),
        find.byIcon(Icons.content_paste_rounded),
        find.byIcon(Icons.keyboard_arrow_up_rounded),
        find.byIcon(Icons.keyboard_arrow_down_rounded),
      ];
      var previousOffset = 0.0;
      for (final key in order) {
        await tester.scrollUntilVisible(key, 60, scrollable: strip);
        expect(key, findsOneWidget, reason: '$key');
        // Later keys live further right, so revealing one never scrolls back.
        expect(
          position.pixels,
          greaterThanOrEqualTo(previousOffset - 0.5),
          reason: '$key',
        );
        previousOffset = position.pixels;
        final keycap = find
            .ancestor(of: key, matching: find.byType(Container))
            .first;
        expect(
          tester.getSize(keycap).width,
          greaterThanOrEqualTo(44.0),
          reason: '$key',
        );
      }

      // After scrolling right the trailing keys sit inside the strip.
      final stripRect = tester.getRect(strip);
      final downRect = tester.getRect(
        find.byIcon(Icons.keyboard_arrow_down_rounded),
      );
      expect(downRect.left, greaterThanOrEqualTo(stripRect.left));
      expect(downRect.right, lessThanOrEqualTo(stripRect.right));

      // No muxer chords and no ^D / ^Z / ^L in the strip, and none of the
      // removed app tools (Upload is present, the rest are gone).
      for (final label in const ['^D', '^Z', '^L', 'Fn', 'Home', 'PgUp']) {
        expect(find.text(label), findsNothing, reason: label);
      }
      for (final icon in const [
        Icons.fullscreen_rounded,
        Icons.snippet_folder_rounded,
        Icons.keyboard_arrow_left_rounded,
        Icons.keyboard_arrow_right_rounded,
      ]) {
        expect(find.byIcon(icon), findsNothing, reason: '$icon');
      }

      // The shell symbols and the arrow pad stay behind the toggle.
      expect(find.byKey(keyboardBarSymbolsKey), findsNothing);
      expect(find.byKey(keyboardBarArrowsKey), findsNothing);
      for (final label in const ['|', '~', '/', '-']) {
        expect(find.text(label), findsNothing, reason: label);
      }

      // The toggle is a plain, borderless up chevron, not a keycap and not the
      // cursor-arrow glyph.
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

  testWidgets('Upload sits right of Tab, and fires its callback', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final controller = TerminalSessionController(
      host: buildHost('ovis-upload'),
      repository: ImmediateTerminalRepository(TrackableTerminalSession()),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    var uploads = 0;

    await tester.pumpWidget(
      buildBar(controller, focusNode, onUpload: () => uploads += 1),
    );

    final tab = find.byKey(keyboardBarTabKey);
    final upload = find.byIcon(Icons.upload_file_rounded);
    final enter = find.byKey(keyboardBarEnterKey);
    expect(tab, findsOneWidget);
    expect(upload, findsOneWidget);
    expect(enter, findsOneWidget);
    // Upload is an icon key, so it keeps the 44pt icon-key minimum width and
    // sits immediately between Tab and Enter — visible without scrolling.
    expect(
      tester.getRect(upload).left,
      greaterThanOrEqualTo(tester.getRect(tab).right),
    );
    expect(
      tester.getRect(enter).left,
      greaterThanOrEqualTo(tester.getRect(upload).right),
    );
    final keycap = find
        .ancestor(of: upload, matching: find.byType(Container))
        .first;
    expect(tester.getSize(keycap).width, greaterThanOrEqualTo(44.0));

    await tester.tap(upload);
    await tester.pump();
    expect(uploads, 1);
  });

  testWidgets('no Upload keycap renders without an onUpload callback', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final controller = TerminalSessionController(
      host: buildHost('ovis-upload-none'),
      repository: ImmediateTerminalRepository(TrackableTerminalSession()),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);

    await tester.pumpWidget(buildBar(controller, focusNode));

    await tester.drag(find.byType(Scrollable), const Offset(-220, 0));
    await tester.pumpAndSettle();

    // The bar drops the Upload key entirely, and the strip still runs
    // Paste → Up / Down.
    expect(find.byIcon(Icons.upload_file_rounded), findsNothing);
    expect(find.byIcon(Icons.content_paste_rounded), findsOneWidget);
    expect(find.byIcon(Icons.keyboard_arrow_up_rounded), findsOneWidget);
    expect(find.byIcon(Icons.keyboard_arrow_down_rounded), findsOneWidget);
  });

  testWidgets('a longer custom layout scrolls in the collapsed strip', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final controller = TerminalSessionController(
      host: buildHost('ovis-long'),
      repository: ImmediateTerminalRepository(TrackableTerminalSession()),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);

    await tester.pumpWidget(
      buildBar(
        controller,
        focusNode,
        rows: [
          TerminalKeyboardRow(
            items: [
              for (var i = 0; i < 14; i++)
                TerminalKeyboardItem(
                  id: 'custom:$i',
                  kind: TerminalKeyboardItemKind.customText,
                  label: 'k$i',
                  text: 'k$i',
                ),
            ],
          ),
        ],
      ),
    );

    expect(find.byType(Scrollable), findsOneWidget);
    final stripRect = tester.getRect(find.byType(Scrollable));
    final fade = find.byKey(keyboardBarEdgeFadeKey);
    expect(fade, findsOneWidget);
    expect(tester.getRect(fade).right, stripRect.right);
    expect(tester.getRect(fade).width, lessThanOrEqualTo(16));

    // The last key stays reachable by scrolling the strip.
    final last = find.text('k13');
    await tester.scrollUntilVisible(last, 60, scrollable: find.byType(Scrollable));
    expect(last, findsOneWidget);
  });

  testWidgets('Tab sends a tab; a long press sends Shift+Tab', (tester) async {
    usePhoneViewport(tester);
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-tab'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(buildBar(controller, focusNode));

    await tester.tap(find.byKey(keyboardBarTabKey));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['\t']);

    await tester.longPress(find.byKey(keyboardBarTabKey));
    await tester.pump();
    // The release after a long press sends nothing more.
    expect(session.sent.map(String.fromCharCodes), ['\t', '\x1b[Z']);
  });

  testWidgets('Enter sends CR and keeps soft keyboard hidden in input line mode', (
    tester,
  ) async {
    usePhoneViewport(tester);
    final session = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost('ovis-enter'),
      repository: ImmediateTerminalRepository(session),
    );
    addTearDown(controller.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    await tester.runAsync(controller.connect);

    await tester.pumpWidget(
      buildBar(controller, focusNode, inputLineActive: true),
    );

    await tester.tap(find.byKey(keyboardBarEnterKey));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['\r']);
    expect(focusNode.hasFocus, isFalse);
  });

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

      // The bottom row keeps the rest of the collapsed row plus the drawer-only
      // navigation and function keys.
      for (final label in const ['^C', 'Ctrl', 'Alt']) {
        expect(
          find.descendant(of: bottomRow, matching: find.text(label)),
          findsOneWidget,
          reason: label,
        );
      }
      final paste = find.descendant(
        of: bottomRow,
        matching: find.byIcon(Icons.content_paste_rounded),
      );
      await tester.scrollUntilVisible(paste, 120, scrollable: bottomRow);
      expect(paste, findsOneWidget);
      for (final label in const ['Home', 'End', 'PgUp', 'PgDn', 'Fn']) {
        final key = find.descendant(of: bottomRow, matching: find.text(label));
        await tester.scrollUntilVisible(key, 120, scrollable: bottomRow);
        expect(key, findsOneWidget, reason: label);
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
    // The collapsed strip scrolls, so scroll it to the end before tapping Paste.
    await tester.drag(find.byType(Scrollable), const Offset(-400, 0));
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

  group('dismiss keyboard', () {
    testWidgets(
      'collapsed, it shows only while the keyboard is up, left of the toggle',
      (tester) async {
        usePhoneViewport(tester);
        final session = TrackableTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('ovis-dismiss'),
          repository: ImmediateTerminalRepository(session),
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);
        var dismissed = 0;

        // Keyboard down: no dismiss button, and the toggle is at the right edge.
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            onDismissKeyboard: () => dismissed += 1,
          ),
        );
        expect(find.byKey(keyboardBarDismissKey), findsNothing);
        expect(find.byIcon(Icons.keyboard_hide_rounded), findsNothing);
        final anchoredToggle = tester.getRect(
          find.byKey(keyboardBarToggleKey),
        );
        expect(anchoredToggle.right, lessThanOrEqualTo(390));

        // Keyboard up: the dismiss sits immediately left of the toggle, and
        // the toggle keeps its right-edge anchor (no horizontal jump).
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            keyboardUp: true,
            onDismissKeyboard: () => dismissed += 1,
          ),
        );
        await tester.pumpAndSettle();
        final dismiss = find.byKey(keyboardBarDismissKey);
        expect(dismiss, findsOneWidget);
        expect(
          find.descendant(
            of: dismiss,
            matching: find.byIcon(Icons.keyboard_hide_rounded),
          ),
          findsOneWidget,
        );
        expect(find.byTooltip('Hide keyboard'), findsOneWidget);
        final toggle = tester.getRect(find.byKey(keyboardBarToggleKey));
        expect(toggle.right, anchoredToggle.right);
        expect(tester.getRect(dismiss).right, lessThanOrEqualTo(toggle.left));

        await tester.tap(dismiss);
        await tester.pump();
        expect(dismissed, 1);
      },
    );

    testWidgets('is absent without an onDismissKeyboard callback', (
      tester,
    ) async {
      usePhoneViewport(tester);
      final controller = TerminalSessionController(
        host: buildHost('ovis-dismiss-none'),
        repository: ImmediateTerminalRepository(TrackableTerminalSession()),
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(buildBar(controller, focusNode, keyboardUp: true));
      expect(find.byKey(keyboardBarDismissKey), findsNothing);
    });

    testWidgets(
      'expanded, it fills the dock top-left slot and the strip clears it',
      (tester) async {
        usePhoneViewport(tester);
        final controller = TerminalSessionController(
          host: buildHost('ovis-dismiss-drawer'),
          repository: ImmediateTerminalRepository(TrackableTerminalSession()),
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            keyboardUp: true,
            onDismissKeyboard: () {},
          ),
        );
        await tester.tap(find.byKey(keyboardBarToggleKey));
        await tester.pumpAndSettle();

        final dismiss = find.byKey(keyboardBarDismissKey);
        expect(dismiss, findsOneWidget);
        final dock = tester.getRect(find.byKey(keyboardBarArrowsKey));
        final dismissRect = tester.getRect(dismiss);
        final up = tester.getRect(arrowIcon(Icons.keyboard_arrow_up_rounded));
        // The dock's top-left slot, level with Up and left of it.
        expect(dismissRect.left, greaterThanOrEqualTo(dock.left - 0.5));
        expect(dismissRect.right, lessThanOrEqualTo(up.left + 0.5));
        expect((dismissRect.center.dy - up.center.dy).abs(), lessThan(0.5));

        // The upper strip ends clear of the dock, so no key slides under the
        // dismiss button; the toggle stays in the dock's top-right corner.
        final topRow = find.byType(Scrollable).first;
        expect(tester.getRect(topRow).right, lessThanOrEqualTo(dock.left + 0.5));
        final toggle = tester.getRect(find.byKey(keyboardBarToggleKey));
        expect(toggle.left, greaterThan(up.center.dx));
      },
    );
  });

  group('[N] tab selector in the strip', () {
    testWidgets('leads the collapsed strip and the expanded upper row', (
      tester,
    ) async {
      usePhoneViewport(tester);
      final controller = _TabbedController(
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true),
          TerminalTab(id: '2', title: 'b'),
          TerminalTab(id: '3', title: 'c', status: AgentStatus(
            state: AgentState.blocked,
          )),
        ],
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(
        buildBar(controller, focusNode, onOpenTabs: () {}),
      );

      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(
        find.descendant(of: button, matching: find.text('3')),
        findsOneWidget,
      );
      // Leads the strip, left of Esc, inside the scrolling row.
      expect(
        tester.getRect(button).right,
        lessThanOrEqualTo(tester.getRect(find.text('Esc')).left),
      );
      // A background tab is blocked: the coral corner dot shows.
      expect(find.byKey(terminalTabAlertDotKey), findsOneWidget);

      // A TermState update (a tab closes) redraws the count live.
      controller.setTabs(const [
        TerminalTab(id: '1', title: 'a', active: true),
        TerminalTab(id: '2', title: 'b'),
      ]);
      await tester.pump();
      expect(
        find.descendant(of: button, matching: find.text('2')),
        findsOneWidget,
      );
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      // Expanded, it leads the upper row.
      await tester.tap(find.byKey(keyboardBarToggleKey));
      await tester.pumpAndSettle();
      final topRow = find.byType(Scrollable).first;
      expect(
        find.descendant(of: topRow, matching: button),
        findsOneWidget,
      );
      expect(
        tester.getRect(button).right,
        lessThanOrEqualTo(tester.getRect(find.text('Esc')).left),
      );
    });

    testWidgets('is a standard keycap, flush with ^C in the drawer', (
      tester,
    ) async {
      usePhoneViewport(tester);
      final controller = _TabbedController(
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true),
          TerminalTab(id: '2', title: 'b', status: AgentStatus(
            state: AgentState.blocked,
          )),
        ],
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      var opened = 0;

      await tester.pumpWidget(
        buildBar(
          controller,
          focusNode,
          keyboardUp: true,
          onDismissKeyboard: () {},
          onOpenTabs: () => opened++,
        ),
      );

      // The keycap Container directly wrapping a key's label.
      Finder keycapOf(String label) => find
          .ancestor(of: find.text(label), matching: find.byType(Container))
          .first;

      final button = find.byKey(terminalTabCountButtonKey);
      final esc = keycapOf('Esc');

      // Same keycap geometry and surface as Esc beside it.
      final buttonRect = tester.getRect(button);
      final escRect = tester.getRect(esc);
      expect(buttonRect.height, 36);
      expect(buttonRect.height, escRect.height);
      expect(buttonRect.width, greaterThanOrEqualTo(44));
      expect((buttonRect.top - escRect.top).abs(), lessThan(0.5));
      expect(
        tester.widget<Container>(button).decoration,
        tester.widget<Container>(esc).decoration,
      );
      // The same shared keycap the Chat composer's [N] paints.
      expect(
        tester.widget<Container>(button).decoration,
        terminalKeycapDecoration(AppPalette.catppuccin, Brightness.dark),
      );

      // The alert dot's cutout ring is the keycap fill, not the bar canvas.
      final keycapFill = tester
          .widget<Material>(
            find.ancestor(of: button, matching: find.byType(Material)).first,
          )
          .color;
      expect(keycapFill, isNotNull);
      final dot = tester.widget<AgentStatusDot>(
        find.byKey(terminalTabAlertDotKey),
      );
      expect(dot.ring, keycapFill);
      expect(
        find.descendant(of: button, matching: find.byKey(terminalTabAlertDotKey)),
        findsOneWidget,
      );

      // Tapping it opens the tab selector.
      await tester.tap(button);
      await tester.pump();
      expect(opened, 1);

      // Expanded, its left edge lines up with Enter directly underneath.
      await tester.tap(find.byKey(keyboardBarToggleKey));
      await tester.pumpAndSettle();
      final enterKeycap = tester.getRect(
        find
            .descendant(
              of: find.byKey(keyboardBarEnterKey),
              matching: find.byType(Container),
            )
            .first,
      );
      final expanded = tester.getRect(button);
      expect((expanded.left - enterKeycap.left).abs(), lessThan(0.5));
      expect(expanded.height, enterKeycap.height);

      // A TermState update still redraws the keycap's count live.
      controller.setTabs(const [
        TerminalTab(id: '1', title: 'a', active: true),
        TerminalTab(id: '2', title: 'b'),
        TerminalTab(id: '3', title: 'c'),
      ]);
      await tester.pump();
      expect(
        find.descendant(of: button, matching: find.text('3')),
        findsOneWidget,
      );
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);
    });

    testWidgets('a horizontal drag over [N] scrolls without opening tabs', (
      tester,
    ) async {
      usePhoneViewport(tester);
      final controller = _TabbedController(
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true),
          TerminalTab(id: '2', title: 'b'),
        ],
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      var opened = 0;
      await tester.pumpWidget(
        buildBar(controller, focusNode, onOpenTabs: () => opened++),
      );

      final button = find.byKey(terminalTabCountButtonKey);
      // A plain tap opens the selector.
      await tester.tap(button);
      await tester.pump();
      expect(opened, 1);

      // Past kTouchSlop the key surface cancels the tap: the strip scrolls.
      final gesture = await tester.startGesture(tester.getCenter(button));
      await gesture.moveBy(const Offset(-(kTouchSlop + 4), 0));
      await gesture.moveBy(const Offset(-40, 0));
      await gesture.up();
      await tester.pumpAndSettle();
      expect(opened, 1);
    });
  });

  group('blocked quick-reply keypad', () {
    const blockedStatus = AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
    );
    const workingStatus = AgentStatus(state: AgentState.working);

    Widget buildFocusedBar(
      TerminalSessionController controller,
      FocusNode focusNode, {
      bool keyboardUp = false,
      bool inputLineActive = false,
    }) {
      return MaterialApp(
        home: Scaffold(
          body: Column(
            children: [
              Focus(focusNode: focusNode, child: const SizedBox.shrink()),
              TerminalKeyboardBar(
                controller: controller,
                focusNode: focusNode,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                rows: defaultTerminalKeyboardRows,
                keyboardUp: keyboardUp,
                inputLineActive: inputLineActive,
              ),
            ],
          ),
        ),
      );
    }

    testWidgets(
      'auto-appears when blocked and auto-dismisses when blocked clears',
      (tester) async {
        usePhoneViewport(tester);
        final session = TrackableTerminalSession();
        final controller = _BlockedController(session: session);
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(buildFocusedBar(controller, focusNode));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        controller.setConversationStatus(blockedStatus);
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(keyboardBarToggleKey), findsNothing);
        expect(find.byType(Scrollable), findsNothing);

        // Clearing blocked returns to the standard bar.
        controller.setConversationStatus(workingStatus);
        await tester.pumpAndSettle();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      },
    );

    testWidgets(
      'sends exact bytes for all keys without summoning soft keyboard focus',
      (tester) async {
        usePhoneViewport(tester);
        final session = TrackableTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);
        await tester.runAsync(controller.connect);

        await tester.pumpWidget(buildFocusedBar(controller, focusNode));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(focusNode.hasFocus, isFalse);

        // Top row: 1-5, y, n send raw single characters with no trailing \r.
        for (final ch in const ['1', '2', '3', '4', '5', 'y', 'n']) {
          await tester.tap(find.text(ch));
          await tester.pump();
          expect(focusNode.hasFocus, isFalse, reason: 'focus after $ch');
        }

        // Bottom row: Esc, Tab, Shift+Tab (long press), Space, Up, Down, Enter.
        await tester.tap(find.text('Esc'));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.tap(find.text('Tab'));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.longPress(find.text('Tab'));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.tap(find.text('Space'));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.tap(find.byIcon(Icons.keyboard_arrow_up_rounded));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.tap(find.byIcon(Icons.keyboard_arrow_down_rounded));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        await tester.tap(find.byKey(keyboardBarBlockedEnterKey));
        await tester.pump();
        expect(focusNode.hasFocus, isFalse);

        expect(session.sent.map(String.fromCharCodes), [
          '1',
          '2',
          '3',
          '4',
          '5',
          'y',
          'n',
          '\x1b',
          '\t',
          '\x1b[Z',
          ' ',
          '\x1b[A',
          '\x1b[B',
          '\r',
        ]);
      },
    );

    testWidgets(
      'falls back to standard bar when keyboardUp or inputLineActive is true and returns when keyboardUp clears',
      (tester) async {
        usePhoneViewport(tester);
        final session = TrackableTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(buildFocusedBar(controller, focusNode));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Soft keyboard up: falls back to standard bar.
        await tester.pumpWidget(
          buildFocusedBar(controller, focusNode, keyboardUp: true),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Soft keyboard down while still blocked: blocked keypad returns.
        await tester.pumpWidget(
          buildFocusedBar(controller, focusNode),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Input line active: falls back to standard bar.
        await tester.pumpWidget(
          buildFocusedBar(controller, focusNode, inputLineActive: true),
        );
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      },
    );

    testWidgets('Show keyboard button requests focus on focusNode', (
      tester,
    ) async {
      usePhoneViewport(tester);
      final session = TrackableTerminalSession();
      final controller = _BlockedController(
        session: session,
        status: blockedStatus,
      );
      addTearDown(controller.dispose);
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);

      await tester.pumpWidget(buildFocusedBar(controller, focusNode));
      expect(focusNode.hasFocus, isFalse);

      final showKeyboard = find.byKey(keyboardBarShowKeyboardKey);
      expect(showKeyboard, findsOneWidget);
      expect(find.byTooltip('Show keyboard'), findsOneWidget);

      await tester.tap(showKeyboard);
      await tester.pump();
      expect(focusNode.hasFocus, isTrue);
    });

    testWidgets(
      'Standard keys button dismisses keypad for current block and re-opens on next block cycle',
      (tester) async {
        usePhoneViewport(tester);
        final session = TrackableTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        addTearDown(controller.dispose);
        final focusNode = FocusNode();
        addTearDown(focusNode.dispose);

        await tester.pumpWidget(buildFocusedBar(controller, focusNode));
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byTooltip('Standard keys'), findsOneWidget);

        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await tester.pumpAndSettle();

        // Dismissed while still blocked.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Unblock, then block again: keypad auto-opens for the new prompt.
        controller.setConversationStatus(workingStatus);
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

        controller.setConversationStatus(blockedStatus);
        await tester.pumpAndSettle();
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      },
    );

    for (final viewport in const [Size(390, 844), Size(320, 568)]) {
      testWidgets(
        'renders without layout overflow at ${viewport.width.toInt()}x${viewport.height.toInt()}',
        (tester) async {
          tester.view.physicalSize = viewport;
          tester.view.devicePixelRatio = 1.0;
          addTearDown(tester.view.reset);

          final session = TrackableTerminalSession();
          final controller = _BlockedController(
            session: session,
            status: blockedStatus,
          );
          addTearDown(controller.dispose);
          final focusNode = FocusNode();
          addTearDown(focusNode.dispose);

          await tester.pumpWidget(buildFocusedBar(controller, focusNode));
          await tester.pumpAndSettle();

          expect(tester.takeException(), isNull);
          final keypad = find.byKey(keyboardBarBlockedKeypadKey);
          expect(keypad, findsOneWidget);
          expect(
            tester.getRect(keypad).right,
            lessThanOrEqualTo(viewport.width),
          );
          expect(
            tester.getRect(find.byKey(keyboardBarShowKeyboardKey)).right,
            lessThanOrEqualTo(viewport.width),
          );
          expect(
            tester.getRect(find.byKey(keyboardBarExitBlockedKey)).right,
            lessThanOrEqualTo(viewport.width),
          );
        },
      );
    }
  });
}

/// A controller whose [conversationStatus] the test controls directly so the
/// blocked quick-reply keypad can be driven without a live node.
class _BlockedController extends TerminalSessionController {
  _BlockedController({
    required TrackableTerminalSession session,
    AgentStatus? status,
  }) : _statusOverride = status,
       super(
         host: buildHost('blocked'),
         repository: ImmediateTerminalRepository(session),
       );

  AgentStatus? _statusOverride;

  void setConversationStatus(AgentStatus? status) {
    _statusOverride = status;
    notifyListeners();
  }

  @override
  TerminalTab? get activeTab => _statusOverride == null
      ? null
      : TerminalTab(
          id: 'blocked-tab',
          title: 'agent',
          active: true,
          status: _statusOverride,
        );
}

/// A controller whose muxer state the test sets directly, so the bar can be
/// exercised with tabs without a live node.
class _TabbedController extends TerminalSessionController {
  _TabbedController({
    List<TerminalTab> tabs = const [],
  }) : _tabsValue = tabs,
       super(
         host: buildHost('tabbed'),
         repository: NoNetworkTerminalRepository(),
       );

  List<TerminalTab> _tabsValue;

  /// Replaces the tab list the way a `TermState` update would, then notifies.
  void setTabs(List<TerminalTab> tabs) {
    _tabsValue = tabs;
    notifyListeners();
  }

  @override
  bool get isConnected => true;

  @override
  String get muxer => 'zellij';

  @override
  List<TerminalTab> get tabs => _tabsValue;

  @override
  bool get hasTabs => _tabsValue.isNotEmpty;
}

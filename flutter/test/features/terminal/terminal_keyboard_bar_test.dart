import 'package:flutter/gestures.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/terminal_appearance.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_keyboard_bar_layout.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_keycap.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_paste_key.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:vt/vt.dart';

import '../../support/room_doubles.dart';
import '../../support/terminal_doubles.dart';
import '../../support/terminal_test_harness.dart';

void main() {
/// Builds the bar the terminal page builds: the shipped default key set, at
  /// phone width.
  Widget buildBar(
    TerminalSessionController controller,
    FocusNode focusNode, {
    List<TerminalKeyboardRow> rows = defaultTerminalKeyboardRows,
    bool inputLineActive = false,
    bool keyboardUp = false,
    bool withFocusWrapper = false,
    VoidCallback? onDismissKeyboard,
    VoidCallback? onOpenTabs,
    VoidCallback? onUpload,
    bool hasRecentScreenshot = false,
    VoidCallback? onUploadLongPress,
    AppPalette palette = AppPalette.catppuccin,
    Brightness brightness = Brightness.dark,
    bool? useNativePasteControl,
  }) {
    final bar = TerminalKeyboardBar(
      controller: controller,
      focusNode: focusNode,
      palette: palette,
      brightness: brightness,
      rows: rows,
      inputLineActive: inputLineActive,
      keyboardUp: keyboardUp,
      onDismissKeyboard: onDismissKeyboard,
      onOpenTabs: onOpenTabs,
      onUpload: onUpload,
      hasRecentScreenshot: hasRecentScreenshot,
      onUploadLongPress: onUploadLongPress,
      useNativePasteControl: useNativePasteControl,
    );
    return MaterialApp(
      home: Scaffold(
        body: withFocusWrapper
            ? Column(
                children: [
                  Focus(focusNode: focusNode, child: const SizedBox.shrink()),
                  bar,
                ],
              )
            : bar,
      ),
    );
  }

  Future<
    ({
      FakeTerminalSession session,
      TerminalSessionController controller,
      FocusNode focusNode,
    })
  >
  pumpBar(
    WidgetTester tester, {
    String hostName = 'ovis',
    TerminalSessionController? controller,
    bool connect = false,
    bool withFocusWrapper = false,
    Size viewport = const Size(390, 844),
    List<TerminalKeyboardRow> rows = defaultTerminalKeyboardRows,
    bool inputLineActive = false,
    bool keyboardUp = false,
    VoidCallback? onDismissKeyboard,
    VoidCallback? onOpenTabs,
    VoidCallback? onUpload,
    bool hasRecentScreenshot = false,
    VoidCallback? onUploadLongPress,
    AppPalette palette = AppPalette.catppuccin,
    Brightness brightness = Brightness.dark,
    bool? useNativePasteControl,
  }) async {
    tester.view.physicalSize = viewport;
    tester.view.devicePixelRatio = 1.0;
    addTearDown(tester.view.reset);

    final session = FakeTerminalSession();
    final actualController =
        controller ??
        TerminalSessionController(
          host: buildHost(hostName),
          repository: FakeTerminalRepository.immediate(session),
        );
    addTearDown(actualController.dispose);
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    if (connect) {
      await tester.runAsync(actualController.connect);
    }

    await tester.pumpWidget(
      buildBar(
        actualController,
        focusNode,
        rows: rows,
        inputLineActive: inputLineActive,
        keyboardUp: keyboardUp,
        withFocusWrapper: withFocusWrapper,
        onDismissKeyboard: onDismissKeyboard,
        onOpenTabs: onOpenTabs,
        onUpload: onUpload,
        hasRecentScreenshot: hasRecentScreenshot,
        onUploadLongPress: onUploadLongPress,
        palette: palette,
        brightness: brightness,
        useNativePasteControl: useNativePasteControl,
      ),
    );
    return (
      session: session,
      controller: actualController,
      focusNode: focusNode,
    );
  }

  Finder arrowIcon(IconData icon) => find.descendant(
    of: find.byKey(keyboardBarArrowsKey),
    matching: find.byIcon(icon),
  );

  testWidgets(
    'collapsed, the default bar is one scrolling row of natural-width keys',
    (tester) async {
      await pumpBar(tester, hostName: 'ovis-collapsed', onUpload: () {});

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

      // Esc, Tab, Upload, Enter, Paste, Ctrl, Alt, ^C, Up, Down — in that
      // order, each reachable by scrolling right, none narrowed below its
      // natural minimum (the text and icon keys are 44pt wide).
      final order = <Finder>[
        find.text('Esc'),
        find.text('Tab'),
        find.byIcon(Icons.image_rounded),
        find.byIcon(Icons.keyboard_return_rounded),
        find.byIcon(Icons.content_paste_rounded),
        find.text('Ctrl'),
        find.text('Alt'),
        find.text('^C'),
        find.byIcon(Icons.keyboard_arrow_up_rounded),
        find.byIcon(Icons.keyboard_arrow_down_rounded),
      ];
      for (final key in order) {
        await tester.scrollUntilVisible(key, 60, scrollable: strip);
        expect(key, findsOneWidget, reason: '$key');
      }

      // The shell symbols and the arrow pad stay behind the toggle.
      expect(find.byKey(keyboardBarSymbolsKey), findsNothing);
      expect(find.byKey(keyboardBarArrowsKey), findsNothing);
      expect(find.byTooltip('Expand keys'), findsOneWidget);
    },
  );

  testWidgets('Upload sits right of Tab, and fires its callback', (
    tester,
  ) async {
    var uploads = 0;
    await pumpBar(
      tester,
      hostName: 'ovis-upload',
      onUpload: () => uploads += 1,
    );

    final tab = find.byKey(keyboardBarTabKey);
    final upload = find.byIcon(Icons.image_rounded);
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
    await pumpBar(tester, hostName: 'ovis-upload-none');

    await tester.drag(find.byType(Scrollable), const Offset(-220, 0));
    await tester.pumpAndSettle();

    // The bar drops the Upload key entirely, and the strip still runs
    // ^C → Up / Down.
    expect(find.byIcon(Icons.image_rounded), findsNothing);
    expect(find.text('^C'), findsOneWidget);
    expect(find.byIcon(Icons.keyboard_arrow_up_rounded), findsOneWidget);
    expect(find.byIcon(Icons.keyboard_arrow_down_rounded), findsOneWidget);
  });

  testWidgets(
    'Upload keycap fires onUploadLongPress even without recent screenshot and shows long-press affordance',
    (tester) async {
      var taps = 0;
      var longPresses = 0;
      await pumpBar(
        tester,
        hostName: 'ovis-upload-longpress',
        onUpload: () => taps += 1,
        onUploadLongPress: () => longPresses += 1,
      );

      final upload = find.byIcon(Icons.image_rounded);
      expect(upload, findsOneWidget);
      expect(
        find.byKey(const ValueKey('terminal-upload-long-press-indicator')),
        findsOneWidget,
      );
      expect(
        find.byTooltip('Upload photo · Hold for files'),
        findsOneWidget,
      );

      final gesture = await tester.startGesture(tester.getCenter(upload));
      await tester.pump(kLongPressTimeout + const Duration(milliseconds: 50));
      await gesture.up();
      await tester.pump();

      expect(longPresses, 1);
      expect(taps, 0);
    },
  );

  testWidgets(
    'Upload keycap omits long-press indicator when onUploadLongPress is null and updates tooltip when screenshot-ready',
    (tester) async {
      final (session: _, :controller, :focusNode) = await pumpBar(
        tester,
        hostName: 'ovis-upload-tooltips',
        onUpload: () {},
      );

      expect(
        find.byKey(const ValueKey('terminal-upload-long-press-indicator')),
        findsNothing,
      );
      expect(find.byTooltip('Upload photo'), findsOneWidget);

      await tester.pumpWidget(
        buildBar(
          controller,
          focusNode,
          onUpload: () {},
          hasRecentScreenshot: true,
        ),
      );
      await tester.pump();
      expect(
        find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('terminal-upload-long-press-indicator')),
        findsNothing,
      );
      expect(
        find.byTooltip('Markup & upload recent screenshot'),
        findsOneWidget,
      );

      await tester.pumpWidget(
        buildBar(
          controller,
          focusNode,
          onUpload: () {},
          hasRecentScreenshot: true,
          onUploadLongPress: () {},
        ),
      );
      await tester.pump();
      expect(
        find.byKey(const ValueKey('terminal-upload-screenshot-ready')),
        findsOneWidget,
      );
      expect(
        find.byKey(const ValueKey('terminal-upload-long-press-indicator')),
        findsOneWidget,
      );
      expect(
        find.byTooltip('Markup & upload recent screenshot · Hold for files'),
        findsOneWidget,
      );
    },
  );

  testWidgets('a longer custom layout scrolls in the collapsed strip', (
    tester,
  ) async {
    await pumpBar(
      tester,
      hostName: 'ovis-long',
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
    final (:session, controller: _, focusNode: _) = await pumpBar(
      tester,
      hostName: 'ovis-tab',
      connect: true,
    );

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
    final (:session, controller: _, :focusNode) = await pumpBar(
      tester,
      hostName: 'ovis-enter',
      connect: true,
      inputLineActive: true,
    );

    await tester.tap(find.byKey(keyboardBarEnterKey));
    await tester.pump();
    expect(session.sent.map(String.fromCharCodes), ['\r']);
    expect(focusNode.hasFocus, isFalse);
  });

  testWidgets(
    'expanding splits the keys into two balanced rows beside the arrow pad',
    (tester) async {
      await pumpBar(tester, hostName: 'ovis-expanded');
      final collapsedHeight = tester
          .getSize(find.byType(TerminalKeyboardBar))
          .height;

      await tester.tap(find.byKey(keyboardBarToggleKey));
      await pumpTransition(tester);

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
      expect(
        find.descendant(
          of: bottomRow,
          matching: find.byIcon(Icons.content_paste_rounded),
        ),
        findsOneWidget,
      );
      for (final label in const ['Ctrl', 'Alt']) {
        expect(
          find.descendant(of: bottomRow, matching: find.text(label)),
          findsOneWidget,
          reason: label,
        );
      }
      final ctrlC = find.descendant(of: bottomRow, matching: find.text('^C'));
      await tester.scrollUntilVisible(ctrlC, 120, scrollable: bottomRow);
      expect(ctrlC, findsOneWidget);
      for (final label in const ['Home', 'End', 'PgUp', 'PgDn', 'Fn']) {
        final key = find.descendant(of: bottomRow, matching: find.text(label));
        await tester.scrollUntilVisible(key, 120, scrollable: bottomRow);
        expect(key, findsOneWidget, reason: label);
      }
      expect(
        find.descendant(of: bottomRow, matching: find.text('Esc')),
        findsNothing,
      );

      // Inverted-T arrow pad is visible in the drawer.
      expect(find.byKey(keyboardBarArrowsKey), findsOneWidget);
      expect(arrowIcon(Icons.keyboard_arrow_up_rounded), findsOneWidget);
      expect(arrowIcon(Icons.keyboard_arrow_down_rounded), findsOneWidget);
      expect(arrowIcon(Icons.keyboard_arrow_left_rounded), findsOneWidget);
      expect(arrowIcon(Icons.keyboard_arrow_right_rounded), findsOneWidget);

      // Tapping again folds it back to one row.
      await tester.tap(find.byKey(keyboardBarToggleKey));
      await pumpTransition(tester);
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
    final (:session, controller: _, focusNode: _) = await pumpBar(
      tester,
      hostName: 'ovis-top-row',
      connect: true,
    );
    await tester.tap(find.byKey(keyboardBarToggleKey));
    await pumpTransition(tester);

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
    final (:session, :controller, focusNode: _) = await pumpBar(
      tester,
      hostName: 'ovis-ctrl-c',
      connect: true,
    );

    final ctrlCKey = find.text('^C');
    // The collapsed strip scrolls, so scroll it into view before tapping ^C.
    await tester.scrollUntilVisible(
      ctrlCKey,
      60,
      scrollable: find.byType(Scrollable),
    );
    await pumpTransition(tester);
    await tester.tap(ctrlCKey);
    await tester.pump();

    expect(session.sent.map(String.fromCharCodes), ['\x03']);
    // The one-tap key is not the sticky Ctrl modifier.
    expect(controller.keyboard.ctrl, isFalse);
  });

  testWidgets('Paste reads the clipboard and sends it to the terminal', (
    tester,
  ) async {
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
    final (:session, controller: _, focusNode: _) = await pumpBar(
      tester,
      hostName: 'ovis-paste',
      connect: true,
    );

    final pasteKey = find.byIcon(Icons.content_paste_rounded);
    await tester.tap(pasteKey);
    await pumpTransition(tester);

    final sent = String.fromCharCodes(session.sent.expand((chunk) => chunk));
    expect(sent, contains('echo ovis'));
  });

  testWidgets('the drawer still renders custom keys and modifiers', (
    tester,
  ) async {
    final (:session, :controller, focusNode: _) = await pumpBar(
      tester,
      hostName: 'ovis-custom',
      connect: true,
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
        var dismissed = 0;

        // Keyboard down: no dismiss button, and the toggle is at the right edge.
        final (session: _, :controller, :focusNode) = await pumpBar(
          tester,
          hostName: 'ovis-dismiss',
          onDismissKeyboard: () => dismissed += 1,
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
        await pumpTransition(tester);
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
      await pumpBar(tester, hostName: 'ovis-dismiss-none', keyboardUp: true);
      expect(find.byKey(keyboardBarDismissKey), findsNothing);
    });
  });

  group('[N] tab selector in the strip', () {
    testWidgets('leads the collapsed strip and the expanded upper row', (
      tester,
    ) async {
      final controller = _TabbedController(
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true),
          TerminalTab(id: '2', title: 'b'),
          TerminalTab(id: '3', title: 'c', status: AgentStatus(
            state: AgentState.blocked,
          )),
        ],
      );
      await pumpBar(tester, controller: controller, onOpenTabs: () {});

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
      await pumpTransition(tester);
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

    testWidgets('a horizontal drag over [N] scrolls without opening tabs', (
      tester,
    ) async {
      final controller = _TabbedController(
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true),
          TerminalTab(id: '2', title: 'b'),
        ],
      );
      var opened = 0;
      await pumpBar(
        tester,
        controller: controller,
        onOpenTabs: () => opened++,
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
      await pumpTransition(tester);
      expect(opened, 1);
    });
  });

  group('blocked quick-reply keypad', () {
    const blockedStatus = AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.permission,
    );
    const workingStatus = AgentStatus(state: AgentState.working);

    testWidgets(
      'auto-appears when blocked and auto-dismisses when blocked clears',
      (tester) async {
        final session = FakeTerminalSession();
        final controller = _BlockedController(session: session);
        await pumpBar(tester, controller: controller, withFocusWrapper: true);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        controller.setConversationStatus(blockedStatus);
        await pumpTransition(tester);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byKey(keyboardBarToggleKey), findsNothing);
        expect(find.byType(Scrollable), findsNothing);

        // Clearing blocked returns to the standard bar.
        controller.setConversationStatus(workingStatus);
        await pumpTransition(tester);

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      },
    );

    testWidgets(
      'sends exact bytes for all keys without summoning soft keyboard focus',
      (tester) async {
        final session = FakeTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        final (session: _, controller: _, :focusNode) = await pumpBar(
          tester,
          controller: controller,
          connect: true,
          withFocusWrapper: true,
        );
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
        final session = FakeTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        final (session: _, controller: _, :focusNode) = await pumpBar(
          tester,
          controller: controller,
          withFocusWrapper: true,
        );
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Soft keyboard up: falls back to standard bar.
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            keyboardUp: true,
            withFocusWrapper: true,
          ),
        );
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Soft keyboard down while still blocked: blocked keypad returns.
        await tester.pumpWidget(
          buildBar(controller, focusNode, withFocusWrapper: true),
        );
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Input line active: falls back to standard bar.
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            inputLineActive: true,
            withFocusWrapper: true,
          ),
        );
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);
      },
    );

    testWidgets('Show keyboard button requests focus on focusNode', (
      tester,
    ) async {
      final session = FakeTerminalSession();
      final controller = _BlockedController(
        session: session,
        status: blockedStatus,
      );
      final (session: _, controller: _, :focusNode) = await pumpBar(
        tester,
        controller: controller,
        withFocusWrapper: true,
      );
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
        final session = FakeTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        await pumpBar(tester, controller: controller, withFocusWrapper: true);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byTooltip('Standard keys'), findsOneWidget);

        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await pumpTransition(tester);

        // Dismissed while still blocked.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Unblock, then block again: keypad auto-opens for the new prompt.
        controller.setConversationStatus(workingStatus);
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);

        controller.setConversationStatus(blockedStatus);
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      },
    );

    testWidgets(
      'requestSnapToBottom resets dismissed blocked keypad on the same blocked tab',
      (tester) async {
        final session = FakeTerminalSession();
        final controller = _BlockedController(
          session: session,
          status: blockedStatus,
        );
        await pumpBar(tester, controller: controller, withFocusWrapper: true);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);

        // Dismiss the blocked keypad via "Standard keys".
        await tester.tap(find.byKey(keyboardBarExitBlockedKey));
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byKey(keyboardBarToggleKey), findsOneWidget);

        // Re-entering the same blocked tab via alert/push triggers
        // requestSnapToBottom(), which re-opens the blocked keypad.
        controller.requestSnapToBottom();
        await pumpTransition(tester);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
      },
    );

    for (final viewport in const [Size(390, 844), Size(320, 568)]) {
      testWidgets(
        'renders without layout overflow at ${viewport.width.toInt()}x${viewport.height.toInt()}',
        (tester) async {
          final session = FakeTerminalSession();
          final controller = _BlockedController(
            session: session,
            status: blockedStatus,
          );
          await pumpBar(
            tester,
            controller: controller,
            withFocusWrapper: true,
            viewport: viewport,
          );
          await pumpTransition(tester);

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

  group('keyboard bar layout', () {
group('partitionTerminalKeyboardItems', () {
    test('deduplicates built-ins, filters upload when omitted, and injects ~', () {
      const rows = [
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.tab),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.upload),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.home),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowLeft),
          ],
        ),
        TerminalKeyboardRow(
          items: [
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.slash),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.pipe),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowDown),
            TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowRight),
          ],
        ),
      ];

      final layoutWithoutUpload = partitionTerminalKeyboardItems(
        rows,
        includeUpload: false,
      );
      expect(
        layoutWithoutUpload.primary.map((item) => item.action).toList(),
        [
          TerminalKeyboardAction.escape,
          TerminalKeyboardAction.tab,
          TerminalKeyboardAction.control,
        ],
      );
      expect(
        layoutWithoutUpload.upper.map((item) => item.action).toList(),
        [TerminalKeyboardAction.escape, TerminalKeyboardAction.tab],
      );
      expect(
        layoutWithoutUpload.lower.map((item) => item.action).toList(),
        [TerminalKeyboardAction.control, TerminalKeyboardAction.home],
      );
      expect(
        layoutWithoutUpload.symbols.map((item) => item.displayLabel).toList(),
        ['|', '~', '/'],
      );
      expect(
        layoutWithoutUpload.collapsedArrows.map((item) => item.action).toList(),
        [TerminalKeyboardAction.arrowUp, TerminalKeyboardAction.arrowDown],
      );
      expect(layoutWithoutUpload.arrows, hasLength(4));

      final layoutWithUpload = partitionTerminalKeyboardItems(
        rows,
        includeUpload: true,
      );
      expect(
        layoutWithUpload.primary.map((item) => item.action),
        contains(TerminalKeyboardAction.upload),
      );
    });
  });

  group('controlKeyFor and built-in action mappings', () {
    test('maps uppercase A-Z to VtKey and rejects invalid inputs', () {
      expect(controlKeyFor('A'), VtKey.a);
      expect(controlKeyFor('Z'), VtKey.z);
      expect(controlKeyFor('a'), isNull);
      expect(controlKeyFor('1'), isNull);
      expect(controlKeyFor(null), isNull);
    });

    test('maps built-in key, control, and symbol actions cleanly', () {
      expect(
        terminalKeyForBuiltInAction(TerminalKeyboardAction.escape),
        VtKey.escape,
      );
      expect(
        controlKeyForBuiltInAction(TerminalKeyboardAction.controlC),
        VtKey.c,
      );
      expect(textForBuiltInAction(TerminalKeyboardAction.pipe), '|');
      expect(
        terminalKeyForBuiltInAction(TerminalKeyboardAction.pipe),
        isNull,
      );
    });
  });
  });

  group('iOS native UIPasteControl paste key', () {
    Future<void> dispatchNativePasteCall(
      WidgetTester tester,
      int viewId,
      String method, [
      Object? arguments,
    ]) async {
      final channelName = terminalIosPasteControlChannelName(viewId);
      final encoded = const StandardMethodCodec().encodeMethodCall(
        MethodCall(method, arguments),
      );
      await tester.binding.defaultBinaryMessenger.handlePlatformMessage(
        channelName,
        encoded,
        (_) {},
      );
      await tester.pump();
    }

    ({List<Map<Object?, Object?>> creates, int? Function() lastViewId})
    mockPlatformViews(WidgetTester tester) {
      final messenger = tester.binding.defaultBinaryMessenger;
      final creates = <Map<Object?, Object?>>[];
      int? lastViewId;
      messenger.setMockMethodCallHandler(SystemChannels.platform_views, (
        call,
      ) async {
        if (call.method == 'create') {
          final args = Map<Object?, Object?>.from(call.arguments as Map);
          creates.add(args);
          lastViewId = args['id'] as int;
        }
        return null;
      });
      addTearDown(
        () => messenger.setMockMethodCallHandler(
          SystemChannels.platform_views,
          null,
        ),
      );
      return (creates: creates, lastViewId: () => lastViewId);
    }

    testWidgets(
      'mounts UiKitView with matching keycap bounds and delivers pasted text without calling Clipboard.getData',
      (tester) async {
        final pv = mockPlatformViews(tester);
        final messenger = tester.binding.defaultBinaryMessenger;
        var clipboardReads = 0;
        messenger.setMockMethodCallHandler(SystemChannels.platform, (
          call,
        ) async {
          if (call.method == 'Clipboard.getData') {
            clipboardReads += 1;
          }
          return null;
        });
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform,
            null,
          ),
        );

        final (:session, controller: _, :focusNode) = await pumpBar(
          tester,
          hostName: 'ovis-ios-paste',
          connect: true,
          withFocusWrapper: true,
          useNativePasteControl: true,
        );
        await tester.pump();

        expect(find.byKey(keyboardBarPasteKey), findsOneWidget);
        expect(find.byIcon(Icons.content_paste_rounded), findsNothing);
        final uiKitViewFinder = find.byType(UiKitView);
        expect(uiKitViewFinder, findsOneWidget);

        // Keycap outer box matches neighboring icon keys (44x36), and the
        // embedded UiKitView sits cleanly inside the 1pt border (42x34).
        final outerContainer = find
            .descendant(
              of: find.byKey(keyboardBarPasteKey),
              matching: find.byType(Container),
            )
            .first;
        expect(
          tester.getSize(outerContainer),
          const Size(
            terminalKeyboardIconKeyMinWidth,
            terminalKeyboardKeyHeight,
          ),
        );
        expect(
          tester.getSize(uiKitViewFinder),
          const Size(
            terminalKeyboardIconKeyMinWidth - 2,
            terminalKeyboardKeyHeight - 2,
          ),
        );

        final uiKitView = tester.widget<UiKitView>(uiKitViewFinder);
        expect(uiKitView.viewType, terminalIosPasteControlViewType);
        final params = Map<String, Object?>.from(
          uiKitView.creationParams as Map,
        );
        expect(
          params['foregroundColor'],
          AppPalette.catppuccin.foregroundFor(Brightness.dark).toARGB32(),
        );
        expect(
          params['backgroundColor'],
          terminalKeycapColor(
            AppPalette.catppuccin,
            Brightness.dark,
          ).toARGB32(),
        );
        expect(params['cornerRadius'], terminalKeyboardKeyRadius - 1);
        expect(params['isDark'], isTrue);

        final viewId = pv.lastViewId();
        expect(viewId, isNotNull);

        await dispatchNativePasteCall(tester, viewId!, 'onPaste', 'ls -la');
        final sent = String.fromCharCodes(session.sent.expand((c) => c));
        expect(sent, contains('ls -la'));
        expect(clipboardReads, 0);
        expect(focusNode.hasFocus, isTrue);
      },
    );

    testWidgets(
      'empty or null native paste payload is a safe no-op and respects inputLineActive focus semantics',
      (tester) async {
        final pv = mockPlatformViews(tester);
        final (:session, controller: _, :focusNode) = await pumpBar(
          tester,
          hostName: 'ovis-ios-paste-empty',
          connect: true,
          withFocusWrapper: true,
          inputLineActive: true,
          useNativePasteControl: true,
        );
        await tester.pump();

        final viewId = pv.lastViewId()!;
        await dispatchNativePasteCall(tester, viewId, 'onPaste');
        await dispatchNativePasteCall(tester, viewId, 'onPaste', '');
        expect(session.sent, isEmpty);
        expect(focusNode.hasFocus, isFalse);

        // Non-empty paste in inputLineActive mode pastes without pulling up
        // the terminal focus / soft keyboard.
        await dispatchNativePasteCall(tester, viewId, 'onPaste', 'pwd');
        final sent = String.fromCharCodes(session.sent.expand((c) => c));
        expect(sent, contains('pwd'));
        expect(focusNode.hasFocus, isFalse);
      },
    );

    testWidgets(
      'syncs updated style tokens over the per-view channel when palette or brightness changes',
      (tester) async {
        final pv = mockPlatformViews(tester);
        final (session: _, :controller, :focusNode) = await pumpBar(
          tester,
          hostName: 'ovis-ios-paste-theme',
          palette: AppPalette.tunn,
          useNativePasteControl: true,
        );
        await tester.pump();

        final viewId = pv.lastViewId()!;
        final styleCalls = <Map<String, Object?>>[];
        final channel = MethodChannel(
          terminalIosPasteControlChannelName(viewId),
        );
        tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
          channel,
          (call) async {
            if (call.method == 'updateStyle') {
              styleCalls.add(Map<String, Object?>.from(call.arguments as Map));
            }
            return null;
          },
        );
        addTearDown(
          () => tester.binding.defaultBinaryMessenger.setMockMethodCallHandler(
            channel,
            null,
          ),
        );

        // Re-pumping with identical style sends nothing.
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            palette: AppPalette.tunn,
            useNativePasteControl: true,
          ),
        );
        await tester.pump();
        expect(styleCalls, isEmpty);

        // Switching to light mode pushes updated light colors.
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            palette: AppPalette.tunn,
            brightness: Brightness.light,
            useNativePasteControl: true,
          ),
        );
        await tester.pump();
        expect(styleCalls, hasLength(1));
        expect(
          styleCalls.single['foregroundColor'],
          AppPalette.tunn.foregroundFor(Brightness.light).toARGB32(),
        );
        expect(
          styleCalls.single['backgroundColor'],
          terminalKeycapColor(AppPalette.tunn, Brightness.light).toARGB32(),
        );
        expect(styleCalls.single['isDark'], isFalse);
      },
    );

    testWidgets(
      'onFallbackPaste reads Clipboard.getData and non-iOS empty clipboard is a no-op',
      (tester) async {
        final pv = mockPlatformViews(tester);
        final messenger = tester.binding.defaultBinaryMessenger;
        String? clipboardText = 'fallback-text';
        messenger.setMockMethodCallHandler(SystemChannels.platform, (
          call,
        ) async {
          if (call.method == 'Clipboard.getData') {
            return clipboardText == null
                ? null
                : <String, dynamic>{'text': clipboardText};
          }
          return null;
        });
        addTearDown(
          () => messenger.setMockMethodCallHandler(
            SystemChannels.platform,
            null,
          ),
        );

        final (:session, :controller, :focusNode) = await pumpBar(
          tester,
          hostName: 'ovis-ios-paste-fallback',
          connect: true,
          useNativePasteControl: true,
        );
        await tester.pump();

        final viewId = pv.lastViewId()!;
        await dispatchNativePasteCall(tester, viewId, 'onFallbackPaste');
        await pumpTransition(tester);
        expect(
          String.fromCharCodes(session.sent.expand((c) => c)),
          contains('fallback-text'),
        );

        // Non-iOS path with empty clipboard stays a safe no-op.
        clipboardText = null;
        session.sent.clear();
        await tester.pumpWidget(
          buildBar(
            controller,
            focusNode,
            useNativePasteControl: false,
          ),
        );
        await tester.pump();
        expect(find.byType(UiKitView), findsNothing);
        await tester.tap(find.byIcon(Icons.content_paste_rounded));
        await pumpTransition(tester);
        expect(session.sent, isEmpty);
      },
    );
  });
}

/// A controller whose [conversationStatus] the test controls directly so the
/// blocked quick-reply keypad can be driven without a live node.
class _BlockedController extends TerminalSessionController {
  _BlockedController({
    required FakeTerminalSession session,
    AgentStatus? status,
  }) : _statusOverride = status,
       super(
         host: buildHost('blocked'),
         repository: FakeTerminalRepository.immediate(session),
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
         repository: FakeTerminalRepository.noNetwork(),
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

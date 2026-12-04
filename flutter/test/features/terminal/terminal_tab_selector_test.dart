import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  const palette = AppPalette.catppuccin;
  const brightness = Brightness.dark;

  /// The `[N]` button now lives in the bottom key bar, so the harness stacks the
  /// header above it: the header keeps its swipe, the bar carries the button.
  Widget page(
    _TabsController session, {
    VoidCallback? onOpenTabs,
    VoidCallback? onToggleKeyboardCompose,
    bool tabsInBar = true,
  }) {
    final focusNode = FocusNode();
    addTearDown(focusNode.dispose);
    return MaterialApp(
      home: Scaffold(
        body: Builder(
          builder: (context) {
            final open =
                onOpenTabs ??
                () => showTerminalTabSelector(
                  context: context,
                  session: session,
                  palette: palette,
                  brightness: brightness,
                );
            return Column(
              children: [
                TerminalHeader(
                  session: session,
                  palette: palette,
                  brightness: brightness,
                  onBack: () {},
                  onOpenFiles: () {},
                  onOpenTabs: open,
                  onToggleKeyboardCompose: onToggleKeyboardCompose,
                ),
                const Spacer(),
                TerminalKeyboardBar(
                  controller: session,
                  focusNode: focusNode,
                  palette: palette,
                  brightness: brightness,
                  rows: defaultTerminalKeyboardRows,
                  onOpenTabs: tabsInBar ? open : null,
                ),
              ],
            );
          },
        ),
      ),
    );
  }

  /// The header on its own, for the swipe and "no longer carries it" tests.
  Widget header(_TabsController session, {VoidCallback? onOpenTabs}) =>
      MaterialApp(
        home: Scaffold(
          body: ListenableBuilder(
            listenable: session,
            builder: (context, _) => TerminalHeader(
              session: session,
              palette: palette,
              brightness: brightness,
              onBack: () {},
              onOpenFiles: () {},
              onToggleKeyboardCompose: () {},
              onOpenTabs: onOpenTabs,
            ),
          ),
        ),
      );

  group('[N] tab button in the key bar', () {
    testWidgets('leads the scrolling strip, immediately left of Esc', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(page(session));

      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(
        find.descendant(of: button, matching: find.text('3')),
        findsOneWidget,
      );
      // Inside the key bar, and immediately left of Esc — it scrolls with the
      // strip rather than shrinking the keycaps.
      expect(
        find.ancestor(of: button, matching: find.byType(TerminalKeyboardBar)),
        findsOneWidget,
      );
      expect(
        tester.getRect(button).right,
        lessThanOrEqualTo(tester.getRect(find.text('Esc')).left),
      );
      // Sized to the keycap height (36px) so it aligns with the keys.
      expect(tester.getSize(button).height, lessThanOrEqualTo(36));
    });

    testWidgets('is hidden on a plain shell and on a muxer with no tabs', (
      tester,
    ) async {
      final plain = _TabsController(muxer: '', tabs: _zellijTabs);
      addTearDown(plain.dispose);
      await tester.pumpWidget(page(plain));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);

      final empty = _TabsController(muxer: 'zellij', tabs: const []);
      addTearDown(empty.dispose);
      await tester.pumpWidget(page(empty));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);

      // No `onOpenTabs` at all: the bar renders nothing even with tabs.
      final unbounded = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(unbounded.dispose);
      await tester.pumpWidget(page(unbounded, tabsInBar: false));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
    });

    testWidgets('updates live as the muxer reports new tab counts', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);

      await tester.pumpWidget(page(session));
      expect(
        find.descendant(
          of: find.byKey(terminalTabCountButtonKey),
          matching: find.text('3'),
        ),
        findsOneWidget,
      );

      await session.closeTab('@3');
      await tester.pump();

      final button = find.byKey(terminalTabCountButtonKey);
      expect(
        find.descendant(of: button, matching: find.text('2')),
        findsOneWidget,
      );
      expect(
        find.descendant(of: button, matching: find.text('3')),
        findsNothing,
      );

      await session.newTab();
      session.setTabs([
        ...session.tabs,
        const TerminalTab(id: '@9', title: 'fresh'),
      ]);
      await tester.pump();
      expect(
        find.descendant(
          of: find.byKey(terminalTabCountButtonKey),
          matching: find.text('3'),
        ),
        findsOneWidget,
      );
    });

    testWidgets('shows a corner dot only for a blocked background tab', (
      tester,
    ) async {
      final quiet = _TabsController(muxer: 'herdr', tabs: _quietTabs);
      addTearDown(quiet.dispose);
      await tester.pumpWidget(page(quiet));
      expect(find.byKey(terminalTabCountButtonKey), findsOneWidget);
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      // A blocked tab that is the focused one is already in view: no dot.
      final activeBlocked = _TabsController(
        muxer: 'herdr',
        tabs: const [
          TerminalTab(id: '1', title: 'a', active: true, status: _blocked),
          TerminalTab(id: '2', title: 'b', status: _working),
        ],
      );
      addTearDown(activeBlocked.dispose);
      await tester.pumpWidget(page(activeBlocked));
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);

      final alert = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(alert.dispose);
      await tester.pumpWidget(page(alert));
      final dot = find.byKey(terminalTabAlertDotKey);
      expect(dot, findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(terminalTabCountButtonKey),
          matching: dot,
        ),
        findsOneWidget,
      );
      // The dot sits at the badge's top-right corner, inside the button.
      final button = tester.getRect(find.byKey(terminalTabCountButtonKey));
      final dotRect = tester.getRect(dot);
      expect(dotRect.center.dx, greaterThan(button.center.dx));
      expect(dotRect.center.dy, lessThan(button.center.dy));
      expect(button.contains(dotRect.center), isTrue);
    });
  });

  group('TerminalTabCountButton (Chat composer)', () {
    const surface = Color(0xFF232323);
    Widget standalone(_TabsController session, VoidCallback onPressed) =>
        MaterialApp(
          home: Scaffold(
            body: Center(
              child: TerminalTabCountButton(
                session: session,
                palette: palette,
                brightness: brightness,
                surface: surface,
                onPressed: onPressed,
              ),
            ),
          ),
        );

    testWidgets('a pill chip: tabs glyph and count, 48pt hit target [N]', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(session.dispose);
      var taps = 0;
      await tester.pumpWidget(standalone(session, () => taps++));

      final button = find.byKey(terminalTabCountButtonKey);
      final size = tester.getSize(button);
      // The tap target matches the 48pt composer capsule (enlarged in 8a4bd5b)
      // and is wider than it.
      expect(size.height, 48);
      expect(size.width, greaterThanOrEqualTo(44));

      // No keycap and no outlined square: a tinted pill with the switcher's
      // glyph beside the count.
      expect(
        find.descendant(of: button, matching: find.byType(Ink)),
        findsNothing,
      );
      expect(
        find.descendant(
          of: button,
          matching: find.byIcon(Icons.filter_none_rounded),
        ),
        findsOneWidget,
      );
      final count = session.tabs.length;
      expect(
        find.descendant(of: button, matching: find.text('$count')),
        findsOneWidget,
      );

      // The dot's cutout ring is the surface the chip sits on.
      final dot = find.byKey(terminalTabAlertDotKey);
      expect(find.descendant(of: button, matching: dot), findsOneWidget);
      expect(tester.widget<AgentStatusDot>(dot).ring, surface);
      expect(tester.getRect(button).contains(tester.getCenter(dot)), isTrue);

      await tester.tap(button);
      expect(taps, 1);
    });

    testWidgets('one width for every count: 1, 9, 12, 99+', (tester) async {
      Size? first;
      for (final n in [1, 9, 12, 140]) {
        final session = _TabsController(
          muxer: 'herdr',
          tabs: [
            for (var i = 0; i < n; i++)
              TerminalTab(id: 't$i', title: 'tab $i', active: i == 0),
          ],
        );
        addTearDown(session.dispose);
        await tester.pumpWidget(standalone(session, () {}));
        final size = tester.getSize(find.byKey(terminalTabCountButtonKey));
        first ??= size;
        expect(size, first, reason: '$n tabs');
        expect(find.text(n > 99 ? '99+' : '$n'), findsOneWidget);
        expect(tester.takeException(), isNull);
      }
    });

    testWidgets('collapses on a plain shell', (tester) async {
      final session = _TabsController(muxer: '', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(standalone(session, () {}));
      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
      expect(find.byType(Ink), findsNothing);
    });
  });

  group('header', () {
    testWidgets('no longer carries [N] or a keyboard-hide glyph', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      expect(find.byKey(terminalTabCountButtonKey), findsNothing);
      expect(find.byIcon(Icons.keyboard_hide_rounded), findsNothing);
      // The Input line toggle stays in the header.
      expect(find.byIcon(Icons.edit_note_rounded), findsOneWidget);
    });
  });

  group('Tab selector sheet', () {
    testWidgets('a flat list highlights the active tab; tap selects + closes', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final sheet = find.byKey(terminalTabSelectorKey);
      expect(sheet, findsOneWidget);
      expect(find.text('3 tabs · zellij'), findsOneWidget);
      for (final title in const ['vim', 'zsh', 'logs']) {
        expect(
          find.descendant(of: sheet, matching: find.text(title)),
          findsOneWidget,
        );
      }
      // No workspace headers in a flat list.
      expect(find.text('Other'), findsNothing);
      // The active tab is marked.
      expect(
        find.descendant(
          of: find.byKey(terminalTabRowKey('@2')),
          matching: find.byIcon(Icons.radio_button_checked_rounded),
        ),
        findsOneWidget,
      );

      await tester.tap(find.byKey(terminalTabRowKey('@3')));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.select, '@3', null, null)]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('herdr tabs group under workspace headers', (tester) async {
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final webapp = tester.getRect(find.text('webapp'));
      final infra = tester.getRect(find.text('infra'));
      final agents = tester.getRect(find.text('agents'));
      final shell = tester.getRect(find.text('shell'));
      final deploy = tester.getRect(find.text('deploy'));
      // webapp: agents, shell — then infra: deploy.
      expect(webapp.top, lessThan(agents.top));
      expect(agents.top, lessThan(shell.top));
      expect(shell.top, lessThan(infra.top));
      expect(infra.top, lessThan(deploy.top));
    });

    testWidgets('a workspace header shows the label, not the opaque id', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _labelledHerdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      expect(find.text('Web App'), findsOneWidget);
      expect(find.text('Infra'), findsOneWidget);
      // The opaque ids never reach the header.
      expect(find.text('w1F'), findsNothing);
      expect(find.text('w2F'), findsNothing);
      // A group whose tabs carry no label falls back to its id.
      expect(find.text('w3F'), findsOneWidget);
      expect(find.text('Other'), findsNothing);
    });

    testWidgets('a group\'s + opens a tab in that workspace, after a pick', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // The grouped list opens tabs from the group headers, so the footer
      // action is gone.
      expect(find.byKey(terminalTabSelectorNewTabKey), findsNothing);

      await tester.tap(find.byKey(terminalTabSelectorGroupNewTabKey('webapp')));
      await tester.pumpAndSettle();

      // The picker offers Plain shell and Agent; nothing is created yet. No
      // tab reports an agent, so Agent defaults to Claude Code and the rest
      // wait behind the dropdown.
      expect(find.text('Plain shell'), findsOneWidget);
      expect(find.text('Agent'), findsOneWidget);
      expect(find.text('Claude Code'), findsOneWidget);
      expect(find.text('Codex'), findsNothing);
      expect(session.calls, isEmpty);

      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabHarnessKey('claude')));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.newTab, null, 'webapp', 'claude'),
      ]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('the footer New tab stays on a flat list, with its pick', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // No workspaces: the flat list keeps the footer and shows no group +.
      expect(find.byKey(terminalTabSelectorNewTabKey), findsOneWidget);
      expect(find.byKey(terminalTabSelectorGroupNewTabKey('')), findsNothing);
      expect(find.text('Other'), findsNothing);

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabHarnessKey('codex')));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.newTab, null, '', 'codex')]);
      expect(find.byKey(terminalTabSelectorKey), findsNothing);
    });

    testWidgets('Plain shell is the plain-wire new tab', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabHarnessKey('')));
      await tester.pumpAndSettle();

      // A flat list has no workspace, so only the harness rides the frame.
      expect(session.calls, [(TerminalTabAction.newTab, null, '', '')]);
    });

    testWidgets('Antigravity starts its agy wire value', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();

      // Antigravity sits in the fixed Agent list with its own wire value.
      expect(
        find.byKey(terminalNewTabHarnessKey('antigravity')),
        findsOneWidget,
      );
      await tester.tap(find.byKey(terminalNewTabHarnessKey('antigravity')));
      await tester.pumpAndSettle();

      expect(session.calls, [
        (TerminalTabAction.newTab, null, '', 'antigravity'),
      ]);
    });

    testWidgets('Agent starts its default agent on a tap', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();

      // No tab reports an agent, so the default is the first alphabetically.
      await tester.tap(find.byKey(terminalNewTabAgentKey));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.newTab, null, '', 'claude')]);
    });

    testWidgets('Agent prefers the focused tab\'s detected agent', (
      tester,
    ) async {
      final session = _TabsController(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '@1', title: 'pi', harness: 'pi'),
          TerminalTab(id: '@2', title: 'codex', active: true, harness: 'codex'),
        ],
      );
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();

      // The focused tab's agent is the default, ahead of the alphabetical one.
      expect(find.text('Codex'), findsOneWidget);
      await tester.tap(find.byKey(terminalNewTabAgentKey));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.newTab, null, '', 'codex')]);
    });

    testWidgets(
      'the Agent dropdown leads with the default, then alphabetical',
      (tester) async {
        final session = _TabsController(
          muxer: 'zellij',
          tabs: const [
            TerminalTab(id: '@1', title: 'pi', active: true, harness: 'pi'),
          ],
        );
        addTearDown(session.dispose);
        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();

        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
        await tester.pumpAndSettle();

        // The detected agent leads, the rest stay alphabetical, and the default
        // carries the check.
        double dy(String harness) =>
            tester.getTopLeft(find.byKey(terminalNewTabHarnessKey(harness))).dy;
        expect(dy('pi'), lessThan(dy('claude')));
        expect(dy('claude'), lessThan(dy('codex')));
        expect(dy('codex'), lessThan(dy('opencode')));
        expect(
          find.descendant(
            of: find.byKey(terminalNewTabHarnessKey('pi')),
            matching: find.byIcon(Icons.check_rounded),
          ),
          findsOneWidget,
        );

        // Picking another agent starts that one.
        await tester.tap(find.byKey(terminalNewTabHarnessKey('opencode')));
        await tester.pumpAndSettle();

        expect(session.calls, [
          (TerminalTabAction.newTab, null, '', 'opencode'),
        ]);
      },
    );

    testWidgets('the Agent dropdown toggles closed again', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();

      expect(find.byKey(terminalNewTabHarnessKey('codex')), findsNothing);
      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();
      expect(find.byKey(terminalNewTabHarnessKey('codex')), findsNothing);
    });

    testWidgets('dismissing the picker creates nothing and keeps the sheet', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
      await tester.pumpAndSettle();
      // Tap the scrim above the sheet to dismiss the picker.
      await tester.tapAt(const Offset(400, 10));
      await tester.pumpAndSettle();

      expect(session.calls, isEmpty);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
    });

    testWidgets('the close button closes a tab and the sheet stays open', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabCloseKey('@1')));
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.close, '@1', null, null)]);
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      expect(find.byKey(terminalTabRowKey('@1')), findsNothing);
      expect(find.text('2 tabs · zellij'), findsOneWidget);
    });

    testWidgets('swiping a tab away closes it', (tester) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.drag(
        find.byKey(terminalTabRowKey('@3')),
        const Offset(-500, 0),
      );
      await tester.pumpAndSettle();

      expect(session.calls, [(TerminalTabAction.close, '@3', null, null)]);
    });
  });

  group('bottom safe area (iOS home indicator)', () {
    // A Face ID iPhone reserves a 34pt bottom inset for the home indicator.
    // The test view is put at a 1:1 ratio so the physical padding is the
    // logical 34 the widgets see through MediaQuery.paddingOf.
    void iosBottomInset(WidgetTester tester, {double bottom = 34}) {
      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = const Size(800, 600);
      tester.view.padding = FakeViewPadding(bottom: bottom);
      addTearDown(tester.view.reset);
    }

    double viewportBottom(WidgetTester tester) =>
        tester.view.physicalSize.height / tester.view.devicePixelRatio;

    testWidgets('the grouped herdr last row clears the inset', (tester) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      // The grouped list has no footer, so its last row (infra's deploy) and
      // its close button must clear the 34pt strip with the list's 12pt
      // clearance on top.
      final row = tester.getRect(find.byKey(terminalTabRowKey('3')));
      expect(
        viewportBottom(tester) - row.bottom,
        greaterThanOrEqualTo(34 + 12),
      );
      final close = tester.getRect(find.byKey(terminalTabCloseKey('3')));
      expect(viewportBottom(tester) - close.bottom, greaterThanOrEqualTo(34));
    });

    testWidgets('the flat zellij footer clears the inset exactly once', (
      tester,
    ) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));

      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      final button = tester.getRect(find.byKey(terminalTabSelectorNewTabKey));
      final gap = viewportBottom(tester) - button.bottom;
      // Above the 34pt strip, with only the footer's own 6pt padding beyond
      // it: the grouped list's extra inset must not double-apply here.
      expect(gap, greaterThanOrEqualTo(34));
      expect(gap, lessThan(34 + 12));
    });

    testWidgets('the harness picker clears the inset', (tester) async {
      iosBottomInset(tester);
      final session = _TabsController(muxer: 'herdr', tabs: _herdrTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      await tester.tap(find.byKey(terminalTabSelectorGroupNewTabKey('webapp')));
      await tester.pumpAndSettle();

      // The last agent row clears the strip plus the picker's 12pt tail; it
      // only exists once the dropdown is open.
      await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
      await tester.pumpAndSettle();
      final pi = tester.getRect(find.byKey(terminalNewTabHarnessKey('pi')));
      expect(viewportBottom(tester) - pi.bottom, greaterThanOrEqualTo(34 + 12));
    });
  });

  group('header swipe', () {
    testWidgets('swipes left / right to the next / previous tab', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(-200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (TerminalTabAction.select, '@3', null, null));

      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls.last, (TerminalTabAction.select, '@2', null, null));
    });

    testWidgets('does nothing with a single tab', (tester) async {
      final session = _TabsController(
        muxer: 'zellij',
        tabs: const [TerminalTab(id: '@1', title: 'only', active: true)],
      );
      addTearDown(session.dispose);
      await tester.pumpWidget(header(session, onOpenTabs: () {}));

      expect(find.byType(TerminalTabSwipeDetector), findsOneWidget);
      await tester.fling(
        find.byType(TerminalHeader),
        const Offset(-200, 0),
        1000,
      );
      await tester.pumpAndSettle();
      expect(session.calls, isEmpty);
    });
  });

  group('defaultNewTabHarness', () {
    test('prefers the focused tab, then any tab, then falls back to claude', () {
      final focused = _TabsController(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '@1', title: 'pi', harness: 'pi'),
          TerminalTab(id: '@2', title: 'codex', active: true, harness: 'codex'),
        ],
      );
      addTearDown(focused.dispose);
      expect(defaultNewTabHarness(focused).harness, 'codex');

      final anyTab = _TabsController(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '@1', title: 'shell'),
          TerminalTab(id: '@2', title: 'opencode', harness: 'opencode'),
        ],
      );
      addTearDown(anyTab.dispose);
      expect(defaultNewTabHarness(anyTab).harness, 'opencode');

      final shell = _TabsController(muxer: '', tabs: const []);
      addTearDown(shell.dispose);
      // The agent layer is muxer-only: with no muxer at all there is no
      // detected agent, so the picker offers the first launchable one.
      expect(defaultNewTabHarness(shell).harness, 'claude');

      final none = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(none.dispose);
      expect(defaultNewTabHarness(none).harness, 'claude');
    });

    test('ignores an agent the client cannot launch', () {
      final session = _TabsController(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(
            id: '@1',
            title: 'gemini',
            active: true,
            harness: 'gemini',
          ),
        ],
      );
      addTearDown(session.dispose);
      expect(defaultNewTabHarness(session).harness, 'claude');
    });

    test('uses node-advertised availableHarnesses when present', () {
      final advertised = _TabsController(
        muxer: 'zellij',
        tabs: _zellijTabs,
        availableHarnesses: const [
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      addTearDown(advertised.dispose);
      expect(defaultNewTabHarness(advertised).harness, 'codex');
      expect(defaultNewTabHarness(advertised).label, 'Codex');

      final matchingTab = _TabsController(
        muxer: 'zellij',
        tabs: const [
          TerminalTab(id: '@1', title: 'pi', active: true, harness: 'pi'),
        ],
        availableHarnesses: const [
          TermHarness(id: 'codex', label: 'Codex'),
          TermHarness(id: 'pi', label: 'Pi'),
        ],
      );
      addTearDown(matchingTab.dispose);
      expect(defaultNewTabHarness(matchingTab).harness, 'pi');
    });

    testWidgets(
      'new-tab picker renders node availableHarnesses when non-empty',
      (tester) async {
        final session = _TabsController(
          muxer: 'zellij',
          tabs: _zellijTabs,
          availableHarnesses: const [
            TermHarness(id: 'codex', label: 'Codex'),
            TermHarness(id: 'pi', label: 'Pi'),
          ],
        );
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
        await tester.pumpAndSettle();

        expect(find.byKey(terminalNewTabHarnessKey('codex')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('pi')), findsOneWidget);
        expect(find.byKey(terminalNewTabHarnessKey('claude')), findsNothing);
        expect(find.byKey(terminalNewTabHarnessKey('opencode')), findsNothing);
        expect(
          find.byKey(terminalNewTabHarnessKey('antigravity')),
          findsNothing,
        );

        await tester.tap(find.byKey(terminalNewTabHarnessKey('pi')));
        await tester.pumpAndSettle();
        expect(session.calls, [(TerminalTabAction.newTab, null, '', 'pi')]);
      },
    );

    testWidgets(
      'new-tab picker falls back to static 5-item list when availableHarnesses is empty',
      (tester) async {
        final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
        addTearDown(session.dispose);

        await tester.pumpWidget(page(session));
        await tester.tap(find.byKey(terminalTabCountButtonKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalTabSelectorNewTabKey));
        await tester.pumpAndSettle();
        await tester.tap(find.byKey(terminalNewTabAgentMenuKey));
        await tester.pumpAndSettle();

        for (final choice in terminalNewTabHarnesses) {
          expect(
            find.byKey(terminalNewTabHarnessKey(choice.harness)),
            findsOneWidget,
          );
        }
      },
    );
  });

  group('agent status', () {
    testWidgets('sheet rows: state dots, msg / kind subtitles, quiet idle', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'herdr', tabs: _agentTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();

      Color dotColor(String id) {
        final dot = tester.widget<AgentStatusDot>(
          find.byKey(terminalTabStatusDotKey(id)),
        );
        return dot.color;
      }

      const b = Brightness.dark;
      expect(dotColor('w'), agentStatusColor(AgentState.working, palette, b));
      expect(dotColor('b'), agentStatusColor(AgentState.blocked, palette, b));
      expect(dotColor('q'), agentStatusColor(AgentState.blocked, palette, b));
      expect(dotColor('d'), agentStatusColor(AgentState.done, palette, b));
      expect(dotColor('e'), agentStatusColor(AgentState.error, palette, b));
      // Idle and status-less rows stay calm: no dot, no subtitle.
      expect(find.byKey(terminalTabStatusDotKey('i')), findsNothing);
      expect(find.byKey(terminalTabStatusDotKey('n')), findsNothing);
      expect(find.text('napping'), findsNothing);

      Finder inRow(String id, String text) => find.descendant(
        of: find.byKey(terminalTabRowKey(id)),
        matching: find.text(text),
      );
      expect(inRow('w', 'Running tests'), findsOneWidget);
      expect(inRow('b', 'Allow git push?'), findsOneWidget);
      expect(inRow('q', 'Needs answer'), findsOneWidget);
      expect(inRow('e', 'Build failed'), findsOneWidget);
      // done without a msg: a dot and no subtitle.
      expect(
        find.descendant(
          of: find.byKey(terminalTabRowKey('d')),
          matching: find.byType(Text),
        ),
        findsOneWidget,
      );

      // A plain row keeps its 48px height; a subtitle row grows only a little.
      expect(tester.getSize(find.byKey(terminalTabRowKey('n'))).height, 48);
      expect(tester.getSize(find.byKey(terminalTabRowKey('i'))).height, 48);
      expect(
        tester.getSize(find.byKey(terminalTabRowKey('b'))).height,
        inInclusiveRange(48, 56),
      );
      expect(tester.takeException(), isNull);
    });

    testWidgets('zellij tabs without status render exactly as before', (
      tester,
    ) async {
      final session = _TabsController(muxer: 'zellij', tabs: _zellijTabs);
      addTearDown(session.dispose);
      await tester.pumpWidget(page(session));
      expect(find.byKey(terminalTabAlertDotKey), findsNothing);
      await tester.tap(find.byKey(terminalTabCountButtonKey));
      await tester.pumpAndSettle();
      expect(find.byType(AgentStatusDot), findsNothing);
      for (final id in const ['@1', '@2', '@3']) {
        expect(tester.getSize(find.byKey(terminalTabRowKey(id))).height, 48);
      }
    });

    test('agentStatusSubtitle fallbacks by kind', () {
      expect(agentStatusSubtitle(null), isNull);
      expect(
        agentStatusSubtitle(
          const AgentStatus(state: AgentState.idle, msg: 'x'),
        ),
        isNull,
      );
      expect(
        agentStatusSubtitle(const AgentStatus(state: AgentState.done)),
        isNull,
      );
      expect(
        agentStatusSubtitle(
          const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.permission,
          ),
        ),
        'Needs permission',
      );
      expect(
        agentStatusSubtitle(
          const AgentStatus(
            state: AgentState.blocked,
            kind: AgentBlockedKind.auth,
          ),
        ),
        'Needs sign-in',
      );
      expect(
        agentStatusSubtitle(const AgentStatus(state: AgentState.blocked)),
        'Needs input',
      );
      expect(
        agentStatusColor(AgentState.idle, AppPalette.tunn, Brightness.dark),
        isNull,
      );
    });
  });

  test('groupTerminalTabs keeps first-seen workspace order', () {
    final groups = groupTerminalTabs(_herdrTabs);
    expect(groups.map((group) => group.workspace), ['webapp', 'infra']);
    expect(groups.first.tabs.map((tab) => tab.id), ['1', '2']);
    expect(groupTerminalTabs(const []).single.tabs, isEmpty);
  });

  test('groupTerminalTabs takes the workspace label from its tabs', () {
    final groups = groupTerminalTabs(_labelledHerdrTabs);
    expect(groups.map((group) => (group.workspace, group.label)), [
      ('w1F', 'Web App'),
      ('w2F', 'Infra'),
      ('w3F', ''),
    ]);
    // The first tab that carries a label wins.
    final mixed = groupTerminalTabs(const [
      TerminalTab(id: '1', title: 'a', workspace: 'w1F'),
      TerminalTab(
        id: '2',
        title: 'b',
        workspace: 'w1F',
        workspaceLabel: 'later',
      ),
    ]);
    expect(mixed.single.label, 'later');
  });
}

const _zellijTabs = [
  TerminalTab(id: '@1', title: 'vim'),
  TerminalTab(id: '@2', title: 'zsh', active: true),
  TerminalTab(id: '@3', title: 'logs'),
];

const _herdrTabs = [
  TerminalTab(id: '1', title: 'agents', workspace: 'webapp'),
  TerminalTab(id: '3', title: 'deploy', workspace: 'infra', active: true),
  TerminalTab(id: '2', title: 'shell', workspace: 'webapp'),
];

/// herdr tabs whose workspaces carry human labels; `w3F` carries none, so its
/// header falls back to the opaque id.
const _labelledHerdrTabs = [
  TerminalTab(
    id: 'w1:t1',
    title: 'agents',
    workspace: 'w1F',
    workspaceLabel: 'Web App',
    active: true,
  ),
  TerminalTab(
    id: 'w2:t1',
    title: 'deploy',
    workspace: 'w2F',
    workspaceLabel: 'Infra',
  ),
  TerminalTab(id: 'w1:t2', title: 'shell', workspace: 'w1F'),
  TerminalTab(id: 'w3:t1', title: 'scratch', workspace: 'w3F'),
];

const _working = AgentStatus(state: AgentState.working, msg: 'Running tests');
const _blocked = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  msg: 'Allow git push?',
);

/// A herdr session with every agent state across its tabs; `b` is blocked in
/// the background.
const _agentTabs = [
  TerminalTab(id: 'w', title: 'claude', active: true, status: _working),
  TerminalTab(id: 'b', title: 'codex', status: _blocked),
  TerminalTab(
    id: 'q',
    title: 'amp',
    status: AgentStatus(
      state: AgentState.blocked,
      kind: AgentBlockedKind.question,
    ),
  ),
  TerminalTab(
    id: 'd',
    title: 'docs',
    status: AgentStatus(state: AgentState.done),
  ),
  TerminalTab(
    id: 'e',
    title: 'ci',
    status: AgentStatus(state: AgentState.error, msg: 'Build failed'),
  ),
  TerminalTab(
    id: 'i',
    title: 'idle',
    status: AgentStatus(state: AgentState.idle, msg: 'napping'),
  ),
  TerminalTab(id: 'n', title: 'shell'),
];

/// Working / done / idle only: nothing waits on the user.
const _quietTabs = [
  TerminalTab(id: '1', title: 'a', active: true),
  TerminalTab(id: '2', title: 'b', status: _working),
  TerminalTab(
    id: '3',
    title: 'c',
    status: AgentStatus(state: AgentState.done),
  ),
];

/// A controller whose muxer state the test sets directly; tab actions are
/// recorded and applied locally the way the node would.
class _TabsController extends TerminalSessionController {
  _TabsController({
    required String muxer,
    required List<TerminalTab> tabs,
    List<TermHarness> availableHarnesses = const [],
  }) : _muxerValue = muxer,
       _tabsValue = tabs,
       _availableHarnessesValue = availableHarnesses,
       super(
         host: buildHost('tabs'),
         repository: NoNetworkTerminalRepository(),
       );

  final String _muxerValue;
  List<TerminalTab> _tabsValue;
  final List<TermHarness> _availableHarnessesValue;
  final List<(TerminalTabAction, String?, String?, String?)> calls = [];

  @override
  bool get isConnected => true;

  @override
  String get muxer => _muxerValue;

  @override
  List<TerminalTab> get tabs => _tabsValue;

  @override
  List<TermHarness> get availableHarnesses => _availableHarnessesValue;

  @override
  bool get hasTabs => _muxerValue.isNotEmpty && _tabsValue.isNotEmpty;

  @override
  TerminalTab? get activeTab {
    for (final tab in _tabsValue) {
      if (tab.active) {
        return tab;
      }
    }
    return null;
  }

  /// Replaces the tab list the way a `TermState` update would, then notifies.
  void setTabs(List<TerminalTab> tabs) {
    _tabsValue = tabs;
    notifyListeners();
  }

  @override
  Future<bool> selectTab(String id) async {
    calls.add((TerminalTabAction.select, id, null, null));
    _tabsValue = [
      for (final tab in _tabsValue) tab.copyWith(active: tab.id == id),
    ];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> newTab({String? workspace, String? harness}) async {
    calls.add((TerminalTabAction.newTab, null, workspace, harness));
    return true;
  }

  @override
  Future<bool> closeTab(String id) async {
    calls.add((TerminalTabAction.close, id, null, null));
    _tabsValue = [
      for (final tab in _tabsValue)
        if (tab.id != id) tab,
    ];
    notifyListeners();
    return true;
  }

  @override
  Future<bool> selectAdjacentTab(int offset) async {
    final index = _tabsValue.indexWhere((tab) => tab.active);
    final target = (index + offset).clamp(0, _tabsValue.length - 1);
    if (target == index) {
      return false;
    }
    return selectTab(_tabsValue[target].id);
  }
}

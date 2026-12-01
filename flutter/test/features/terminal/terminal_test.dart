import 'dart:convert';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/snippets/domain/terminal_snippet.dart';
import 'package:conduit/features/terminal/data/secure_host_key_verifier.dart';
import 'package:conduit/features/terminal/data/ssh_client_factory.dart';
import 'package:conduit/features/terminal/domain/host_key_prompt.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/terminal_muxer.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/host_key_prompt_coordinator.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:conduit_vt/conduit_vt.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/test_doubles.dart';

void main() {
  group('TerminalSessionController', () {
    test('ignores a connection that completes after disconnect', () async {
      final repository = PendingTerminalRepository();
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('late'),
        repository: repository,
      );

      final connect = controller.connect();
      expect(controller.status, TerminalConnectionStatus.connecting);

      await controller.disconnect();
      repository.complete(session);
      await connect;

      expect(controller.status, TerminalConnectionStatus.disconnected);
      expect(session.closeCount, 1);

      controller.dispose();
    });

    test('sendModifierChord applies the armed modifier and consumes it', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('chord'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);
      await controller.connect();

      controller.keyboard.ctrl = true;
      controller.sendModifierChord('c');
      expect(session.sent.map(String.fromCharCodes), ['\x03']);
      expect(controller.keyboard.ctrl, isFalse);

      controller.keyboard.alt = true;
      controller.sendModifierChord('a');
      expect(session.sent.map(String.fromCharCodes).last, '\x1bA');
      expect(controller.keyboard.alt, isFalse);

      // A character with no chord encoding still sends as text, and the
      // modifier is consumed rather than sticking.
      controller.keyboard.ctrl = true;
      controller.sendModifierChord('1');
      expect(session.sent.map(String.fromCharCodes).last, '1');
      expect(controller.keyboard.ctrl, isFalse);
    });

    test('re-homes a roaming session when connectivity changes', () async {
      final session = FakeRoamingTerminalSession();
      final connectivity = FakeNetworkConnectivity();
      final controller = TerminalSessionController(
        host: buildHost('roam'),
        repository: ImmediateTerminalRepository(session),
        connectivity: connectivity,
      );

      await controller.connect();
      expect(controller.status, TerminalConnectionStatus.connected);

      connectivity.emit();
      await Future<void>.delayed(Duration.zero);
      expect(session.rehomeCount, 1);

      await controller.disconnect();
      connectivity.emit();
      await Future<void>.delayed(Duration.zero);
      expect(session.rehomeCount, 1);

      controller.dispose();
    });

    test('ignores connectivity changes for a non-roaming session', () async {
      final session = TrackableTerminalSession();
      final connectivity = FakeNetworkConnectivity();
      final controller = TerminalSessionController(
        host: buildHost('ssh'),
        repository: ImmediateTerminalRepository(session),
        connectivity: connectivity,
      );

      await controller.connect();
      connectivity.emit();
      await Future<void>.delayed(Duration.zero);

      expect(controller.status, TerminalConnectionStatus.connected);

      controller.dispose();
    });

    testWidgets('repeats held keyboard row navigation keys', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.arrowDown,
                    ),
                  ],
                ),
              ],
              globalSnippets: const [],
              fullscreen: false,
              onToggleFullscreen: () {},
              onEnterMuxerScrollMode: () {},
              onExitMuxerScrollMode: () {},
              muxer: null,
              muxerPrefixKey: MuxerPrefixKey.controlB,
              muxerScrollMode: false,
            ),
          ),
        ),
      );

      final key = find.byIcon(Icons.keyboard_arrow_down_rounded);
      final gesture = await tester.press(key);

      expect(controller.sentKeys, isEmpty);

      await tester.pump(const Duration(milliseconds: 249));
      expect(controller.sentKeys, isEmpty);

      await tester.pump(const Duration(milliseconds: 1));
      expect(controller.sentKeys, [TerminalKey.arrowDown]);

      await tester.pump(const Duration(milliseconds: 60));
      expect(controller.sentKeys, [
        TerminalKey.arrowDown,
        TerminalKey.arrowDown,
      ]);

      await gesture.up();
      await tester.pump(const Duration(milliseconds: 180));
      expect(controller.sentKeys, [
        TerminalKey.arrowDown,
        TerminalKey.arrowDown,
      ]);
    });

    testWidgets('does not send a keyboard row key while scrolling', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.control,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.controlC,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.controlD,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.tab,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.pageDown,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.arrowRight,
                    ),
                  ],
                ),
              ],
              globalSnippets: const [],
              fullscreen: false,
              onToggleFullscreen: () {},
              onEnterMuxerScrollMode: () {},
              onExitMuxerScrollMode: () {},
              muxer: null,
              muxerPrefixKey: MuxerPrefixKey.controlB,
              muxerScrollMode: false,
            ),
          ),
        ),
      );

      final gesture = await tester.startGesture(
        tester.getCenter(find.text('^C')),
      );
      await gesture.moveBy(const Offset(-60, 0));
      await tester.pump();
      await gesture.up();

      expect(controller.sentControlKeys, isEmpty);
      expect(controller.sentKeys, isEmpty);
      expect(controller.sentText, isEmpty);

      final toggleGesture = await tester.startGesture(
        tester.getCenter(find.text('Ctrl')),
      );
      await toggleGesture.moveBy(const Offset(-60, 0));
      await tester.pump();
      await toggleGesture.up();

      expect(controller.keyboard.ctrl, isFalse);
    });

    testWidgets('sizes keyboard row toggles to fit longer labels', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.control,
                    ),
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.compose,
                    ),
                  ],
                ),
              ],
              globalSnippets: const [],
              fullscreen: false,
              onToggleFullscreen: () {},
              onToggleCompose: () {},
              onEnterMuxerScrollMode: () {},
              onExitMuxerScrollMode: () {},
              muxer: null,
              muxerPrefixKey: MuxerPrefixKey.controlB,
              muxerScrollMode: false,
            ),
          ),
        ),
      );

      final controlKey = find.ancestor(
        of: find.text('Ctrl'),
        matching: find.byType(AnimatedContainer),
      );
      final composeKey = find.ancestor(
        of: find.text('Compose'),
        matching: find.byType(AnimatedContainer),
      );

      expect(tester.getSize(composeKey).width, greaterThan(50));
      expect(
        tester.getSize(composeKey).width,
        greaterThan(tester.getSize(controlKey).width),
      );
    });

    testWidgets('sends custom keyboard row items', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem(
                      id: 'custom:text',
                      kind: TerminalKeyboardItemKind.customText,
                      label: 'gs',
                      text: 'git status',
                      submit: true,
                    ),
                    TerminalKeyboardItem(
                      id: 'custom:ctrl',
                      kind: TerminalKeyboardItemKind.customControl,
                      label: 'C-a',
                      controlKey: 'A',
                    ),
                  ],
                ),
              ],
              globalSnippets: const [],
              fullscreen: false,
              onToggleFullscreen: () {},
              onEnterMuxerScrollMode: () {},
              onExitMuxerScrollMode: () {},
              muxer: null,
              muxerPrefixKey: MuxerPrefixKey.controlB,
              muxerScrollMode: false,
            ),
          ),
        ),
      );

      await tester.tap(find.text('gs'));
      await tester.tap(find.text('C-a'));

      expect(controller.sentText, ['git status\r']);
      expect(controller.sentControlKeys, [TerminalKey.keyA]);
    });

    testWidgets('snippets key sends the global snippets', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.snippets,
                    ),
                  ],
                ),
              ],
              globalSnippets: const [
                TerminalSnippet(
                  id: 'global-snippet',
                  label: 'Global ls',
                  text: 'ls -la',
                  submit: false,
                ),
              ],
              fullscreen: false,
              onToggleFullscreen: () {},
              onEnterMuxerScrollMode: () {},
              onExitMuxerScrollMode: () {},
              muxer: null,
              muxerPrefixKey: MuxerPrefixKey.controlB,
              muxerScrollMode: false,
            ),
          ),
        ),
      );

      await _openSnippetsMenu(tester);
      await tester.pumpAndSettle();
      await tester.tap(find.text('Global ls'));
      expect(controller.sentText, ['ls -la']);
    });

    Widget muxerBar(
      _RecordingTerminalSessionController controller,
      FocusNode focusNode,
      TerminalMuxer? muxer, {
      MuxerPrefixKey? prefix,
      bool scrollMode = false,
      VoidCallback? onEnter,
      VoidCallback? onExit,
    }) => MaterialApp(
      home: Scaffold(
        body: Column(
          children: [
            const Spacer(),
            TerminalKeyboardBar(
              controller: controller,
              focusNode: focusNode,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              rows: const [
                TerminalKeyboardRow(
                  items: [
                    TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
                    TerminalKeyboardItem.builtIn(TerminalKeyboardAction.muxer),
                    TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
                  ],
                ),
              ],
              globalSnippets: const [],
              fullscreen: false,
              onToggleFullscreen: () {},
              onEnterMuxerScrollMode: onEnter ?? () {},
              onExitMuxerScrollMode: onExit ?? () {},
              muxer: muxer,
              muxerPrefixKey: prefix,
              muxerScrollMode: scrollMode,
            ),
          ],
        ),
      ),
    );

    testWidgets('muxer key is hidden when the node advertises no muxer', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      Widget buildBar(bool withMuxerItem) => MaterialApp(
        home: Scaffold(
          body: TerminalKeyboardBar(
            controller: controller,
            focusNode: focusNode,
            palette: AppPalette.catppuccin,
            brightness: Brightness.dark,
            rows: [
              TerminalKeyboardRow(
                items: [
                  const TerminalKeyboardItem.builtIn(
                    TerminalKeyboardAction.escape,
                  ),
                  if (withMuxerItem)
                    const TerminalKeyboardItem.builtIn(
                      TerminalKeyboardAction.muxer,
                    ),
                  const TerminalKeyboardItem.builtIn(
                    TerminalKeyboardAction.control,
                  ),
                ],
              ),
            ],
            globalSnippets: const [],
            fullscreen: false,
            onToggleFullscreen: () {},
            onEnterMuxerScrollMode: () {},
            onExitMuxerScrollMode: () {},
            muxer: null,
            muxerPrefixKey: MuxerPrefixKey.controlB,
            muxerScrollMode: false,
          ),
        ),
      );

      await tester.pumpWidget(buildBar(false));
      final withoutItem = tester.getTopLeft(find.text('Ctrl')).dx;
      await tester.pumpWidget(buildBar(true));
      final withItem = tester.getTopLeft(find.text('Ctrl')).dx;

      // A null muxer renders nothing at all, so the item takes no space.
      expect(find.text('Muxer'), findsNothing);
      expect(find.text('Tmux'), findsNothing);
      expect(withItem, withoutItem);
    });

    testWidgets('muxer key opens a compact 2-column popover anchored above the '
        'keyboard bar', (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.herdr),
      );

      final escX = tester.getTopLeft(find.text('Esc')).dx;
      final muxerX = tester.getTopLeft(find.text('Herdr')).dx;
      final ctrlX = tester.getTopLeft(find.text('Ctrl')).dx;
      expect(muxerX, greaterThan(escX));
      expect(muxerX, lessThan(ctrlX));

      // Closed: the popover is not in the tree at all.
      expect(find.byKey(muxerPopoverKey), findsNothing);

      await tester.tap(find.text('Herdr'));
      await tester.pumpAndSettle();

      // The curated herdr set, exactly one tile per label.
      for (final label in const [
        'Prev tab',
        'Next tab',
        'New tab',
        'Workspaces',
        'Goto',
        'Zoom',
        'Scrollback',
      ]) {
        expect(find.text(label), findsOneWidget, reason: label);
      }
      for (final dropped in const [
        'Detach',
        'Split right',
        'Split down',
        'Toggle sidebar',
        'Pane left',
        'Send prefix',
      ]) {
        expect(find.text(dropped), findsNothing, reason: dropped);
      }

      // Two columns: a pair shares a row and the rows stack downwards.
      final prev = tester.getRect(find.text('Prev tab'));
      final next = tester.getRect(find.text('Next tab'));
      final newTab = tester.getRect(find.text('New tab'));
      expect((prev.center.dy - next.center.dy).abs(), lessThan(1.0));
      expect(prev.right, lessThan(next.left));
      expect(newTab.top, greaterThan(prev.bottom));

      // Anchored strictly above the keyboard bar and clamped inside the screen.
      final popover = tester.getRect(find.byKey(muxerPopoverKey));
      final bar = tester.getRect(find.byType(TerminalKeyboardBar));
      expect(popover.bottom, lessThanOrEqualTo(bar.top));
      expect(popover.left, greaterThanOrEqualTo(12.0));
      expect(popover.right, lessThanOrEqualTo(390.0 - 12.0));
      expect(popover.top, greaterThan(0.0));
      expect(popover.height, lessThan(230.0));
    });

    testWidgets('tapping outside the muxer popover dismisses it', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.tmux),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pumpAndSettle();
      expect(find.byKey(muxerPopoverKey), findsOneWidget);

      // Well above the panel: the scrim, not an action tile.
      await tester.tapAt(const Offset(20, 20));
      await tester.pumpAndSettle();

      expect(find.byKey(muxerPopoverKey), findsNothing);
      expect(controller.sentControlKeys, isEmpty);
      expect(controller.sentText, isEmpty);
    });

    testWidgets('Escape dismisses the muxer popover', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.tmux),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pumpAndSettle();
      expect(find.byKey(muxerPopoverKey), findsOneWidget);

      await tester.sendKeyEvent(LogicalKeyboardKey.escape);
      await tester.pumpAndSettle();

      expect(find.byKey(muxerPopoverKey), findsNothing);
      expect(controller.sentControlKeys, isEmpty);
    });

    testWidgets('the header prefix pill sends the prefix chord and dismisses', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.tmux),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pumpAndSettle();

      // tmux defaults to Ctrl+B, shown as `^B`.
      expect(find.text('^B'), findsOneWidget);
      await tester.tap(find.text('^B'));
      await tester.pumpAndSettle();

      expect(controller.sentControlKeys, [TerminalKey.keyB]);
      expect(controller.sentText, isEmpty);
      expect(find.byKey(muxerPopoverKey), findsNothing);

      // A pinned prefix key is what the pill shows and sends (screen is Ctrl+A).
      controller.sentControlKeys.clear();
      await tester.pumpWidget(
        muxerBar(
          controller,
          focusNode,
          TerminalMuxer.screen,
          prefix: MuxerPrefixKey.controlA,
        ),
      );
      await tester.tap(find.text('Screen'));
      await tester.pumpAndSettle();
      expect(find.text('^A'), findsOneWidget);
      await tester.tap(find.text('^A'));
      await tester.pumpAndSettle();
      expect(controller.sentControlKeys, [TerminalKey.keyA]);
      expect(controller.sentText, isEmpty);
    });

    testWidgets('the zellij popover has no prefix pill', (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.zellij),
      );
      await tester.tap(find.text('Zellij'));
      await tester.pumpAndSettle();

      expect(find.byKey(muxerPopoverKey), findsOneWidget);
      expect(find.text('^B'), findsNothing);
      expect(find.text('^A'), findsNothing);
      expect(find.text('Prev tab'), findsOneWidget);
    });

    testWidgets('long-pressing the muxer key sends the prefix', (tester) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      // tmux/herdr default to Ctrl+B and screen to Ctrl+A. A target may pin a
      // different key, but with none pinned the muxer's own default applies.
      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.tmux),
      );
      await tester.longPress(find.text('Tmux'));
      expect(controller.sentControlKeys, [TerminalKey.keyB]);
      // A long press never opens the popover.
      expect(find.byKey(muxerPopoverKey), findsNothing);

      controller.sentControlKeys.clear();
      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.herdr),
      );
      await tester.longPress(find.text('Herdr'));
      expect(controller.sentControlKeys, [TerminalKey.keyB]);

      controller.sentControlKeys.clear();
      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.screen),
      );
      await tester.longPress(find.text('Screen'));
      expect(controller.sentControlKeys, [TerminalKey.keyA]);

      // zellij has no single prefix: a long press is a harmless no-op.
      controller.sentControlKeys.clear();
      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.zellij),
      );
      await tester.longPress(find.text('Zellij'));
      expect(controller.sentControlKeys, isEmpty);
      expect(controller.sentText, isEmpty);
    });

    testWidgets('tmux actions send the prefix then the command character', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.tmux),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('New'));
      await tester.pumpAndSettle();

      expect(controller.sentControlKeys, [TerminalKey.keyB]);
      expect(controller.sentText, ['c']);
      // Selecting an action dismisses the popover.
      expect(find.byKey(muxerPopoverKey), findsNothing);
    });

    testWidgets('herdr actions send the prefix then the command character', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.herdr),
      );
      await tester.tap(find.text('Herdr'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Goto'));
      await tester.pumpAndSettle();

      expect(controller.sentControlKeys, [TerminalKey.keyB]);
      expect(controller.sentText, ['g']);
    });

    testWidgets('zellij actions send their own modal chord sequence', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(controller, focusNode, TerminalMuxer.zellij),
      );
      await tester.tap(find.text('Zellij'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Next tab'));
      await tester.pumpAndSettle();

      expect(controller.sentControlKeys, [TerminalKey.keyT]);
      expect(controller.sentText, ['l']);
      expect(controller.sentKeys, isEmpty);
    });

    testWidgets('screen actions send the configured prefix and a literal', (
      tester,
    ) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        muxerBar(
          controller,
          focusNode,
          TerminalMuxer.screen,
          prefix: MuxerPrefixKey.controlA,
        ),
      );
      await tester.tap(find.text('Screen'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Windows'));
      await tester.pumpAndSettle();

      expect(controller.sentControlKeys, [TerminalKey.keyA]);
      expect(controller.sentText, ['"']);
      expect(controller.sentKeys, isEmpty);
    });

    testWidgets('muxer key enters and exits scroll mode', (tester) async {
      tester.view.physicalSize = const Size(390, 844);
      tester.view.devicePixelRatio = 1.0;
      addTearDown(tester.view.reset);
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      var entered = false;
      var exited = false;
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      // Normal mode: the Scrollback tile enters scroll mode.
      await tester.pumpWidget(
        muxerBar(
          controller,
          focusNode,
          TerminalMuxer.tmux,
          onEnter: () => entered = true,
          onExit: () => exited = true,
        ),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pumpAndSettle();
      await tester.tap(find.text('Scrollback'));
      await tester.pumpAndSettle();
      expect(controller.sentControlKeys, [TerminalKey.keyB]);
      expect(controller.sentText, ['[']);
      expect(entered, isTrue);
      expect(find.byKey(muxerPopoverKey), findsNothing);

      controller.sentControlKeys.clear();
      controller.sentText.clear();

      // Scroll mode: tapping the key exits with the muxer's exit sequence.
      await tester.pumpWidget(
        muxerBar(
          controller,
          focusNode,
          TerminalMuxer.tmux,
          scrollMode: true,
          onEnter: () => entered = true,
          onExit: () => exited = true,
        ),
      );
      await tester.tap(find.text('Tmux'));
      await tester.pump();
      expect(controller.sentText, ['q']);
      expect(exited, isTrue);
      expect(find.byKey(muxerPopoverKey), findsNothing);
    });

    testWidgets('tmux scroll mode drags without visible overlay', (
      tester,
    ) async {
      final controller = _RecordingTerminalSessionController();
      final focusNode = FocusNode();
      addTearDown(focusNode.dispose);
      addTearDown(controller.dispose);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: TerminalSurface(
              session: controller,
              palette: AppPalette.catppuccin,
              brightness: Brightness.dark,
              fontFamily: 'monospace',
              fontSize: 14,
              onFontSizeChanged: (_) {},
              terminalMouseInput: false,
              focusNode: focusNode,
              muxerScrollMode: true,
              onExitMuxerScrollMode: () {},
            ),
          ),
        ),
      );

      expect(find.text('tmux scroll'), findsNothing);
      expect(find.text('Exit'), findsNothing);

      await tester.drag(find.byType(TerminalSurface), const Offset(0, 84));
      await tester.pump();

      expect(controller.sentKeys, isNotEmpty);
      expect(controller.sentKeys, everyElement(TerminalKey.arrowUp));
      expect(controller.sentKeys, isNot(contains(TerminalKey.pageUp)));
      expect(controller.sentKeys, isNot(contains(TerminalKey.pageDown)));

      await tester.pump(const Duration(milliseconds: 250));
    });

    test('keyboard input clears toggled row modifiers after one key', () {
      final handler = _RecordingInputHandler();
      final keyboard = TerminalKeyboardController(handler)..ctrl = true;
      final terminal = Terminal();

      final output = keyboard(
        TerminalKeyboardEvent(
          key: TerminalKey.keyC,
          shift: false,
          ctrl: false,
          alt: false,
          state: terminal,
          altBuffer: false,
          platform: TerminalTargetPlatform.unknown,
        ),
      );

      expect(output, 'ok');
      expect(handler.events.single.ctrl, isTrue);
      expect(keyboard.ctrl, isFalse);
    });

    test(
      'deduplicates iOS enter events delivered through two input paths',
      () async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        addTearDown(() => debugDefaultTargetPlatformOverride = null);

        final session = TrackableTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('ios-enter'),
          repository: ImmediateTerminalRepository(session),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        controller.sendKey(TerminalKey.enter);
        controller.sendKey(TerminalKey.enter);

        expect(session.sent.map(String.fromCharCodes), ['\r']);
      },
    );

    test(
      'deduplicates mixed iOS enter outputs from action and text input',
      () async {
        debugDefaultTargetPlatformOverride = TargetPlatform.iOS;
        addTearDown(() => debugDefaultTargetPlatformOverride = null);

        final session = TrackableTerminalSession();
        final controller = TerminalSessionController(
          host: buildHost('ios-mixed-enter'),
          repository: ImmediateTerminalRepository(session),
        );
        addTearDown(controller.dispose);

        await controller.connect();
        controller.sendKey(TerminalKey.enter);
        controller.sendText('\n');

        expect(session.sent.map(String.fromCharCodes), ['\r']);
      },
    );

    test('normalizes enter key output to the configured sequence', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('enter-sequence'),
        repository: ImmediateTerminalRepository(session),
        enterSequence: TerminalEnterSequence.crlf,
      );
      addTearDown(controller.dispose);

      await controller.connect();
      controller.sendKey(TerminalKey.enter);

      expect(session.sent.map(String.fromCharCodes), ['\r\n']);
    });

    test('normalizes raw LF enter output to the configured sequence', () async {
      final session = TrackableTerminalSession();
      final controller = TerminalSessionController(
        host: buildHost('enter-lf'),
        repository: ImmediateTerminalRepository(session),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      controller.sendText('\n');

      expect(session.sent.map(String.fromCharCodes), ['\r']);
    });
  });

  group('SshClientFactory bastion references', () {
    const jump = RoomTarget(
      id: 'jump',
      name: 'Jump',
      host: 'jump.example.com',
      port: 2222,
      username: 'jumper',
      privateKey: 'jump-key',
    );

    test('resolves a referenced machine and clears its own bastion', () {
      final factory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'jump' ? jump : null,
      );
      final target = buildHost('target').copyWith(bastionHostId: 'jump');

      final profile = factory.referencedBastionProfileForTesting(target);

      expect(profile?.host, 'jump.example.com');
      expect(profile?.port, 2222);
      expect(profile?.username, 'jumper');
      expect(profile?.bastionHostId, isEmpty);
      expect(profile?.hasBastion, isFalse);
    });

    test('throws when the referenced machine is missing', () {
      final factory = SshClientFactory(NoopVerifier());
      final target = buildHost('target').copyWith(bastionHostId: 'missing');

      expect(
        () => factory.referencedBastionProfileForTesting(target),
        throwsA(
          isA<AppFailure>().having(
            (failure) => failure.message,
            'message',
            contains('no longer available'),
          ),
        ),
      );
    });

    test('rejects self references', () {
      final selfFactory = SshClientFactory(
        NoopVerifier(),
        resolveBastionHost: (id) => id == 'target' ? buildHost('target') : null,
      );

      expect(
        () => selfFactory.referencedBastionProfileForTesting(
          buildHost('target').copyWith(bastionHostId: 'target'),
        ),
        throwsA(isA<AppFailure>()),
      );
    });

    test('returns null when no bastion machine is referenced', () {
      final factory = SshClientFactory(NoopVerifier());

      expect(
        factory.referencedBastionProfileForTesting(buildHost('target')),
        isNull,
      );
    });
  });

  group('SshClientFactory host key fingerprints', () {
    test('formats raw MD5 digest bytes as OpenSSH MD5 text', () {
      final factory = SshClientFactory(NoopVerifier());

      final fingerprint = factory.formatFingerprintForTesting(
        Uint8List.fromList([0x37, 0x9e, 0x7b, 0x91]),
      );

      expect(fingerprint, 'MD5:37:9e:7b:91');
    });

    test('passes through textual SHA256 fingerprints without hex encoding', () {
      final factory = SshClientFactory(NoopVerifier());

      final fingerprint = factory.formatFingerprintForTesting(
        Uint8List.fromList(utf8.encode('SHA256:abc')),
      );

      expect(fingerprint, 'SHA256:abc');
    });
  });

  group('SecureHostKeyVerifier', () {
    test('first connection prompts and trusts on accept', () async {
      final storage = MemoryKvStore();
      final prompt = StubPrompt(decision: HostKeyDecision.trust);
      final verifier = SecureHostKeyVerifier(storage, prompt);

      final ok = await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );

      expect(ok, isTrue);
      expect(prompt.calls, 1);
      expect(await verifier.loadTrustedKeys(), hasLength(1));
    });

    test('first connection rejected does not persist', () async {
      final storage = MemoryKvStore();
      final prompt = StubPrompt(decision: HostKeyDecision.reject);
      final verifier = SecureHostKeyVerifier(storage, prompt);

      final ok = await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );

      expect(ok, isFalse);
      expect(await verifier.loadTrustedKeys(), isEmpty);
    });

    test('matching key returns true without prompting', () async {
      final storage = MemoryKvStore();
      final prompt = StubPrompt(decision: HostKeyDecision.trust);
      final verifier = SecureHostKeyVerifier(storage, prompt);
      await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );
      prompt.calls = 0;

      final ok = await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );

      expect(ok, isTrue);
      expect(prompt.calls, 0);
    });

    test('mismatch prompts; reject leaves prior key intact', () async {
      final storage = MemoryKvStore();
      final accept = StubPrompt(decision: HostKeyDecision.trust);
      final verifier1 = SecureHostKeyVerifier(storage, accept);
      await verifier1.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );

      final reject = StubPrompt(decision: HostKeyDecision.reject);
      final verifier2 = SecureHostKeyVerifier(storage, reject);
      final ok = await verifier2.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:bb',
      );

      expect(ok, isFalse);
      expect(reject.calls, 1);
      final stored = await verifier2.loadTrustedKeys();
      expect(stored.single.fingerprint, 'MD5:aa');
    });

    test('mismatch accept replaces the stored fingerprint', () async {
      final storage = MemoryKvStore();
      final accept = StubPrompt(decision: HostKeyDecision.trust);
      final verifier = SecureHostKeyVerifier(storage, accept);
      await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:aa',
      );

      final ok = await verifier.verify(
        host: 'a',
        port: 22,
        type: 'ssh-rsa',
        fingerprint: 'MD5:bb',
      );

      expect(ok, isTrue);
      final stored = await verifier.loadTrustedKeys();
      expect(stored, hasLength(1));
      expect(stored.single.fingerprint, 'MD5:bb');
    });

    test(
      'loadTrustedKeys repairs fingerprints polluted by SHA256 text bytes',
      () async {
        final storage = MemoryKvStore();
        final verifier = SecureHostKeyVerifier(
          storage,
          StubPrompt(decision: HostKeyDecision.trust),
        );
        await storage.write(
          'tunn.trusted_host_keys.v1',
          jsonEncode([
            HostKeyRecord(
              host: 'bad',
              port: 22,
              type: 'ssh-ed25519',
              fingerprint: 'MD5:53:48:41:32:35:36:3a:61:62:63',
              trustedAt: DateTime.fromMillisecondsSinceEpoch(0),
            ).toJson(),
            HostKeyRecord(
              host: 'good',
              port: 22,
              type: 'ssh-ed25519',
              fingerprint: 'MD5:37:9e:7b:91',
              trustedAt: DateTime.fromMillisecondsSinceEpoch(0),
            ).toJson(),
          ]),
        );

        final records = await verifier.loadTrustedKeys();

        expect(records, hasLength(1));
        expect(records.single.host, 'good');
        final persisted =
            jsonDecode((await storage.read('tunn.trusted_host_keys.v1'))!)
                as List<Object?>;
        expect(persisted, hasLength(1));
      },
    );

    test(
      'polluted stored fingerprint reconnect prompts as first trust',
      () async {
        final storage = MemoryKvStore();
        await storage.write(
          'tunn.trusted_host_keys.v1',
          jsonEncode([
            HostKeyRecord(
              host: 'a',
              port: 22,
              type: 'ssh-ed25519',
              fingerprint: 'MD5:53:48:41:32:35:36:3a:61:62:63',
              trustedAt: DateTime.fromMillisecondsSinceEpoch(0),
            ).toJson(),
          ]),
        );
        final prompt = CapturingPrompt(decision: HostKeyDecision.reject);
        final verifier = SecureHostKeyVerifier(storage, prompt);

        final ok = await verifier.verify(
          host: 'a',
          port: 22,
          type: 'ssh-ed25519',
          fingerprint: 'MD5:37:9e:7b:91',
        );

        expect(ok, isFalse);
        expect(prompt.requests.single.kind, HostKeyPromptKind.firstTrust);
        expect(prompt.requests.single.existing, isNull);
      },
    );
  });

  group('HostKeyPromptCoordinator', () {
    test('queues requests and resolves them in order', () async {
      final coordinator = HostKeyPromptCoordinator();
      final r1 = request('a');
      final r2 = request('b');
      final f1 = coordinator.request(r1);
      final f2 = coordinator.request(r2);

      expect(coordinator.current, same(r1));
      coordinator.resolve(r1, HostKeyDecision.trust);
      expect(await f1, HostKeyDecision.trust);
      expect(coordinator.current, same(r2));
      coordinator.resolve(r2, HostKeyDecision.reject);
      expect(await f2, HostKeyDecision.reject);
      expect(coordinator.current, isNull);
    });

    test('dispose rejects pending prompts', () async {
      final coordinator = HostKeyPromptCoordinator();
      final pending = coordinator.request(request('x'));
      coordinator.dispose();
      expect(await pending, HostKeyDecision.reject);
    });

    test(
      'rejectAll rejects queued prompts and clears current prompt',
      () async {
        final coordinator = HostKeyPromptCoordinator();
        final first = coordinator.request(request('x'));
        final second = coordinator.request(request('y'));

        coordinator.rejectAll();

        expect(await first, HostKeyDecision.reject);
        expect(await second, HostKeyDecision.reject);
        expect(coordinator.current, isNull);
      },
    );
  });

  group('live tunnel route', () {
    test('the controller surfaces the session route and clears it on close',
        () async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
      );
      final controller = TerminalSessionController(
        host: buildHost('route'),
        repository: ImmediateTerminalRepository(
          TrackableTerminalSession(tunnelRoute: route),
        ),
      );
      addTearDown(controller.dispose);

      await controller.connect();
      expect(controller.tunnelRoute?.kind, TunnelRouteKind.relay);

      var notifications = 0;
      controller.addListener(() => notifications += 1);
      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 9),
      );
      expect(controller.tunnelRoute?.kind, TunnelRouteKind.direct);
      expect(controller.tunnelRoute?.rtt, const Duration(milliseconds: 9));
      expect(notifications, 1);

      await controller.disconnect();
      expect(controller.tunnelRoute, isNull);
      route.dispose();
    });

    test('tunnelRouteLabel maps every kind and appends the RTT', () {
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.direct, rtt: Duration(milliseconds: 12)),
        ),
        'Direct · 12ms',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.directWan, rtt: Duration.zero),
        ),
        'Direct',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.peerRelay, rtt: Duration(milliseconds: 20)),
        ),
        'Peer relay · 20ms',
      );
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
        ),
        'Relay',
      );
      // An unknown future kind is shown verbatim rather than hidden.
      expect(
        tunnelRouteLabel(
          const TunnelRoute(kind: 'quantum', rtt: Duration.zero),
        ),
        'quantum',
      );
    });

    testWidgets('the header chip updates in place when the route changes',
        (tester) async {
      final route = ValueNotifier<TunnelRoute?>(
        const TunnelRoute(kind: TunnelRouteKind.relay, rtt: Duration.zero),
      );
      final controller = TerminalSessionController(
        host: buildHost('chip'),
        repository: ImmediateTerminalRepository(
          TrackableTerminalSession(tunnelRoute: route),
        ),
      );
      addTearDown(controller.dispose);
      // connect() awaits the session's subscriptions, which the widget-test
      // fake-async zone does not drive; runAsync runs it on the real loop (the
      // same pattern terminal_upload_test.dart uses).
      await tester.runAsync(controller.connect);

      await tester.pumpWidget(
        MaterialApp(
          home: Scaffold(
            body: ListenableBuilder(
              listenable: controller,
              builder: (context, _) => TerminalHeader(
                session: controller,
                palette: AppPalette.catppuccin,
                brightness: Brightness.dark,
                onBack: () {},
              ),
            ),
          ),
        ),
      );
      expect(find.text('Relay'), findsOneWidget);

      route.value = const TunnelRoute(
        kind: TunnelRouteKind.direct,
        rtt: Duration(milliseconds: 12),
      );
      await tester.pump();
      expect(find.text('Direct · 12ms'), findsOneWidget);
      expect(find.text('Relay'), findsNothing);

      route.dispose();
    });
  });
}

class _RecordingTerminalSessionController extends TerminalSessionController {
  _RecordingTerminalSessionController({RoomTarget? host})
    : super(
        host: host ?? buildHost('repeat'),
        repository: NoNetworkTerminalRepository(),
      );

  final List<TerminalKey> sentKeys = <TerminalKey>[];
  final List<TerminalKey> sentControlKeys = <TerminalKey>[];
  final List<String> sentText = <String>[];

  @override
  void sendKey(TerminalKey key) {
    sentKeys.add(key);
    keyboard.clearModifiers();
  }

  @override
  void sendControl(TerminalKey key) {
    sentControlKeys.add(key);
    keyboard.clearModifiers();
  }

  @override
  void sendText(String text) {
    sentText.add(text);
    keyboard.clearModifiers();
  }
}

class _RecordingInputHandler extends TerminalInputHandler {
  final List<TerminalKeyboardEvent> events = <TerminalKeyboardEvent>[];

  @override
  String? call(TerminalKeyboardEvent event) {
    events.add(event);
    return 'ok';
  }
}

Finder _snippetsMenuButton() {
  return find.byWidgetPredicate(
    (widget) => widget is PopupMenuButton && widget.tooltip == 'Snippets',
  );
}

Future<void> _openSnippetsMenu(WidgetTester tester) async {
  final dynamic state = tester.state(_snippetsMenuButton());
  // ignore: avoid_dynamic_calls
  state.showButtonMenu();
  await tester.pumpAndSettle();
}

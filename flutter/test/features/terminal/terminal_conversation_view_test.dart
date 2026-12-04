import 'dart:async';
import 'dart:io';

import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/core/theme/terminal_appearance.dart';
import 'package:conduit/core/theme/theme_controller.dart';
import 'package:conduit/core/theme/theme_preferences_repository.dart';
import 'package:conduit/features/sftp/domain/sftp_session.dart';
import 'package:conduit/features/terminal/domain/conversation.dart';
import 'package:conduit/features/terminal/domain/node_status.dart';
import 'package:conduit/features/terminal/domain/ssh_session_aux.dart';
import 'package:conduit/features/terminal/domain/ssh_terminal_session.dart';
import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:conduit/features/terminal/presentation/terminal_keyboard_bar.dart';
import 'package:conduit/features/terminal/presentation/terminal_page.dart';
import 'package:conduit/features/terminal/presentation/terminal_session_controller.dart';
import 'package:conduit/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_conversation_view.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_header.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:conduit/features/terminal/presentation/widgets/terminal_tab_selector.dart';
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

const _m1 = ConversationMessage(
  id: 'm1',
  role: ConversationRole.user,
  text: 'Fix the test',
  ts: 1733100000,
);
const _m2 = ConversationMessage(
  id: 'm2',
  role: ConversationRole.assistant,
  text: 'Fixed in `foo_test.go`.',
  thinking: 'Checked line 42...',
  ts: 1733100012,
);
const _m3 = ConversationMessage(
  id: 'm3',
  role: ConversationRole.assistant,
  text: 'All green.',
);

/// One multi-step turn as the node now sends it: a step per text-bearing
/// fragment, each carrying the tool calls that led to it.
const _step1 = ConversationMessage(
  id: 's1',
  role: ConversationRole.assistant,
  text: 'Let me check the parser.',
  toolCalls: 1,
);
const _step2 = ConversationMessage(
  id: 's2',
  role: ConversationRole.assistant,
  text: 'Found it: the cursor never rewinds.',
  thinking: 'The loop re-reads the same offset.',
  toolCalls: 3,
);

/// Goldens are rendered on Linux (the host the gate runs on); other hosts
/// rasterise text differently, so they skip the pixel comparison.
final bool _goldenHost = Platform.isLinux;

const _blocked = AgentStatus(
  state: AgentState.blocked,
  kind: AgentBlockedKind.permission,
  msg: 'Allow git push?',
);

/// A conversation several screens tall: [count] alternating messages `c0`…
List<ConversationMessage> _longConversation(int count) => [
  for (var i = 0; i < count; i++)
    ConversationMessage(
      id: 'c$i',
      role: i.isEven ? ConversationRole.user : ConversationRole.assistant,
      text:
          'Message $i: a few lines of prose so the list runs long enough to '
          'scroll several screens on a phone.',
    ),
];

String _composerText(WidgetTester tester) => tester
    .widget<TextField>(find.byKey(conversationComposerFieldKey))
    .controller!
    .text;

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();
  WakelockPlusPlatformInterface.instance = _NoopWakelock();

  /// Pumps a [TerminalPage] over one [_ChatSession] at a phone size and
  /// returns its controller. The caller must [_finish] the test.
  ///
  /// The Appearance preference is pinned to the terminal: these tests drive the
  /// Chat view through the header toggle, so the session must not open in it.
  Future<(TerminalWorkspaceController, TerminalSessionController)> pumpPage(
    WidgetTester tester,
    _ChatSession session, {
    Brightness brightness = Brightness.light,
  }) async {
    tester.view.physicalSize = const Size(390 * 3, 844 * 3);
    tester.view.devicePixelRatio = 3.0;
    addTearDown(tester.view.reset);
    final themeController = ThemeController(
      InMemoryThemePreferences(
        const ThemePreferences(
          themeMode: ThemeMode.system,
          palette: AppPalette.catppuccin,
          defaultView: DefaultView.terminal,
        ),
      ),
    );
    await themeController.load();
    final workspace = TerminalWorkspaceController(
      ImmediateTerminalRepository(session),
    );
    final controller = workspace.open(buildHost('chat'));
    await tester.pumpWidget(
      MaterialApp(
        theme: brightness == Brightness.dark
            ? ThemeData(brightness: Brightness.dark)
            : null,
        home: TerminalPage(
          workspace: workspace,
          themeController: themeController,
          sftpRepository: NoNetworkSftpRepository(),
          uploadManifestRepository: InMemoryUploadManifest(),
        ),
      ),
    );
    // Build, connect after the first frame, then land the first state poll.
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 50));
    await tester.pump(const Duration(milliseconds: 50));
    return (workspace, controller);
  }

  /// Unmounts the page and disposes the workspace so no poll timer outlives
  /// the test.
  Future<void> finish(
    WidgetTester tester,
    TerminalWorkspaceController workspace,
  ) async {
    await tester.pumpWidget(const SizedBox());
    workspace.dispose();
    await tester.pump();
  }

  Future<void> openChat(WidgetTester tester) async {
    await tester.tap(find.byKey(terminalChatToggleKey));
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 50));
    await tester.pump(const Duration(milliseconds: 250));
  }

  /// Pumps past a `Thinking` reveal: the frame that lays the body out, the
  /// frame its height is read on, then the 180 ms it takes to open or shut.
  Future<void> pumpReveal(WidgetTester tester) async {
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 200));
    await tester.pump(const Duration(milliseconds: 200));
  }

  testWidgets('a working agent shows the dot inside the message field', (
    tester,
  ) async {
    final session = _ChatSession()
      ..harness = 'claude'
      ..conversation = [_m1]
      ..conversationStatus = const AgentStatus(state: AgentState.working);
    final (workspace, _) = await pumpPage(tester, session);
    await openChat(tester);

    final dot = find.byKey(conversationWorkingKey);
    expect(dot, findsOneWidget);
    // The indicator is the dot alone: no dedicated working row and no label.
    expect(find.byKey(conversationComposerNoteKey), findsNothing);
    expect(find.text('Working…'), findsNothing);
    final fieldRect = tester.getRect(find.byKey(conversationComposerFieldKey));
    final dotRect = tester.getRect(dot);
    // Inside the field's own box, hugging its trailing edge and centred on
    // the one-line text.
    expect(dotRect.left, greaterThan(fieldRect.left));
    expect(dotRect.right, lessThan(fieldRect.right));
    expect(fieldRect.right - dotRect.right, lessThan(20));
    expect((dotRect.center.dy - fieldRect.center.dy).abs(), lessThan(2));
    await finish(tester, workspace);
  });

  testWidgets('working keeps the composer height and the reading position', (
    tester,
  ) async {
    final session = _ChatSession()
      ..harness = 'claude'
      ..conversation = _longConversation(30)
      ..conversationStatus = const AgentStatus(state: AgentState.idle);
    final (workspace, _) = await pumpPage(tester, session);
    await openChat(tester);

    final field = find.byKey(conversationComposerFieldKey);
    final newest = find.byKey(conversationMessageKey('c29'));
    final idleField = tester.getRect(field);
    final idleNewest = tester.getRect(newest);
    expect(
      find.descendant(
        of: find.byKey(terminalConversationViewKey),
        matching: find.byType(AgentStatusDot),
      ),
      findsNothing,
    );

    session.conversationStatus = const AgentStatus(state: AgentState.working);
    await tester.pump(const Duration(seconds: 2));
    await tester.pump();

    expect(find.byKey(conversationWorkingKey), findsOneWidget);
    expect(tester.getRect(field), idleField);
    expect(tester.getRect(newest), idleNewest);

    session.conversationStatus = const AgentStatus(state: AgentState.idle);
    await tester.pump(const Duration(seconds: 2));
    await tester.pump();
    expect(find.byKey(conversationWorkingKey), findsNothing);
    expect(tester.getRect(field), idleField);
    expect(tester.getRect(newest), idleNewest);
    await finish(tester, workspace);
  });

  testWidgets('the composer bar is frozen across every asynchronous state', (
    tester,
  ) async {
    List<TerminalTab> tabs(int count, {AgentStatus? background}) => [
      const TerminalTab(
        id: 'a',
        title: 'claude',
        active: true,
        harness: 'claude',
      ),
      for (var i = 1; i < count; i++)
        TerminalTab(
          id: 't$i',
          title: 'tab $i',
          status: i == 1 ? background : null,
        ),
    ];
    final session = _ChatSession()
      ..muxer = 'herdr'
      ..tabs = tabs(2)
      ..conversation = [_m1, _m2]
      ..conversationStatus = const AgentStatus(state: AgentState.idle);
    final (workspace, _) = await pumpPage(tester, session);
    await tester.pump(const Duration(seconds: 3));
    await openChat(tester);

    final bar = find.byKey(conversationComposerKey);
    final capsule = find.byKey(conversationComposerCapsuleKey);
    final fieldKey = find.byKey(conversationComposerFieldKey);
    final send = find.byKey(conversationSendKey);
    final tabsButton = find.descendant(
      of: find.byKey(terminalConversationViewKey),
      matching: find.byKey(terminalTabCountButtonKey),
    );
    ({Rect bar, Rect capsule, Rect field, Rect send, Rect tabs}) measure() => (
      bar: tester.getRect(bar),
      capsule: tester.getRect(capsule),
      field: tester.getRect(fieldKey),
      send: tester.getRect(send),
      tabs: tester.getRect(tabsButton),
    );
    Future<void> poll() async {
      await tester.pump(const Duration(seconds: 3));
      await tester.pump();
    }

    final idle = measure();
    // The `[N]` keeps a 44pt hit target.
    expect(idle.tabs.height, greaterThanOrEqualTo(44));
    expect(idle.tabs.width, greaterThanOrEqualTo(44));
    expect(idle.send.height, greaterThanOrEqualTo(44));

    void expectFrozen(String state) {
      final now = measure();
      expect(now.bar, idle.bar, reason: '$state: bar');
      expect(now.capsule, idle.capsule, reason: '$state: capsule');
      expect(now.field, idle.field, reason: '$state: field');
      expect(now.send, idle.send, reason: '$state: send');
      expect(now.tabs, idle.tabs, reason: '$state: [N]');
    }

    session.conversationStatus = const AgentStatus(state: AgentState.working);
    await poll();
    expect(find.byKey(conversationWorkingKey), findsOneWidget);
    expectFrozen('working');

    session.conversationStatus = _blocked;
    await poll();
    expect(find.byKey(conversationBlockedBannerKey), findsOneWidget);
    expect(find.byKey(conversationComposerKey), findsNothing);
    expect(tabsButton, findsOneWidget);

    session.conversationStatus = const AgentStatus(
      state: AgentState.error,
      msg: 'Build failed',
    );
    await poll();
    expect(find.byKey(conversationBlockedBannerKey), findsNothing);
    expectFrozen('error');

    session
      ..conversationStatus = const AgentStatus(state: AgentState.idle)
      ..tabs = tabs(2, background: _blocked);
    await poll();
    expect(find.byKey(terminalTabAlertDotKey), findsWidgets);
    expectFrozen('blocked-tab');

    session.tabs = tabs(12);
    await poll();
    expect(
      find.descendant(of: tabsButton, matching: find.text('12')),
      findsOne,
    );
    expectFrozen('12 tabs');

    session.tabs = tabs(1);
    await poll();
    expect(find.descendant(of: tabsButton, matching: find.text('1')), findsOne);
    expectFrozen('1 tab');

    // A refused send: a one-line draft, so the only thing under test is the
    // refusal (the reader's own multi-line draft is the one thing allowed to
    // grow the capsule — the test font is wide, so keep it short).
    session.refuseSend = 'agent is busy';
    await tester.enterText(fieldKey, 'Go on');
    await tester.pump();
    expectFrozen('draft');
    await tester.tap(send);
    await tester.pump();
    await tester.pump();
    expect(
      find.descendant(
        of: find.byKey(conversationComposerNoteKey),
        matching: find.text('agent is busy'),
      ),
      findsOneWidget,
    );
    // On a refused send, the inline error row appears above the capsule while
    // the bottom-anchored capsule, field, send button and `[N]` keep their
    // exact rects.
    final onError = measure();
    expect(onError.capsule, idle.capsule, reason: 'send-error: capsule');
    expect(onError.field, idle.field, reason: 'send-error: field');
    expect(onError.send, idle.send, reason: 'send-error: send');
    expect(onError.tabs, idle.tabs, reason: 'send-error: tabs');
    expect(onError.bar.height, greaterThan(idle.bar.height));
    await finish(tester, workspace);
  });

  group('header toggle', () {
    testWidgets('hidden without a harness, shown with one, same height', (
      tester,
    ) async {
      final session = _ChatSession();
      final (workspace, controller) = await pumpPage(tester, session);
      expect(controller.activeHarness, isEmpty);
      expect(find.byKey(terminalChatToggleKey), findsNothing);
      final before = tester.getSize(find.byType(TerminalHeader)).height;

      session.harness = 'claude';
      await tester.pump(const Duration(seconds: 3));
      expect(controller.activeHarness, 'claude');
      expect(find.byKey(terminalChatToggleKey), findsOneWidget);
      expect(find.byTooltip('Chat'), findsOneWidget);
      // Zero extra rows: the header keeps its height and the icon sits in the
      // 40px action row beside Files.
      expect(tester.getSize(find.byType(TerminalHeader)).height, before);
      final toggle = tester.getRect(find.byKey(terminalChatToggleKey));
      final files = tester.getRect(find.byTooltip('Files'));
      expect(toggle.center.dy, files.center.dy);
      expect(toggle.size, const Size(40, 40));
      // Nothing polls the conversation while the terminal is showing.
      expect(session.fetches, isEmpty);
      await finish(tester, workspace);
    });

    testWidgets('the chat-state icon is nudged down to sit optically centred', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, _) = await pumpPage(tester, session);

      final toggle = find.byKey(terminalChatToggleKey);
      final frame = find.byKey(terminalChatToggleFrameKey);
      expect(find.byTooltip('Chat'), findsOneWidget);
      final bubble = find.descendant(
        of: toggle,
        matching: find.byIcon(Icons.chat_bubble_outline_rounded),
      );
      expect(bubble, findsOneWidget);
      // The frame is centred in the 40x40 button; the bubble glyph is drawn
      // ~1px below the frame's centre, so its optical mass sits in the middle
      // of the outline (the terminal glyph is already centred).
      expect(
        tester.getRect(frame).center - tester.getRect(toggle).center,
        Offset.zero,
      );
      expect(
        tester.getRect(bubble).center.dy - tester.getRect(frame).center.dy,
        closeTo(1, 0.01),
      );

      // The header no longer spends one of its actions on a tools menu.
      expect(find.byIcon(Icons.more_horiz_rounded), findsNothing);
      expect(find.byTooltip('Tools'), findsNothing);

      // Switching to the Chat view swaps in the terminal glyph, unoffset.
      await openChat(tester);
      final terminalGlyph = find.descendant(
        of: toggle,
        matching: find.byIcon(Icons.terminal_rounded),
      );
      expect(terminalGlyph, findsOneWidget);
      expect(
        tester.getRect(terminalGlyph).center.dy -
            tester.getRect(frame).center.dy,
        closeTo(0, 0.01),
      );

      await finish(tester, workspace);
    });

    for (final brightness in Brightness.values) {
      testWidgets('is an outlined frame, unlike Input line and Files '
          '(${brightness.name})', (tester) async {
        final session = _ChatSession()
          ..harness = 'claude'
          ..conversation = [_m1, _m2];
        final (workspace, _) = await pumpPage(
          tester,
          session,
          brightness: brightness,
        );
        const palette = AppPalette.catppuccin;
        final header = find.byType(TerminalHeader);
        final height = tester.getSize(header).height;
        expect(tester.widget<TerminalHeader>(header).brightness, brightness);

        BoxDecoration frameDecoration() =>
            tester
                    .widget<Container>(find.byKey(terminalChatToggleFrameKey))
                    .decoration!
                as BoxDecoration;

        void expectFramed({required Color border}) {
          final toggle = tester.getRect(find.byKey(terminalChatToggleKey));
          final frame = tester.getRect(find.byKey(terminalChatToggleFrameKey));
          expect(toggle.size, const Size(40, 40));
          expect(frame.size, const Size(32, 30));
          expect(frame.center, toggle.center);
          final decoration = frameDecoration();
          expect(decoration.color, isNotNull);
          expect(decoration.color!.a, 1.0);
          expect(decoration.color, isNot(palette.canvasFor(brightness)));
          expect(decoration.borderRadius, BorderRadius.circular(8));
          final side = (decoration.border! as Border).top;
          expect(side.width, greaterThan(0));
          expect(side.color, border);
          expect(tester.getSize(header).height, height);
        }

        // Terminal state: a neutral elevated surface with the palette border.
        expectFramed(border: palette.borderFor(brightness));
        expect(frameDecoration().color, palette.panelElevatedFor(brightness));

        // Files (and Input line, when shown) stay bare icon buttons: nothing
        // decorated inside them.
        for (final tooltip in ['Files', 'Input line']) {
          final button = find.ancestor(
            of: find.byTooltip(tooltip),
            matching: find.byType(IconButton),
          );
          if (button.evaluate().isEmpty) continue;
          final boxes = find.descendant(
            of: button.first,
            matching: find.byWidgetPredicate(
              (w) => w is Container && w.decoration != null,
            ),
          );
          expect(boxes, findsNothing, reason: '$tooltip must stay unframed');
        }
        expect(find.byTooltip('Files'), findsOneWidget);

        // Chat state: the frame stays, tinted with the accent.
        await openChat(tester);
        expect(find.byTooltip('Terminal'), findsOneWidget);
        expectFramed(border: palette.accentFor(brightness));
        expect(
          frameDecoration().color,
          isNot(palette.panelElevatedFor(brightness)),
        );

        await finish(tester, workspace);
      });
    }

    testWidgets('follows the focused tab on a muxer', (tester) async {
      final session = _ChatSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: 'a', title: 'agent', harness: 'codex'),
          TerminalTab(id: 'b', title: 'shell', active: true),
        ];
      final (workspace, controller) = await pumpPage(tester, session);
      expect(controller.activeHarness, isEmpty);
      expect(find.byKey(terminalChatToggleKey), findsNothing);

      await controller.selectTab('a');
      await tester.pump();
      expect(controller.activeHarness, 'codex');
      expect(find.byKey(terminalChatToggleKey), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('switches views without touching the session', (tester) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);

      await openChat(tester);
      expect(controller.isChatView, isTrue);
      expect(controller.isPollingConversation, isTrue);
      expect(find.byKey(terminalConversationViewKey), findsOneWidget);
      expect(find.byTooltip('Terminal'), findsOneWidget);
      // The terminal stays mounted underneath: same surface, no reconnect,
      // no resize.
      expect(find.byType(TerminalSurface), findsOneWidget);
      expect(find.byType(TerminalKeyboardBar), findsOneWidget);
      expect(session.closed, isFalse);
      final resizes = session.resizes;

      await tester.tap(find.byKey(terminalChatToggleKey));
      await tester.pump();
      expect(controller.isChatView, isFalse);
      expect(find.byKey(terminalConversationViewKey), findsNothing);
      expect(controller.isConnected, isTrue);
      expect(session.resizes, resizes);

      // Polling stopped with the view.
      expect(controller.isPollingConversation, isFalse);
      final fetches = session.fetches.length;
      await tester.pump(const Duration(seconds: 5));
      expect(session.fetches.length, fetches);
      await finish(tester, workspace);
    });
  });

  group('conversation view', () {
    testWidgets('renders user / assistant prose, collapsed thinking', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      // The first fetch is a fresh one: no cursor, no session.
      expect(session.fetches.first, ('w1:t1', '', ''));

      // No top bar: the first bubble starts at the very top of the Chat view.
      final view = tester.getRect(find.byKey(terminalConversationViewKey));
      final firstBubble = tester.getRect(
        find.byKey(conversationMessageKey('m1')),
      );
      expect(firstBubble.top - view.top, lessThan(20));
      expect(find.text('Fix the test'), findsOneWidget);
      // Markdown: the inline code span loses its backticks.
      expect(find.text('Fixed in foo_test.go.'), findsOneWidget);
      expect(find.textContaining('`'), findsNothing);
      // The user bubble sits right, the assistant reply spans the width.
      final user = tester.getRect(find.byKey(conversationMessageKey('m1')));
      final assistant = tester.getRect(
        find.byKey(conversationMessageKey('m2')),
      );
      expect(user.right, greaterThan(assistant.center.dx));
      expect(user.left, greaterThan(assistant.left));

      // Thinking is collapsed to a one-line toggle.
      expect(find.byKey(conversationThinkingToggleKey('m2')), findsOneWidget);
      expect(find.text('Thinking'), findsOneWidget);
      expect(find.text('Thought'), findsNothing);
      expect(find.byKey(conversationThinkingBodyKey('m2')), findsNothing);
      expect(find.text('Checked line 42...'), findsNothing);

      await tester.tap(find.byKey(conversationThinkingToggleKey('m2')));
      await pumpReveal(tester);
      expect(find.text('Checked line 42...'), findsOneWidget);
      expect(
        tester.getSize(find.byKey(conversationThinkingBodyKey('m2'))).height,
        greaterThan(10),
      );

      await tester.tap(find.byKey(conversationThinkingToggleKey('m2')));
      await pumpReveal(tester);
      expect(find.text('Checked line 42...'), findsNothing);
      expect(find.byKey(conversationThinkingBodyKey('m2')), findsNothing);
      expect(tester.takeException(), isNull);
      await finish(tester, workspace);
    });

    testWidgets('a Thinking disclosure opens downward, holding its label', (
      tester,
    ) async {
      // A conversation several screens tall, read at its bottom: the newest
      // message's label sits near the bottom edge of the list. The list is
      // reversed and pinned there, so the height the disclosure adds used to be
      // borrowed from above — the tapped label was shoved up the screen by the
      // whole height of the text it revealed.
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [
          ..._longConversation(24),
          const ConversationMessage(
            id: 'last',
            role: ConversationRole.assistant,
            text: 'Found it: the cursor never rewinds past the boundary.',
            thinking: 'The loop re-reads the same offset on every pass.',
          ),
        ];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      final toggle = find.byKey(conversationThinkingToggleKey('last'));
      final body = find.byKey(conversationThinkingBodyKey('last'));
      final prose = find.byKey(conversationMessageKey('last'));
      // The list is pinned to its newest message (offset 0 is the bottom).
      ScrollPosition offset() => tester
          .widget<ListView>(
            find.descendant(
              of: find.byKey(terminalConversationViewKey),
              matching: find.byType(ListView),
            ),
          )
          .controller!
          .position;
      final label = tester.getRect(toggle);
      final reply = tester.getRect(prose);
      expect(offset().pixels, 0);
      expect(body, findsNothing);

      await tester.tap(toggle);
      // Every frame of the reveal, not only the end of it: the label the reader
      // tapped holds its place while the body unfolds under it.
      for (var frame = 1; frame <= 14; frame++) {
        await tester.pump(const Duration(milliseconds: 20));
        expect(
          tester.getRect(toggle).top,
          closeTo(label.top, 0.5),
          reason: 'the label moved on frame $frame',
        );
      }
      // Open: the text sits under the label, and the reply it pushed down moved
      // by exactly the height the body added.
      expect(
        find.text('The loop re-reads the same offset on every pass.'),
        findsOneWidget,
      );
      final revealed = tester.getSize(body).height;
      expect(revealed, greaterThan(10));
      expect(tester.getRect(body).top, closeTo(label.bottom, 1));
      // The body unfolded: the list gave back exactly the height it added,
      // which pushed the reply down the screen by the same amount.
      expect(tester.getRect(prose).top, closeTo(reply.top + revealed, 1));
      expect(offset().pixels, closeTo(revealed, 1));

      await tester.tap(toggle);
      for (var frame = 1; frame <= 14; frame++) {
        await tester.pump(const Duration(milliseconds: 20));
        expect(
          tester.getRect(toggle).top,
          closeTo(label.top, 0.5),
          reason: 'the label moved on frame $frame of the shut',
        );
      }
      // Shut again: the reply is back where it started and the body is gone.
      expect(body, findsNothing);
      expect(tester.getRect(prose).top, closeTo(reply.top, 0.5));
      expect(offset().pixels, 0);
      expect(tester.takeException(), isNull);
      await finish(tester, workspace);
    });

    testWidgets('a multi-step turn: one bubble per step, a quiet tool row', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _step1, _step2, _m3];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      // Each step is its own bubble, in order.
      final first = tester.getRect(find.byKey(conversationMessageKey('s1')));
      final second = tester.getRect(find.byKey(conversationMessageKey('s2')));
      expect(second.top, greaterThan(first.bottom));

      // The tool row reads as a bare count (singular and plural), sits above
      // its step's prose, and is muted monospace at a small size on one line.
      expect(find.text('1 tool call'), findsOneWidget);
      expect(find.text('3 tool calls'), findsOneWidget);
      final row = find.byKey(conversationToolRowKey('s2'));
      expect(tester.getRect(row).bottom, lessThanOrEqualTo(second.top));
      final rowText = tester.widget<Text>(
        find.descendant(of: row, matching: find.byType(Text)),
      );
      expect(rowText.style!.fontSize, lessThan(13));
      expect(rowText.style!.fontFamily, isNotNull);
      expect(rowText.maxLines, 1);
      final brightness = Theme.of(tester.element(row)).brightness;
      expect(
        rowText.style!.color,
        AppPalette.catppuccin.mutedForegroundFor(brightness),
      );

      // A step with no tools has no row at all, and neither does a user
      // prompt.
      expect(find.byKey(conversationToolRowKey('m3')), findsNothing);
      expect(find.byKey(conversationToolRowKey('m1')), findsNothing);

      // Only the step that carries reasoning has a Thinking toggle.
      expect(find.text('Thinking'), findsOneWidget);
      expect(find.byKey(conversationThinkingToggleKey('s2')), findsOneWidget);
      expect(tester.takeException(), isNull);
      await finish(tester, workspace);
    });

    testWidgets('a step whose tools are still running shows the row alone', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [
          _m1,
          const ConversationMessage(
            id: 'r1',
            role: ConversationRole.assistant,
            text: '',
            toolCalls: 1,
          ),
        ];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);
      expect(find.byKey(conversationToolRowKey('r1')), findsOneWidget);
      expect(find.text('1 tool call'), findsOneWidget);
      // No empty prose bubble under it.
      expect(find.byKey(conversationMessageKey('r1')), findsNothing);
      expect(tester.takeException(), isNull);
      await finish(tester, workspace);
    });

    testWidgets('golden: split steps with tool rows and the Thinking label', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _step1, _step2];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);
      await expectLater(
        find.byKey(terminalConversationViewKey),
        matchesGoldenFile('goldens/conversation_steps.png'),
      );
      // Expanded, the reasoning sits under the label.
      await tester.tap(find.byKey(conversationThinkingToggleKey('s2')));
      await tester.pump(const Duration(milliseconds: 300));
      await tester.pump(const Duration(milliseconds: 300));
      expect(
        tester.getSize(find.byKey(conversationThinkingBodyKey('s2'))).height,
        greaterThan(10),
      );
      await expectLater(
        find.byKey(terminalConversationViewKey),
        matchesGoldenFile('goldens/conversation_steps_thinking_open.png'),
      );
      await finish(tester, workspace);
    }, skip: !_goldenHost);

    testWidgets('polls incrementally with the cursor and merges by id', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(controller.conversationMessages.map((m) => m.id), ['m1', 'm2']);

      session.conversation = [_m1, _m2, _m3];
      await tester.pump(const Duration(seconds: 2));
      await tester.pump();
      expect(session.fetches.last, ('w1:t1', '2', 'sess-1'));
      expect(controller.conversationMessages.map((m) => m.id), [
        'm1',
        'm2',
        'm3',
      ]);
      expect(find.text('All green.'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('blocked: bottom bar replaces composer, Open Terminal jumps back', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      // Type a draft before the agent blocks; it should survive the blocked
      // state and the terminal round trip.
      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'keep me',
      );
      await tester.pump();

      session
        ..conversationStatus = _blocked
        ..tabStatus = _blocked;
      await tester.pump(const Duration(seconds: 3));
      await tester.pump();

      final banner = find.byKey(conversationBlockedBannerKey);
      expect(banner, findsOneWidget);
      expect(find.byKey(conversationComposerKey), findsNothing);
      expect(
        find.descendant(of: banner, matching: find.text('Allow git push?')),
        findsOneWidget,
      );
      // The blocked bar sits at the bottom, below the message list.
      final lastMessage = tester.getRect(
        find.byKey(conversationMessageKey('m2')),
      );
      final bannerRect = tester.getRect(banner);
      expect(bannerRect.top, greaterThanOrEqualTo(lastMessage.bottom));

      await tester.tap(find.byKey(conversationOpenTerminalKey));
      await tester.pump();
      expect(controller.isChatView, isFalse);
      expect(find.byKey(terminalConversationViewKey), findsNothing);
      expect(session.sent, isEmpty);

      // Unblock and return to Chat: the draft survived the round trip.
      session
        ..conversationStatus = const AgentStatus(state: AgentState.idle)
        ..tabStatus = const AgentStatus(state: AgentState.idle);
      await openChat(tester);
      expect(find.text('keep me'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('a blocked kind without a msg falls back to its label', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..conversationStatus = const AgentStatus(
          state: AgentState.blocked,
          kind: AgentBlockedKind.permission,
        );
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);
      expect(find.text('Needs permission'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('send success clears the draft and refreshes at once', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      expect(find.text('Message claude…'), findsNothing);
      expect(find.text('Message…'), findsOneWidget);
      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      final fetchesBefore = session.fetches.length;
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();
      await tester.pump();

      expect(session.sent, [('Run the tests too', 'w1:t1')]);
      expect(
        tester
            .widget<TextField>(find.byKey(conversationComposerFieldKey))
            .controller!
            .text,
        isEmpty,
      );
      // The refresh ran without waiting for the 2 s poll.
      expect(session.fetches.length, greaterThan(fetchesBefore));
      expect(find.text('Run the tests too'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('send failure keeps the draft and offers Open Terminal', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..refuseSend = 'agent is waiting in terminal';
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();
      await tester.pump();

      expect(session.sent, hasLength(1));
      expect(find.text('Run the tests too'), findsOneWidget);
      final note = find.byKey(conversationComposerNoteKey);
      expect(
        find.descendant(
          of: note,
          matching: find.text('agent is waiting in terminal'),
        ),
        findsOneWidget,
      );
      await tester.tap(
        find.descendant(of: note, matching: find.text('Open Terminal')),
      );
      await tester.pump();
      expect(controller.isChatView, isFalse);
      await finish(tester, workspace);
    });

    testWidgets('available:false falls back to the terminal', (tester) async {
      final session = _ChatSession()..harness = 'claude';
      // No conversation: the node cannot bind a transcript.
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(controller.isChatView, isFalse);
      expect(find.byKey(terminalConversationViewKey), findsNothing);
      await finish(tester, workspace);
    });

    testWidgets('a tab switch reloads the new tab, or falls back', (
      tester,
    ) async {
      final session = _ChatSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(
            id: 'a',
            title: 'claude',
            active: true,
            harness: 'claude',
          ),
          TerminalTab(id: 'b', title: 'codex', harness: 'codex'),
          TerminalTab(id: 'c', title: 'shell'),
        ]
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(session.fetches.last, ('a', '', ''));

      await controller.selectTab('b');
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 50));
      expect(controller.isChatView, isTrue);
      // The cursor reset: a fresh fetch for the new tab.
      expect(session.fetches.last, ('b', '', ''));
      expect(controller.conversation?.tabId, 'b');

      await controller.selectTab('c');
      await tester.pump();
      expect(controller.isChatView, isFalse);
      expect(find.byKey(terminalConversationViewKey), findsNothing);
      expect(find.byKey(terminalChatToggleKey), findsNothing);
      await finish(tester, workspace);
    });
  });

  group('bottom-bar tab selector', () {
    testWidgets('the key bar carries [N] and opens the tab selector', (
      tester,
    ) async {
      final session = _ChatSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(id: 'a', title: 'agents', active: true),
          TerminalTab(id: 'b', title: 'shell'),
        ];
      final (workspace, _) = await pumpPage(tester, session);
      // Let the state poll so the controller learns the muxer's tabs.
      await tester.pump(const Duration(seconds: 3));

      final button = find.byKey(terminalTabCountButtonKey);
      expect(button, findsOneWidget);
      expect(
        find.descendant(of: button, matching: find.text('2')),
        findsOneWidget,
      );
      // It leads the key bar; the header no longer carries it or a
      // keyboard-hide glyph.
      expect(
        find.descendant(of: find.byType(TerminalHeader), matching: button),
        findsNothing,
      );
      expect(find.byIcon(Icons.keyboard_hide_rounded), findsNothing);

      await tester.tap(button);
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('the Chat composer carries [N] as its own button beside the '
        'capsule', (tester) async {
      final session = _ChatSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(
            id: 'a',
            title: 'agents',
            active: true,
            harness: 'claude',
          ),
          TerminalTab(id: 'b', title: 'shell'),
        ]
        ..conversation = [_m1];
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      // The Chat view sits over the still-mounted terminal, so scope to the
      // composer's own copy of the button.
      final composerButton = find.descendant(
        of: find.byKey(terminalConversationViewKey),
        matching: find.byKey(terminalTabCountButtonKey),
      );
      expect(composerButton, findsOneWidget);
      // It is its OWN button to the left of the input surface: the `[N]`
      // control and the capsule do not overlap, and are separated by the gap.
      final buttonRect = tester.getRect(composerButton);
      final fieldRect = tester.getRect(
        find.byKey(conversationComposerFieldKey),
      );
      final capsule = tester.getRect(
        find.byKey(conversationComposerCapsuleKey),
      );
      expect(buttonRect.overlaps(capsule), isFalse);
      expect(capsule.left - buttonRect.right, greaterThanOrEqualTo(8));
      // The field sits inside the capsule, behind the button.
      expect(fieldRect.left, greaterThanOrEqualTo(capsule.left));
      expect(buttonRect.right, lessThanOrEqualTo(fieldRect.left));
      // A 44pt hit target on the capsule's centre line.
      expect(buttonRect.height, greaterThanOrEqualTo(44));
      expect(buttonRect.width, greaterThanOrEqualTo(44));
      expect(buttonRect.top, capsule.top);
      expect((buttonRect.center.dy - fieldRect.center.dy).abs(), lessThan(1));

      // The button does not move while the reader's own multi-line draft
      // grows the capsule upwards.
      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'One\nTwo\nThree\nFour\nFive',
      );
      await tester.pump();
      expect(tester.getRect(composerButton), buttonRect);
      expect(
        tester.getRect(find.byKey(conversationComposerFieldKey)).top,
        lessThan(fieldRect.top),
      );
      // No keycap surface: a pill chip with the tabs glyph and the count.
      expect(
        find.descendant(of: composerButton, matching: find.byType(Ink)),
        findsNothing,
      );
      expect(
        find.descendant(
          of: composerButton,
          matching: find.byIcon(Icons.filter_none_rounded),
        ),
        findsOneWidget,
      );
      expect(
        find.descendant(of: composerButton, matching: find.text('2')),
        findsOneWidget,
      );

      await tester.tap(composerButton);
      await tester.pumpAndSettle();
      expect(find.byKey(terminalTabSelectorKey), findsOneWidget);
      await finish(tester, workspace);
    });
  });

  group('bottom-anchored list', () {
    testWidgets('opens at the newest message with no jump from the top', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = _longConversation(30)
        ..fetchGate = Completer<void>();
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(find.text('Loading conversation…'), findsOneWidget);

      // The first reply lands: the very next frame already shows the newest
      // message at the bottom, at scroll offset 0 — nothing laid out from the
      // top first and no post-frame jump to a max extent.
      session.fetchGate!.complete();
      session.fetchGate = null;
      await tester.pump();
      final list = tester.widget<ListView>(
        find.descendant(
          of: find.byKey(terminalConversationViewKey),
          matching: find.byType(ListView),
        ),
      );
      expect(list.reverse, isTrue);
      expect(list.controller!.offset, 0);
      final view = tester.getRect(find.byKey(terminalConversationViewKey));
      final composer = tester.getRect(find.byKey(conversationComposerFieldKey));
      final newest = tester.getRect(find.byKey(conversationMessageKey('c29')));
      expect(newest.bottom, lessThan(composer.top));
      expect(newest.bottom, greaterThan(composer.top - 60));
      // The oldest message is far above, not on screen.
      expect(find.byKey(conversationMessageKey('c0')), findsNothing);
      expect(view.top, lessThan(newest.top));

      // A frame later nothing has moved: the open did not animate or jump.
      await tester.pump(const Duration(milliseconds: 100));
      expect(tester.getRect(find.byKey(conversationMessageKey('c29'))), newest);
      expect(controller.conversationMessages, hasLength(30));
      await finish(tester, workspace);
    });

    testWidgets('a new message follows at the bottom, scrolled-up stays put', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = _longConversation(30);
      final (workspace, _) = await pumpPage(tester, session);
      await openChat(tester);

      // At the bottom: a new reply shows at once, still at offset 0.
      session.conversation = [
        ..._longConversation(30),
        const ConversationMessage(
          id: 'c30',
          role: ConversationRole.assistant,
          text: 'Newest reply.',
        ),
      ];
      await tester.pump(const Duration(seconds: 2));
      await tester.pump();
      final list = find.descendant(
        of: find.byKey(terminalConversationViewKey),
        matching: find.byType(ListView),
      );
      final scroll = tester.widget<ListView>(list).controller!;
      expect(scroll.offset, 0);
      expect(find.text('Newest reply.'), findsOneWidget);

      // Scrolled up to read history: a new reply must not drag the reader.
      await tester.drag(list, const Offset(0, 400));
      await tester.pump();
      expect(scroll.offset, greaterThan(96));
      final reading = find.byKey(conversationMessageKey('c26'));
      expect(reading, findsOneWidget);
      final before = tester.getRect(reading);
      final offsetBefore = scroll.offset;
      session.conversation = [
        ...session.conversation!,
        const ConversationMessage(
          id: 'c31',
          role: ConversationRole.assistant,
          text: 'Another reply.',
        ),
      ];
      await tester.pump(const Duration(seconds: 2));
      await tester.pump();
      // The reply grew the list below the fold; the offset absorbed it so the
      // row being read did not move.
      expect(scroll.offset, greaterThan(offsetBefore));
      expect(tester.getRect(reading), before);
      await finish(tester, workspace);
    });
  });

  group('optimistic send', () {
    testWidgets('the bubble shows and the composer clears before the reply', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2]
        ..sendGate = Completer<void>();
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();

      // The node has not answered yet...
      expect(session.sent, [('Run the tests too', 'w1:t1')]);
      expect(controller.sendingPrompt, isTrue);
      // ...but the composer is empty and the prompt is already a bubble at
      // the bottom of the list.
      expect(_composerText(tester), isEmpty);
      expect(controller.chatDraft, isEmpty);
      final pending = controller.conversationMessages.last;
      expect(TerminalSessionController.isPendingMessage(pending), isTrue);
      expect(pending.isUser, isTrue);
      expect(find.byKey(conversationMessageKey(pending.id)), findsOneWidget);
      expect(find.text('Run the tests too'), findsOneWidget);
      // A second send is held off while the first is in flight.
      await tester.enterText(find.byKey(conversationComposerFieldKey), 'More');
      await tester.pump();
      expect(
        tester.widget<IconButton>(find.byKey(conversationSendKey)).onPressed,
        isNull,
      );
      await tester.enterText(find.byKey(conversationComposerFieldKey), '');
      await tester.pump();

      // The node accepts and the immediate refresh returns the transcript's
      // own message: the pending bubble is replaced, never duplicated.
      session.sendGate!.complete();
      await tester.pump();
      await tester.pump();
      expect(controller.conversationMessages.map((m) => m.id), [
        'm1',
        'm2',
        'u1',
      ]);
      expect(find.text('Run the tests too'), findsOneWidget);
      expect(find.byKey(conversationMessageKey(pending.id)), findsNothing);

      // Later polls keep it single.
      await tester.pump(const Duration(seconds: 2));
      await tester.pump();
      expect(find.text('Run the tests too'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('a poll that lands before the reply keeps a single bubble', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2]
        ..sendGate = Completer<void>();
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();

      // The agent records the prompt before the node's ack makes it back.
      session.conversation = [
        _m1,
        _m2,
        const ConversationMessage(
          id: 'r1',
          role: ConversationRole.user,
          text: 'Run the tests too',
        ),
      ];
      await tester.pump(const Duration(seconds: 2));
      await tester.pump();
      expect(controller.sendingPrompt, isTrue);
      expect(controller.conversationMessages.map((m) => m.id), [
        'm1',
        'm2',
        'r1',
      ]);
      expect(find.text('Run the tests too'), findsOneWidget);
      session.refuseSend = null;
      session.sendGate!.complete();
      await tester.pump();
      await tester.pump();
      expect(controller.sendingPrompt, isFalse);
      await finish(tester, workspace);
    });

    testWidgets('a reset reply carrying the prompt reconciles it', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      // Hold the post-send refresh, then answer it from a new session (a
      // `/clear` or resume): a `reset` list that carries the prompt.
      session.fetchGate = Completer<void>();
      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();
      await tester.pump();
      expect(
        controller.conversationMessages.where(
          TerminalSessionController.isPendingMessage,
        ),
        hasLength(1),
      );
      session.sessionId = 'sess-2';
      session.conversation = [
        const ConversationMessage(
          id: 'n1',
          role: ConversationRole.user,
          text: 'Run the tests too',
        ),
      ];
      session.fetchGate!.complete();
      session.fetchGate = null;
      await tester.pump();
      await tester.pump();
      expect(controller.conversationMessages.map((m) => m.id), ['n1']);
      expect(find.text('Run the tests too'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('a refusal removes the bubble and restores the draft', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..refuseSend = 'agent is busy'
        ..sendGate = Completer<void>();
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();
      expect(_composerText(tester), isEmpty);
      expect(find.text('Run the tests too'), findsOneWidget);

      session.sendGate!.complete();
      await tester.pump();
      await tester.pump();
      // The bubble is gone, the text is back in the composer (once), and the
      // reason shows in the note row.
      expect(controller.conversationMessages.map((m) => m.id), ['m1']);
      expect(_composerText(tester), 'Run the tests too');
      expect(controller.chatDraft, 'Run the tests too');
      expect(find.text('Run the tests too'), findsOneWidget);
      expect(
        find.descendant(
          of: find.byKey(conversationComposerNoteKey),
          matching: find.text('agent is busy'),
        ),
        findsOneWidget,
      );
      await finish(tester, workspace);
    });

    testWidgets('a refusal keeps text typed while the prompt was in flight', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..refuseSend = 'agent is busy'
        ..sendGate = Completer<void>();
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Run the tests too',
      );
      await tester.pump();
      await tester.tap(find.byKey(conversationSendKey));
      await tester.pump();
      await tester.enterText(
        find.byKey(conversationComposerFieldKey),
        'Something new',
      );
      await tester.pump();

      session.sendGate!.complete();
      await tester.pump();
      await tester.pump();
      expect(controller.conversationMessages.map((m) => m.id), ['m1']);
      expect(_composerText(tester), 'Something new');
      expect(controller.chatDraft, 'Something new');
      expect(find.text('agent is busy'), findsOneWidget);
      await finish(tester, workspace);
    });
  });

  group('blocked approval flow', () {
    testWidgets(
      'bottom blocked bar keeps [N] reachable and opens terminal with blocked keypad without focus',
      (tester) async {
        final session = _ChatSession()
          ..muxer = 'herdr'
          ..tabs = const [
            TerminalTab(
              id: 'a',
              title: 'claude',
              active: true,
              harness: 'claude',
              status: _blocked,
            ),
            TerminalTab(id: 'b', title: 'shell'),
          ]
          ..conversation = [_m1, _m2]
          ..conversationStatus = _blocked;
        final (workspace, controller) = await pumpPage(tester, session);
        await openChat(tester);

        final banner = find.byKey(conversationBlockedBannerKey);
        expect(banner, findsOneWidget);
        expect(find.byKey(conversationComposerKey), findsNothing);
        final tabsButton = find.descendant(
          of: banner,
          matching: find.byKey(terminalTabCountButtonKey),
        );
        expect(tabsButton, findsOneWidget);

        await tester.tap(find.byKey(conversationOpenTerminalKey));
        await tester.pump();
        await tester.pump();

        expect(controller.isChatView, isFalse);
        expect(controller.returnToChatOnUnblock, isTrue);
        // Input line was temporarily hidden so the 2-row blocked keypad is
        // immediately visible, and the terminal was NOT focused.
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        final surface = tester.widget<TerminalSurface>(
          find.byType(TerminalSurface),
        );
        expect(surface.focusNode?.hasFocus, isFalse);
        expect(surface.readOnly, isFalse);

        await finish(tester, workspace);
      },
    );

    testWidgets(
      'auto-returns to Chat when agent unblocks in TermState and restores Input line',
      (tester) async {
        final session = _ChatSession()
          ..harness = 'claude'
          ..conversation = [_m1, _m2]
          ..conversationStatus = _blocked
          ..tabStatus = _blocked;
        final (workspace, controller) = await pumpPage(tester, session);
        await openChat(tester);

        await tester.tap(find.byKey(conversationOpenTerminalKey));
        await tester.pump();
        expect(controller.isChatView, isFalse);
        expect(controller.returnToChatOnUnblock, isTrue);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(
          tester.widget<TerminalSurface>(find.byType(TerminalSurface)).readOnly,
          isFalse,
        );

        // Agent unblocks to working in TermState poll (even though the cached
        // conversation snapshot still had _blocked).
        session
          ..tabStatus = const AgentStatus(state: AgentState.working)
          ..conversationStatus = const AgentStatus(state: AgentState.working);
        await tester.pump(const Duration(seconds: 3));
        await tester.pump();

        expect(controller.isChatView, isTrue);
        expect(controller.returnToChatOnUnblock, isFalse);
        expect(find.byKey(terminalConversationViewKey), findsOneWidget);
        // Input line mode was restored when returning to Chat.
        expect(
          tester.widget<TerminalSurface>(find.byType(TerminalSurface)).readOnly,
          isTrue,
        );
        await finish(tester, workspace);
      },
    );

    testWidgets('tapping Show keyboard cancels auto-return to Chat', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..conversationStatus = _blocked
        ..tabStatus = _blocked;
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.tap(find.byKey(conversationOpenTerminalKey));
      await tester.pump();
      await tester.pump(const Duration(milliseconds: 200));
      expect(controller.returnToChatOnUnblock, isTrue);
      expect(find.byKey(keyboardBarShowKeyboardKey), findsOneWidget);

      await tester.tap(find.byKey(keyboardBarShowKeyboardKey));
      await tester.pump();
      expect(controller.returnToChatOnUnblock, isFalse);

      session.tabStatus = const AgentStatus(state: AgentState.working);
      await tester.pump(const Duration(seconds: 3));
      await tester.pump();
      expect(controller.isChatView, isFalse);
      await finish(tester, workspace);
    });

    testWidgets('tapping Standard keys cancels auto-return to Chat', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1]
        ..conversationStatus = _blocked
        ..tabStatus = _blocked;
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);

      await tester.tap(find.byKey(conversationOpenTerminalKey));
      await tester.pump();
      expect(controller.returnToChatOnUnblock, isTrue);

      await tester.tap(find.byKey(keyboardBarExitBlockedKey));
      await tester.pump();
      expect(controller.returnToChatOnUnblock, isFalse);

      session.tabStatus = const AgentStatus(state: AgentState.idle);
      await tester.pump(const Duration(seconds: 3));
      await tester.pump();
      expect(controller.isChatView, isFalse);
      await finish(tester, workspace);
    });

    testWidgets(
      'switching tabs or toggling header view cancels auto-return to Chat',
      (tester) async {
        final session = _ChatSession()
          ..muxer = 'herdr'
          ..tabs = const [
            TerminalTab(
              id: 'a',
              title: 'claude',
              active: true,
              harness: 'claude',
              status: _blocked,
            ),
            TerminalTab(id: 'b', title: 'shell'),
          ]
          ..conversation = [_m1]
          ..conversationStatus = _blocked;
        final (workspace, controller) = await pumpPage(tester, session);
        await openChat(tester);

        // Manual header toggle from Chat -> Terminal does not arm auto-return.
        await tester.tap(find.byKey(terminalChatToggleKey));
        await tester.pump();
        expect(controller.isChatView, isFalse);
        expect(controller.returnToChatOnUnblock, isFalse);

        // Return to Chat and use Open Terminal to arm auto-return.
        await openChat(tester);
        await tester.tap(find.byKey(conversationOpenTerminalKey));
        await tester.pump();
        expect(controller.returnToChatOnUnblock, isTrue);

        // Switching tabs cancels auto-return.
        await controller.selectTab('b');
        await tester.pump();
        expect(controller.returnToChatOnUnblock, isFalse);

        // Switch back to tab 'a', unblock, and verify no auto-return fires.
        await controller.selectTab('a');
        session.tabs = const [
          TerminalTab(
            id: 'a',
            title: 'claude',
            active: true,
            harness: 'claude',
            status: AgentStatus(state: AgentState.working),
          ),
          TerminalTab(id: 'b', title: 'shell'),
        ];
        await tester.pump(const Duration(seconds: 3));
        await tester.pump();
        expect(controller.isChatView, isFalse);
        await finish(tester, workspace);
      },
    );

    testWidgets('switching from Chat to Terminal scrolls terminal to bottom', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2]
        ..conversationStatus = _blocked
        ..tabStatus = _blocked;
      final (workspace, controller) = await pumpPage(tester, session);

      // Write enough lines to create scrollback in the terminal.
      for (var i = 0; i < 120; i++) {
        controller.terminal.write('line $i\r\n');
      }
      await tester.pump();

      final scrollController = tester
          .widget<TerminalSurface>(find.byType(TerminalSurface))
          .scrollController!;
      expect(scrollController.hasClients, isTrue);
      expect(scrollController.position.maxScrollExtent, greaterThan(0));

      // Scroll up to the top of scrollback.
      scrollController.jumpTo(0);
      await tester.pump();
      expect(scrollController.offset, 0);

      // Open Chat, then jump back via Open Terminal: terminal jumps to bottom.
      await openChat(tester);
      await tester.tap(find.byKey(conversationOpenTerminalKey));
      await tester.pump();
      await tester.pump();
      expect(
        scrollController.offset,
        scrollController.position.maxScrollExtent,
      );

      // Scroll up again, open Chat, then switch via header toggle: also jumps
      // to bottom.
      scrollController.jumpTo(0);
      await tester.pump();
      expect(scrollController.offset, 0);
      await openChat(tester);
      await tester.tap(find.byKey(terminalChatToggleKey));
      await tester.pump();
      await tester.pump();
      expect(
        scrollController.offset,
        scrollController.position.maxScrollExtent,
      );
      await finish(tester, workspace);
    });

    testWidgets(
      'switching to a blocked agent tab directly in Terminal view shows the blocked keypad and restores input line on unblock',
      (tester) async {
        final session = _ChatSession()
          ..tabs = const [
            TerminalTab(id: 'a', title: 'shell', active: true),
            TerminalTab(
              id: 'b',
              title: 'agy',
              harness: 'antigravity',
              status: _blocked,
            ),
          ];
        final (workspace, controller) = await pumpPage(tester, session);

        // Start in Terminal view on an unblocked tab: Input line is active and
        // the blocked keypad is not shown.
        expect(controller.isChatView, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TextField), findsOneWidget);

        // Switch directly to the blocked tab in Terminal view (not via Chat's
        // Reply button): Input line yields to the 12345 blocked keypad.
        session.tabs = const [
          TerminalTab(id: 'a', title: 'shell'),
          TerminalTab(
            id: 'b',
            title: 'agy',
            active: true,
            harness: 'antigravity',
            status: _blocked,
          ),
        ];
        await controller.selectTab('b');
        await tester.pump();
        await tester.pump();

        expect(controller.isChatView, isFalse);
        expect(find.byKey(keyboardBarBlockedKeypadKey), findsOneWidget);
        expect(find.byType(TextField), findsNothing);

        // Once the agent unblocks, Input line mode automatically returns.
        session.tabs = const [
          TerminalTab(id: 'a', title: 'shell'),
          TerminalTab(
            id: 'b',
            title: 'agy',
            active: true,
            harness: 'antigravity',
            status: AgentStatus(state: AgentState.working),
          ),
        ];
        await tester.pump(const Duration(seconds: 3));
        await tester.pump();

        expect(find.byKey(keyboardBarBlockedKeypadKey), findsNothing);
        expect(find.byType(TextField), findsOneWidget);
        await finish(tester, workspace);
      },
    );
  });

  group('conversation cache', () {
    testWidgets('Chat → Terminal → Chat paints the cached messages at once', (
      tester,
    ) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(find.text('Fix the test'), findsOneWidget);

      await tester.tap(find.byKey(terminalChatToggleKey));
      await tester.pump();
      expect(controller.isChatView, isFalse);
      expect(controller.hasCachedConversation('w1:t1'), isTrue);

      // The node is slow to answer; the cached messages paint on the first
      // frame anyway, with no loading placeholder.
      session.fetchGate = Completer<void>();
      session.conversation = [_m1, _m2, _m3];
      await tester.tap(find.byKey(terminalChatToggleKey));
      await tester.pump();
      expect(controller.isChatView, isTrue);
      expect(find.text('Loading conversation…'), findsNothing);
      expect(find.text('Fix the test'), findsOneWidget);
      expect(find.byKey(conversationMessageKey('m2')), findsOneWidget);
      // ...and the revalidating poll is incremental, from the cached cursor.
      expect(session.fetches.last, ('w1:t1', '2', 'sess-1'));

      session.fetchGate!.complete();
      session.fetchGate = null;
      await tester.pump();
      await tester.pump();
      expect(find.text('All green.'), findsOneWidget);
      expect(controller.conversationMessages.map((m) => m.id), [
        'm1',
        'm2',
        'm3',
      ]);
      await finish(tester, workspace);
    });

    testWidgets('Tab A → Tab B → Tab A paints A from the cache', (
      tester,
    ) async {
      final session = _ChatSession()
        ..muxer = 'herdr'
        ..tabs = const [
          TerminalTab(
            id: 'a',
            title: 'claude',
            active: true,
            harness: 'claude',
          ),
          TerminalTab(id: 'b', title: 'codex', harness: 'codex'),
        ]
        ..tabConversations = {
          'a': [_m1, _m2],
          'b': [_m3],
        };
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      expect(find.text('Fix the test'), findsOneWidget);

      await controller.selectTab('b');
      await tester.pump();
      await tester.pump();
      expect(controller.conversationTabId, 'b');
      expect(find.text('All green.'), findsOneWidget);
      expect(find.text('Fix the test'), findsNothing);

      session.fetchGate = Completer<void>();
      unawaited(controller.selectTab('a'));
      await tester.pump();
      expect(controller.conversationTabId, 'a');
      expect(find.text('Loading conversation…'), findsNothing);
      expect(find.text('Fix the test'), findsOneWidget);
      expect(find.text('All green.'), findsNothing);
      expect(session.fetches.last, ('a', '2', 'sess-1'));
      session.fetchGate!.complete();
      session.fetchGate = null;
      await tester.pump();
      await tester.pump();
      expect(find.text('Fix the test'), findsOneWidget);
      await finish(tester, workspace);
    });

    testWidgets('disconnecting clears the cache', (tester) async {
      final session = _ChatSession()
        ..harness = 'claude'
        ..conversation = [_m1, _m2];
      final (workspace, controller) = await pumpPage(tester, session);
      await openChat(tester);
      await tester.tap(find.byKey(terminalChatToggleKey));
      await tester.pump();
      expect(controller.hasCachedConversation('w1:t1'), isTrue);

      // The teardown clears the conversation state synchronously, before its
      // first await; the transport close it then awaits is not needed here.
      unawaited(controller.disconnect());
      await tester.pump();
      expect(controller.isConnected, isFalse);
      expect(controller.hasCachedConversation(''), isFalse);
      expect(controller.conversation, isNull);
      expect(controller.conversationMessages, isEmpty);
      await finish(tester, workspace);
    });
  });

  group('image upload button', () {
    testWidgets(
      'shown inside the capsule beside Send when onUploadImage is provided and omitted when null',
      (tester) async {
        final session = _ChatSession()
          ..harness = 'claude'
          ..conversation = [_m1];
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(session),
        );
        final controller = workspace.open(buildHost('chat'));
        await tester.runAsync(controller.connect);

        Future<void> pumpView({
          void Function(ValueChanged<String> onInsert)? onUploadImage,
        }) async {
          await tester.pumpWidget(
            MaterialApp(
              home: Scaffold(
                body: TerminalConversationView(
                  session: controller,
                  palette: AppPalette.catppuccin,
                  brightness: Brightness.light,
                  onOpenTerminal: () {},
                  onUploadImage: onUploadImage,
                ),
              ),
            ),
          );
          await tester.pump();
          await tester.pump(const Duration(milliseconds: 50));
        }

        await pumpView();
        expect(find.byKey(conversationUploadKey), findsNothing);
        expect(find.byKey(conversationSendKey), findsOneWidget);

        await pumpView(onUploadImage: (_) {});
        final upload = find.byKey(conversationUploadKey);
        final send = find.byKey(conversationSendKey);
        final field = find.byKey(conversationComposerFieldKey);
        final capsule = find.byKey(conversationComposerCapsuleKey);
        expect(upload, findsOneWidget);
        expect(
          find.descendant(of: capsule, matching: upload),
          findsOneWidget,
        );

        final uploadRect = tester.getRect(upload);
        final sendRect = tester.getRect(send);
        final fieldRect = tester.getRect(field);
        final capsuleRect = tester.getRect(capsule);
        expect(uploadRect.left, greaterThanOrEqualTo(fieldRect.right - 0.5));
        expect(uploadRect.right, lessThanOrEqualTo(sendRect.left + 0.5));
        expect(
          (uploadRect.center.dy - capsuleRect.center.dy).abs(),
          lessThan(1),
        );

        await finish(tester, workspace);
      },
    );

    testWidgets(
      'tapping upload inserts paths with smart spacing and enables Send',
      (tester) async {
        final session = _ChatSession()
          ..harness = 'claude'
          ..conversation = [_m1];
        final workspace = TerminalWorkspaceController(
          ImmediateTerminalRepository(session),
        );
        final controller = workspace.open(buildHost('chat'));
        await tester.runAsync(controller.connect);

        ValueChanged<String>? insertCallback;
        await tester.pumpWidget(
          MaterialApp(
            home: Scaffold(
              body: TerminalConversationView(
                session: controller,
                palette: AppPalette.catppuccin,
                brightness: Brightness.light,
                onOpenTerminal: () {},
                onUploadImage: (onInsert) => insertCallback = onInsert,
              ),
            ),
          ),
        );
        await tester.pump();
        await tester.pump(const Duration(milliseconds: 50));

        // Initially Send is disabled.
        expect(
          tester.widget<IconButton>(find.byKey(conversationSendKey)).onPressed,
          isNull,
        );

        await tester.tap(find.byKey(conversationUploadKey));
        await tester.pump();
        expect(insertCallback, isNotNull);

        // Insert into an empty draft: no extra spaces, and Send enables.
        insertCallback!("'/home/u/first.png'");
        await tester.pump();
        expect(_composerText(tester), "'/home/u/first.png'");
        expect(controller.chatDraft, "'/home/u/first.png'");
        expect(
          tester.widget<IconButton>(find.byKey(conversationSendKey)).onPressed,
          isNotNull,
        );

        // Insert after existing non-whitespace text: prepends a space.
        insertCallback!("'/home/u/second.png'");
        await tester.pump();
        expect(
          _composerText(tester),
          "'/home/u/first.png' '/home/u/second.png'",
        );
        expect(
          controller.chatDraft,
          "'/home/u/first.png' '/home/u/second.png'",
        );

        // Insert in the middle of existing text: pads both sides.
        final textController = tester
            .widget<TextField>(find.byKey(conversationComposerFieldKey))
            .controller!;
        textController.value = const TextEditingValue(
          text: 'lookhere',
          selection: TextSelection.collapsed(offset: 4),
        );
        await tester.pump();
        insertCallback!("'/home/u/mid.png'");
        await tester.pump();
        expect(_composerText(tester), "look '/home/u/mid.png' here");

        await finish(tester, workspace);
      },
    );
  });
}

/// A connected session exposing [SshSessionAux] whose state, conversation and
/// send replies the test scripts.
class _ChatSession implements SshTerminalSession, SshSessionAux {
  String muxer = '';
  List<TerminalTab> tabs = const [];

  /// Sets a single focused muxer tab carrying harness [h] — the muxer's
  /// per-tab signal. The agent layer is muxer-only, so an empty [h] leaves no
  /// tab at all (and so no Chat view).
  set harness(String h) {
    muxer = h.isEmpty ? '' : 'herdr';
    tabs = h.isEmpty
        ? const []
        : [TerminalTab(id: 'w1:t1', title: 'agents', active: true, harness: h)];
  }

  /// The transcript; null means the node cannot bind one (unavailable).
  List<ConversationMessage>? conversation;

  /// Per-tab transcripts that override [conversation] for those tab ids.
  Map<String, List<ConversationMessage>> tabConversations = {};

  /// The transcript's session id; a change answers the next poll with a reset.
  String sessionId = 'sess-1';
  AgentStatus? conversationStatus = const AgentStatus(state: AgentState.idle);

  /// The focused tab's agent status reported by [fetchState].
  AgentStatus? tabStatus;

  /// When set, every send is refused with this reason.
  String? refuseSend;

  /// When set, a send waits for it before answering (and then honours
  /// [refuseSend]); lets a test look at the view while the prompt is in
  /// flight.
  Completer<void>? sendGate;

  /// When set, a conversation fetch waits for it before answering.
  Completer<void>? fetchGate;

  final List<(String, String, String)> fetches = [];
  final List<(String, String)> sent = [];
  int resizes = 0;
  bool closed = false;
  final Completer<void> _done = Completer<void>();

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
  void resize(int columns, int rows, int pixelWidth, int pixelHeight) {
    resizes += 1;
  }

  @override
  Future<void> close() async {
    closed = true;
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  TermState get _state => TermState(
    cwd: '/repo',
    stats: const NodeStats(cpu: 3, mem: 40, disk: 50),
    muxer: muxer,
    tabs: [for (final t in tabs) _withStatus(t)],
  );

  /// The focused tab carries [tabStatus], as the node's state poll reports it.
  TerminalTab _withStatus(TerminalTab t) => TerminalTab(
    id: t.id,
    title: t.title,
    workspace: t.workspace,
    workspaceLabel: t.workspaceLabel,
    active: t.active,
    status: t.active ? (tabStatus ?? t.status) : t.status,
    harness: t.harness,
  );

  @override
  Future<TermState?> fetchState() async => _state;

  @override
  Future<TermState?> tabAction(
    TerminalTabAction action, {
    String? id,
    String? workspace,
    String? harness,
  }) async {
    if (action == TerminalTabAction.select) {
      tabs = [for (final tab in tabs) tab.copyWith(active: tab.id == id)];
    }
    return _state;
  }

  @override
  Future<ConversationSnapshot?> fetchConversation({
    String? tabId,
    String? cursor,
    String? sessionId,
  }) async {
    fetches.add((tabId ?? '', cursor ?? '', sessionId ?? ''));
    final gate = fetchGate;
    if (gate != null) {
      await gate.future;
    }
    final all = tabConversations[tabId ?? ''] ?? conversation;
    if (all == null) {
      return ConversationSnapshot.unavailable;
    }
    final from = int.tryParse(cursor ?? '');
    final reset =
        from == null || sessionId != this.sessionId || from > all.length;
    return ConversationSnapshot(
      available: true,
      tabId: tabId ?? '',
      harness: 'claude',
      sessionId: this.sessionId,
      model: 'claude-opus-4-6',
      status: conversationStatus,
      cursor: '${all.length}',
      reset: reset,
      messages: reset ? all : all.sublist(from),
    );
  }

  @override
  Future<ConversationSendResult> sendConversationPrompt(
    String text, {
    String? tabId,
  }) async {
    sent.add((text, tabId ?? ''));
    final gate = sendGate;
    if (gate != null) {
      await gate.future;
    }
    final refusal = refuseSend;
    if (refusal != null) {
      return ConversationSendResult.refused(refusal);
    }
    conversation = [
      ...?conversation,
      ConversationMessage(
        id: 'u${sent.length}',
        role: ConversationRole.user,
        text: text,
      ),
    ];
    return const ConversationSendResult.ok();
  }

  @override
  Future<ExecOutput> exec(
    String command, {
    Duration timeout = const Duration(seconds: 8),
  }) async => const ExecOutput(stdout: '', stderr: '', exitCode: 1);

  @override
  Future<SftpSession> openSftp() async => throw UnimplementedError();
}

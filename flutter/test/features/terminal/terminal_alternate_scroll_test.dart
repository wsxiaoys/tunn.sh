import 'dart:convert';
import 'dart:math' as math;
import 'dart:typed_data';

import 'package:flutter/gestures.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_surface.dart';
import 'package:vt/vt.dart';

import '../../support/test_doubles.dart';

void main() {
  const enterAltScreen = '\x1b[?1049h';
  const enableMouseTracking = '\x1b[?1000h';
  const enableSgrMouse = '\x1b[?1006h';
  const enableAppCursorKeys = '\x1b[?1h';
  const disableAltScroll = '\x1b[?1007l';

  Future<({
    TrackableTerminalSession wire,
    TerminalSessionController controller,
    VtTerminalViewState viewState,
    RenderBox viewBox,
    EdgeInsets padding,
    Size cellSize,
  })> pumpSurface(
    WidgetTester tester, {
    required String hostId,
    bool terminalMouseInput = true,
    ScrollController? scrollController,
  }) async {
    final wire = TrackableTerminalSession();
    final controller = TerminalSessionController(
      host: buildHost(hostId),
      repository: ImmediateTerminalRepository(wire),
    );
    addTearDown(controller.dispose);

    await tester.pumpWidget(
      Directionality(
        textDirection: TextDirection.ltr,
        child: MediaQuery(
          data: const MediaQueryData(size: Size(400, 600)),
          child: SizedBox(
            width: 400,
            height: 600,
            child: TerminalSurface(
              session: controller,
              palette: AppPalette.tunn,
              brightness: Brightness.dark,
              fontFamily: 'monospace',
              fontSize: 13,
              onFontSizeChanged: (_) {},
              terminalMouseInput: terminalMouseInput,
              focusNode: null,
              scrollController: scrollController,
              readOnly: true,
            ),
          ),
        ),
      ),
    );
    await tester.pump();
    await tester.pump(const Duration(milliseconds: 300));

    final viewFinder = find.byType(VtTerminalView);
    final viewState = tester.state<VtTerminalViewState>(viewFinder);
    final viewBox = tester.renderObject<RenderBox>(viewFinder);
    final padding =
        tester.widget<VtTerminalView>(viewFinder).padding ?? EdgeInsets.zero;
    return (
      wire: wire,
      controller: controller,
      viewState: viewState,
      viewBox: viewBox,
      padding: padding,
      cellSize: viewState.cellSize,
    );
  }

  Offset globalCenterOfCell(
    RenderBox viewBox,
    EdgeInsets padding,
    Size cellSize,
    int col0,
    int row0,
  ) {
    final local = Offset(
      padding.left + (col0 + 0.5) * cellSize.width,
      padding.top + (row0 + 0.5) * cellSize.height,
    );
    return viewBox.localToGlobal(local);
  }

  List<String> sentStrings(TrackableTerminalSession wire) =>
      wire.sent.map(utf8.decode).toList();

  testWidgets(
    'alternate screen + mouse tracking + SGR emits wheel up (64) and wheel down (65) per 3-row notch',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-sgr');
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      // Drag downward 3 cell heights in 1-row steps (older content -> wheel up).
      // Sub-notch moves emit nothing; completing the 3rd row emits one report
      // at 1-based cell (col=5, row=6).
      final upGesture = await tester.startGesture(start);
      await upGesture.moveBy(Offset(0, cellHeight));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);

      await upGesture.moveBy(Offset(0, cellHeight));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);

      await upGesture.moveBy(Offset(0, cellHeight));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[<64;5;6M']);

      // Continue 3 more cell heights -> second notch at 1-based cell (5, 9).
      await upGesture.moveBy(Offset(0, cellHeight * 3));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[<64;5;6M', '\x1b[<64;5;9M']);
      await upGesture.up();
      await tester.pump();

      // Drag upward 3 cell heights from cell (4, 8) -> wheel down at (5, 6).
      harness.wire.sent.clear();
      final downStart = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        8,
      );
      final downGesture = await tester.startGesture(downStart);
      await downGesture.moveBy(Offset(0, -cellHeight * 3));
      await tester.pump();
      await downGesture.up();
      await tester.pumpAndSettle();

      expect(sentStrings(harness.wire), ['\x1b[<65;5;6M']);
    },
  );

  testWidgets(
    'alternate screen + mouse tracking without SGR emits legacy ESC [ M wheel reports',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-legacy');
      harness.controller.writeTerminal('$enterAltScreen$enableMouseTracking');
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      // 3 rows downward -> wheel up (button 64) at 1-based (5, 6).
      final upGesture = await tester.startGesture(start);
      await upGesture.moveBy(Offset(0, cellHeight * 3));
      await tester.pump();
      await upGesture.up();
      await tester.pump();

      expect(harness.wire.sent, [
        Uint8List.fromList([0x1B, 0x5B, 0x4D, 32 + 64, 32 + 5, 32 + 6]),
      ]);

      // 3 rows upward from (4, 8) -> wheel down (button 65) at 1-based (5, 6).
      harness.wire.sent.clear();
      final downStart = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        8,
      );
      final downGesture = await tester.startGesture(downStart);
      await downGesture.moveBy(Offset(0, -cellHeight * 3));
      await tester.pump();
      await downGesture.up();
      await tester.pumpAndSettle();

      expect(harness.wire.sent, [
        Uint8List.fromList([0x1B, 0x5B, 0x4D, 32 + 65, 32 + 5, 32 + 6]),
      ]);
    },
  );

  testWidgets(
    'alternate screen without mouse tracking and DEC 1007 on emits DECCKM-selected arrows once per row',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-arrows');
      // Alternate screen; mouse tracking off, DEC 1007 on by default, DECCKM off.
      harness.controller.writeTerminal(enterAltScreen);
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      // Drag downward 2.5 rows -> 2 arrow-up CSI sequences, 0.5 remainder carried.
      final normalUp = await tester.startGesture(start);
      await normalUp.moveBy(Offset(0, cellHeight * 2.5));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[A', '\x1b[A']);

      // Another 0.6 rows -> carried remainder produces 1 more arrow-up.
      await normalUp.moveBy(Offset(0, cellHeight * 0.6));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[A', '\x1b[A', '\x1b[A']);
      await normalUp.up();
      await tester.pump();

      // Drag upward 2 rows -> 2 arrow-down CSI sequences.
      harness.wire.sent.clear();
      final normalDown = await tester.startGesture(
        globalCenterOfCell(
          harness.viewBox,
          harness.padding,
          harness.cellSize,
          4,
          8,
        ),
      );
      await normalDown.moveBy(Offset(0, -cellHeight * 2));
      await tester.pump();
      await normalDown.up();
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[B', '\x1b[B']);

      // Enable DECCKM (application cursor keys): ESC O A / ESC O B.
      harness.wire.sent.clear();
      harness.controller.writeTerminal(enableAppCursorKeys);
      await tester.pump();

      final appUp = await tester.startGesture(start);
      await appUp.moveBy(Offset(0, cellHeight * 2));
      await tester.pump();
      await appUp.up();
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1bOA', '\x1bOA']);

      harness.wire.sent.clear();
      final appDown = await tester.startGesture(
        globalCenterOfCell(
          harness.viewBox,
          harness.padding,
          harness.cellSize,
          4,
          8,
        ),
      );
      await appDown.moveBy(Offset(0, -cellHeight * 3));
      await tester.pump();
      await appDown.up();
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1bOB', '\x1bOB', '\x1bOB']);

      // Disable DEC 1007 -> silent.
      harness.wire.sent.clear();
      harness.controller.writeTerminal(disableAltScroll);
      await tester.pump();

      final disabledGesture = await tester.startGesture(start);
      await disabledGesture.moveBy(Offset(0, cellHeight * 3));
      await tester.pump();
      await disabledGesture.up();
      await tester.pumpAndSettle();
      expect(harness.wire.sent, isEmpty);
    },
  );

  testWidgets(
    'primary screen sends no input bytes on swipe and still scrolls the local viewport',
    (tester) async {
      final scrollController = ScrollController();
      addTearDown(scrollController.dispose);

      final harness = await pumpSurface(
        tester,
        hostId: 'alt-scroll-primary',
        scrollController: scrollController,
      );
      final buffer = StringBuffer();
      for (var i = 0; i < 80; i++) {
        buffer.write('primary line ${i.toString().padLeft(2, '0')}\r\n');
      }
      harness.controller.writeTerminal(buffer.toString());
      await tester.pump();

      final before = harness.viewState.scrollbar;
      expect(before.isAtBottom, isTrue);
      expect(before.total, greaterThan(before.length));

      await tester.drag(find.byType(VtTerminalView), const Offset(0, 180));
      await tester.pumpAndSettle();

      expect(harness.wire.sent, isEmpty);
      expect(harness.viewState.scrollbar.isAtBottom, isFalse);
      expect(harness.viewState.scrollbar.offset, lessThan(before.offset));
    },
  );

  testWidgets(
    'terminalMouseInput off silences wheel reports while DEC 1007 arrow fallback still fires',
    (tester) async {
      final harness = await pumpSurface(
        tester,
        hostId: 'alt-scroll-pref-boundary',
        terminalMouseInput: false,
      );
      // Program enables mouse tracking + SGR on the alternate screen, but the
      // user disabled terminalMouseInput: wheel reports must NOT be sent, while
      // DEC 1007 arrow fallback still applies.
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      final gesture = await tester.startGesture(start);
      await gesture.moveBy(Offset(0, cellHeight * 3));
      await tester.pump();
      await gesture.up();
      await tester.pumpAndSettle();

      final sent = sentStrings(harness.wire);
      expect(sent.where((s) => s.contains('\x1b[<')), isEmpty);
      expect(sent, ['\x1b[A', '\x1b[A', '\x1b[A']);
    },
  );

  testWidgets(
    'pointer-scroll wheel signal and multi-touch pinch abort behave cleanly on alternate screen',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-signal');
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final target = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        3,
        4,
      );

      // PointerScrollEvent with negative scrollDelta.dy = scroll up (older
      // content -> button 64) at 1-based cell (4, 5).
      tester.binding.handlePointerEvent(
        PointerScrollEvent(
          position: target,
          scrollDelta: Offset(0, -cellHeight * 3),
        ),
      );
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[<64;4;5M']);

      // Positive scrollDelta.dy = scroll down (newer content -> button 65).
      harness.wire.sent.clear();
      tester.binding.handlePointerEvent(
        PointerScrollEvent(
          position: target,
          scrollDelta: Offset(0, cellHeight * 3),
        ),
      );
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[<65;4;5M']);

      // Multi-touch (pinch-to-zoom) abandons alternate-screen scroll.
      harness.wire.sent.clear();
      final p1 = await tester.startGesture(target);
      final p2 = await tester.startGesture(target.translate(40, 0));
      await p1.moveBy(Offset(0, cellHeight * 6));
      await p2.moveBy(Offset(0, cellHeight * 6));
      await tester.pump();
      await p2.up();
      await p1.moveBy(Offset(0, cellHeight * 6));
      await tester.pump();
      await p1.up();
      await tester.pumpAndSettle();
      expect(harness.wire.sent, isEmpty);
    },
  );

  testWidgets(
    'a horizontal-dominant drag reports no wheel rows, and the next gesture still scrolls',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-axis-lock');
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      // Mostly-horizontal travel (past the touch slop) belongs to the pane.
      final sideways = await tester.startGesture(start);
      await sideways.moveBy(const Offset(40, 3));
      await tester.pump();
      await sideways.moveBy(const Offset(40, 20));
      await tester.pump();
      // …and a later vertical continuation of the SAME gesture stays abandoned.
      await sideways.moveBy(Offset(0, cellHeight * 6));
      await tester.pump();
      await sideways.up();
      await tester.pumpAndSettle();
      expect(harness.wire.sent, isEmpty);

      // The lock is per gesture: the next vertical drag still scrolls.
      final vertical = await tester.startGesture(start);
      await vertical.moveBy(Offset(0, cellHeight * 3));
      await tester.pump();
      await vertical.up();
      await tester.pumpAndSettle();
      expect(sentStrings(harness.wire), ['\x1b[<64;5;6M']);
    },
  );

  testWidgets(
    'reversing direction inside one gesture does not swallow the first rows of the new direction',
    (tester) async {
      final harness = await pumpSurface(tester, hostId: 'alt-scroll-reversal');
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        8,
      );

      // Two rows down-travel: a sub-notch remainder, nothing sent yet.
      final gesture = await tester.startGesture(start);
      await gesture.moveBy(Offset(0, cellHeight * 2));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);

      // Three rows of the opposite direction: the carried +2 must not absorb
      // two of them, leaving only a sub-notch -1 and no report. A wheel-down
      // goes out immediately (button 65) at the cell the pointer ends on
      // (down 2 rows, up 3: row 8 -> 7, 1-based 8).
      await gesture.moveBy(Offset(0, -cellHeight * 3));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[<65;5;8M']);

      await gesture.up();
      await tester.pumpAndSettle();
    },
  );

  testWidgets(
    'an undecided sub-slop drag sends no arrow before the axis is locked',
    (tester) async {
      final harness = await pumpSurface(
        tester,
        hostId: 'alt-scroll-subslog-arrows',
      );
      harness.controller.writeTerminal(enterAltScreen);
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      // The case only exists because a cell (13pt font) is shorter than the
      // touch slop: a drag can carry a full row of vertical travel while its
      // total travel is still inside the slop.
      expect(cellHeight, lessThan(kTouchSlop));
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      final gesture = await tester.startGesture(start);
      await gesture.moveBy(Offset(2, (cellHeight + kTouchSlop) / 2));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);

      // Then horizontal, past the slop: abandoned for good, still silent.
      await gesture.moveBy(const Offset(40, 0));
      await tester.pump();
      await gesture.moveBy(Offset(0, cellHeight * 6));
      await tester.pump();
      await gesture.up();
      await tester.pumpAndSettle();
      expect(harness.wire.sent, isEmpty);
    },
  );

  testWidgets(
    'an abandoned drag leaves no row behind for the next gesture',
    (tester) async {
      final harness = await pumpSurface(
        tester,
        hostId: 'alt-scroll-subslog-mouse',
      );
      harness.controller.writeTerminal(
        '$enterAltScreen$enableMouseTracking$enableSgrMouse',
      );
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      // A sub-slop drag with a full row of vertical travel, abandoned sideways.
      final abandoned = await tester.startGesture(start);
      await abandoned.moveBy(Offset(2, (cellHeight + kTouchSlop) / 2));
      await tester.pump();
      await abandoned.moveBy(const Offset(40, 0));
      await tester.pump();
      await abandoned.up();
      await tester.pumpAndSettle();
      expect(harness.wire.sent, isEmpty);

      // Two rows afterwards are still below a notch, so nothing goes out: had
      // the abandoned drag left its row behind, this would already report a
      // wheel-up.
      final next = await tester.startGesture(start);
      await next.moveBy(Offset(0, cellHeight * 2));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);
      await next.up();
      await tester.pumpAndSettle();
    },
  );

  testWidgets(
    'a purely horizontal move that locks the axis still flushes the travel it accumulated',
    (tester) async {
      final harness = await pumpSurface(
        tester,
        hostId: 'alt-scroll-lock-flush',
      );
      harness.controller.writeTerminal(enterAltScreen);
      await tester.pump();

      final cellHeight = harness.cellSize.height;
      // Preconditions: a full row of travel fits inside the slop, and the move
      // that crosses the slop can carry no vertical delta at all.
      expect(cellHeight, lessThan(kTouchSlop));
      final subSlopDy = cellHeight * 1.05;
      expect(subSlopDy, lessThan(kTouchSlop));
      const crossDx = 8.0;
      expect(crossDx, lessThan(subSlopDy));
      expect(
        math.sqrt(crossDx * crossDx + subSlopDy * subSlopDy),
        greaterThanOrEqualTo(kTouchSlop),
      );

      final start = globalCenterOfCell(
        harness.viewBox,
        harness.padding,
        harness.cellSize,
        4,
        2,
      );

      final gesture = await tester.startGesture(start);
      // Below the slop: a full row of travel, accumulated but not reported.
      await gesture.moveBy(Offset(0, subSlopDy));
      await tester.pump();
      expect(harness.wire.sent, isEmpty);

      // The crossing move is purely horizontal, so the vertical lock happens on
      // a zero vertical delta: the row accumulated above must still go out.
      await gesture.moveBy(const Offset(crossDx, 0));
      await tester.pump();
      expect(sentStrings(harness.wire), ['\x1b[A']);

      await gesture.up();
      await tester.pumpAndSettle();
    },
  );
}

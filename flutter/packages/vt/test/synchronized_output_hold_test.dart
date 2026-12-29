import 'dart:convert';
import 'dart:io';
import 'dart:math' as math;

import 'package:flutter/rendering.dart';
import 'package:flutter/services.dart';
import 'package:flutter/widgets.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:vt/vt.dart';

const _candidateMonospaceFonts = <String>[
  '/usr/share/fonts/truetype/dejavu/DejaVuSansMono.ttf',
  '/usr/share/fonts/TTF/DejaVuSansMono.ttf',
  '/usr/share/fonts/dejavu-sans-mono-fonts/DejaVuSansMono.ttf',
  '/usr/share/fonts/truetype/liberation/LiberationMono-Regular.ttf',
  '/System/Library/Fonts/SFNSMono.ttf',
  '/System/Library/Fonts/Monaco.ttf',
];

bool _fontLoaded = false;

Future<void> _ensureMonospaceFontLoaded() async {
  if (_fontLoaded) return;
  for (final path in _candidateMonospaceFonts) {
    final file = File(path);
    if (file.existsSync()) {
      final loader = FontLoader('VtSyncHoldMono')
        ..addFont(
          Future<ByteData>.value(
            ByteData.sublistView(Uint8List.fromList(file.readAsBytesSync())),
          ),
        );
      await loader.load();
      _fontLoaded = true;
      return;
    }
  }
}

class _CapturedFrame {
  const _CapturedFrame({
    required this.width,
    required this.height,
    required this.rgba,
  });

  final int width;
  final int height;
  final Uint8List rgba;
}

Future<_CapturedFrame> _captureBoundary(
  WidgetTester tester,
  GlobalKey boundaryKey,
) async {
  final boundary = tester.renderObject<RenderRepaintBoundary>(
    find.byKey(boundaryKey),
  );
  final captured = await tester.runAsync(() async {
    final image = boundary.toImageSync();
    try {
      final data = await image.toByteData();
      return _CapturedFrame(
        width: image.width,
        height: image.height,
        rgba: data!.buffer.asUint8List(),
      );
    } finally {
      image.dispose();
    }
  });
  return captured!;
}

double _pixelMatchRatio(_CapturedFrame a, _CapturedFrame b) {
  final w = math.min(a.width, b.width);
  final h = math.min(a.height, b.height);
  final total = w * h;
  if (total == 0) return 1.0;
  var matching = 0;
  for (var y = 0; y < h; y++) {
    final aRow = y * a.width * 4;
    final bRow = y * b.width * 4;
    for (var x = 0; x < w; x++) {
      final ao = aRow + x * 4;
      final bo = bRow + x * 4;
      if (a.rgba[ao] == b.rgba[bo] &&
          a.rgba[ao + 1] == b.rgba[bo + 1] &&
          a.rgba[ao + 2] == b.rgba[bo + 2]) {
        matching++;
      }
    }
  }
  return matching / total;
}

const _theme = TerminalTheme(
  cursor: Color(0xFFFFFFFF),
  foreground: Color(0xFFE0E0E0),
  background: Color(0xFF000000),
);

class _RepaintSignal extends ChangeNotifier {
  void trigger() => notifyListeners();
}

void _writeString(VtTerminal terminal, String text) {
  terminal.write(Uint8List.fromList(utf8.encode(text)));
}

void main() {
  setUpAll(_ensureMonospaceFontLoaded);

  testWidgets(
    'holds pre-sync frame across multi-chunk scrollback and paints final frame atomically on ?2026l',
    (tester) async {
      final terminal = VtTerminal(cols: 60, rows: 16);
      final repaint = _RepaintSignal();
      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        repaint.dispose();
        terminal.dispose();
      });

      _writeString(terminal, 'PRE_SYNC_LINE_1\r\nPRE_SYNC_LINE_2\r\n');

      await tester.pumpWidget(
        Directionality(
          textDirection: TextDirection.ltr,
          child: Center(
            child: SizedBox(
              width: 480,
              height: 320,
              child: RepaintBoundary(
                key: boundaryKey,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  theme: _theme,
                  textStyle: const TerminalStyle(
                    fontFamily: 'VtSyncHoldMono',
                    fontSize: 14,
                  ),
                  repaint: repaint,
                ),
              ),
            ),
          ),
        ),
      );
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final preSyncFrame = await _captureBoundary(tester, boundaryKey);

      // Begin DEC Mode 2026 synchronized output and stream chunk 1 (many lines).
      final chunk1 = StringBuffer('\x1b[?2026h\x1b[2J\x1b[3J\x1b[H');
      for (var i = 0; i < 40; i++) {
        chunk1.write('INTERMEDIATE_CHUNK_1_LINE_$i\r\n');
      }
      _writeString(terminal, chunk1.toString());
      repaint.trigger();
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final duringChunk1 = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, duringChunk1), 1.0);

      // Stream chunk 2 (more scrollback lines) while still inside ?2026h.
      final chunk2 = StringBuffer();
      for (var i = 0; i < 40; i++) {
        chunk2.write('INTERMEDIATE_CHUNK_2_LINE_$i\r\n');
      }
      _writeString(terminal, chunk2.toString());
      repaint.trigger();
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final duringChunk2 = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, duringChunk2), 1.0);

      // End synchronized output with final visible lines + ?2026l.
      final chunk3 = StringBuffer();
      for (var i = 0; i < 16; i++) {
        chunk3.write('FINAL_ATOMIC_LINE_${i.toString().padLeft(2, '0')} ############\r\n');
      }
      chunk3.write('\x1b[?2026l');
      _writeString(terminal, chunk3.toString());
      repaint.trigger();
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      expect(viewKey.currentState!.scrollbar.isAtBottom, isTrue);
      final postSyncFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, postSyncFrame), lessThan(0.98));
    },
  );

  testWidgets(
    'safety timeout releases sync-output hold when ?2026l never arrives',
    (tester) async {
      final terminal = VtTerminal(cols: 60, rows: 16);
      final repaint = _RepaintSignal();
      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        repaint.dispose();
        terminal.dispose();
      });

      _writeString(terminal, 'BEFORE_HANG\r\n');

      await tester.pumpWidget(
        Directionality(
          textDirection: TextDirection.ltr,
          child: Center(
            child: SizedBox(
              width: 480,
              height: 320,
              child: RepaintBoundary(
                key: boundaryKey,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  theme: _theme,
                  textStyle: const TerminalStyle(
                    fontFamily: 'VtSyncHoldMono',
                    fontSize: 14,
                  ),
                  repaint: repaint,
                ),
              ),
            ),
          ),
        ),
      );
      await tester.pump();

      final preSyncFrame = await _captureBoundary(tester, boundaryKey);

      // Enter ?2026h and write lots of content, but never send ?2026l.
      final buf = StringBuffer('\x1b[?2026h\x1b[2J\x1b[H');
      for (var i = 0; i < 16; i++) {
        buf.write('UNCLOSED_SYNC_LINE_$i ####################\r\n');
      }
      _writeString(terminal, buf.toString());
      repaint.trigger();
      await tester.pump(const Duration(milliseconds: 200));

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final heldFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, heldFrame), 1.0);

      // Advance past the 1000ms safety timeout.
      await tester.pump(const Duration(milliseconds: 900));
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final releasedFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, releasedFrame), lessThan(0.98));
    },
  );

  testWidgets(
    'captures sync-hold picture lazily in paint() and skips closed ?2026h/?2026l bursts',
    (tester) async {
      const textStyle = TerminalStyle(
        fontFamily: 'VtSyncHoldMono',
        fontSize: 14,
      );
      final measurePainter = TerminalPainter(
        theme: _theme,
        textStyle: textStyle,
      );
      final cellSize = measurePainter.cellSize;
      measurePainter.dispose();

      final viewWidth = (cellSize.width * 120).ceilToDouble();
      final viewHeight = (cellSize.height * 40).ceilToDouble();

      tester.view.devicePixelRatio = 1.0;
      tester.view.physicalSize = Size(viewWidth + 32, viewHeight + 32);
      addTearDown(() {
        tester.view.resetPhysicalSize();
        tester.view.resetDevicePixelRatio();
      });

      final terminal = VtTerminal(cols: 120, rows: 40);
      final repaint = _RepaintSignal();
      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        repaint.dispose();
        terminal.dispose();
      });

      _writeString(terminal, 'PRE_SYNC_LINE_1\r\nPRE_SYNC_LINE_2\r\n');

      await tester.pumpWidget(
        Directionality(
          textDirection: TextDirection.ltr,
          child: Center(
            child: SizedBox(
              width: viewWidth,
              height: viewHeight,
              child: RepaintBoundary(
                key: boundaryKey,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  theme: _theme,
                  textStyle: textStyle,
                  repaint: repaint,
                ),
              ),
            ),
          ),
        ),
      );
      await tester.pump();

      expect(terminal.cols, 120);
      expect(terminal.rows, 40);
      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      expect(viewKey.currentState!.syncHoldCaptureCount, 0);
      final preSyncFrame = await _captureBoundary(tester, boundaryKey);

      // One write with 200 closed ?2026h/?2026l pairs without pumping must not
      // eagerly record any sync-hold picture.
      final burst = StringBuffer();
      for (var i = 0; i < 200; i++) {
        burst.write('\x1b[?2026h\x1b[1;1HLINE $i\x1b[?2026l');
      }
      _writeString(terminal, burst.toString());
      expect(viewKey.currentState!.syncHoldCaptureCount, 0);

      // Enter an unclosed ?2026h without pumping: hold is active, still 0
      // captures until paint() actually runs.
      final unclosed = StringBuffer('\x1b[?2026h\x1b[2J\x1b[H');
      for (var row = 0; row < 40; row++) {
        unclosed.write(
          'FINAL_SYNC_ROW_${row.toString().padLeft(2, '0')} '
          '############################################################\r\n',
        );
      }
      _writeString(terminal, unclosed.toString());
      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      expect(viewKey.currentState!.syncHoldCaptureCount, 0);

      // First pump lazily captures the pre-sync frame exactly once.
      await tester.pump();
      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      expect(viewKey.currentState!.syncHoldCaptureCount, 1);
      final duringHold1 = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, duringHold1), 1.0);

      // Second pump (even with a repaint) reuses the cached sync-hold picture.
      tester
          .renderObject<RenderObject>(
            find.descendant(
              of: find.byKey(viewKey),
              matching: find.byWidgetPredicate(
                (w) => w is LeafRenderObjectWidget,
              ),
            ),
          )
          .markNeedsPaint();
      await tester.pump();
      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      expect(viewKey.currentState!.syncHoldCaptureCount, 1);
      final duringHold2 = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, duringHold2), 1.0);

      // Closing ?2026l + pump releases the hold and paints the final frame.
      _writeString(terminal, '\x1b[?2026l');
      repaint.trigger();
      await tester.pump();
      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final postSyncFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(preSyncFrame, postSyncFrame), lessThan(0.98));
    },
  );

  testWidgets(
    'in-place swap from ?2026h terminal to idle terminal paints new terminal frame immediately',
    (tester) async {
      final terminalA = VtTerminal(cols: 60, rows: 16);
      final terminalB = VtTerminal(cols: 60, rows: 16);
      final repaint = _RepaintSignal();
      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        repaint.dispose();
        terminalA.dispose();
        terminalB.dispose();
      });

      _writeString(terminalA, 'TERMINAL_A_PRE_SYNC\r\n');

      Widget buildView(VtTerminal terminal) {
        return Directionality(
          textDirection: TextDirection.ltr,
          child: Center(
            child: SizedBox(
              width: 480,
              height: 320,
              child: RepaintBoundary(
                key: boundaryKey,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  theme: _theme,
                  textStyle: const TerminalStyle(
                    fontFamily: 'VtSyncHoldMono',
                    fontSize: 14,
                  ),
                  repaint: repaint,
                ),
              ),
            ),
          ),
        );
      }

      await tester.pumpWidget(buildView(terminalA));
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final terminalAFrame = await _captureBoundary(tester, boundaryKey);

      // Put Terminal A into an unclosed ?2026h synchronized-output block.
      final heldA = StringBuffer('\x1b[?2026h\x1b[2J\x1b[H');
      for (var i = 0; i < 16; i++) {
        heldA.write('TERMINAL_A_HELD_$i ####################\r\n');
      }
      _writeString(terminalA, heldA.toString());
      repaint.trigger();
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final duringHoldA = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(terminalAFrame, duringHoldA), 1.0);

      // Populate idle Terminal B (not in ?2026h) with distinct content.
      final bufB = StringBuffer();
      for (var i = 0; i < 16; i++) {
        bufB.write('TERMINAL_B_INITIAL_$i ####################\r\n');
      }
      _writeString(terminalB, bufB.toString());

      // Swap VtTerminalView in place from Terminal A to idle Terminal B.
      await tester.pumpWidget(buildView(terminalB));
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final swappedFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(terminalAFrame, swappedFrame), lessThan(0.98));

      // An explicit repaint matches what the swap already painted.
      repaint.trigger();
      await tester.pump();
      final afterRepaintFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(swappedFrame, afterRepaintFrame), 1.0);
    },
  );

  testWidgets(
    'in-place swap from ?2026h terminal to another ?2026h terminal arms a fresh safety timer',
    (tester) async {
      const timeout = Duration(milliseconds: 500);
      final terminalA = VtTerminal(cols: 60, rows: 16);
      final terminalB = VtTerminal(cols: 60, rows: 16);
      final repaint = _RepaintSignal();
      final boundaryKey = GlobalKey();
      final viewKey = GlobalKey<VtTerminalViewState>();

      addTearDown(() {
        repaint.dispose();
        terminalA.dispose();
        terminalB.dispose();
      });

      final initA = StringBuffer();
      for (var i = 0; i < 16; i++) {
        initA.write('TERMINAL_A_INITIAL_$i ####################\r\n');
      }
      _writeString(terminalA, initA.toString());

      Widget buildView(VtTerminal terminal) {
        return Directionality(
          textDirection: TextDirection.ltr,
          child: Center(
            child: SizedBox(
              width: 480,
              height: 320,
              child: RepaintBoundary(
                key: boundaryKey,
                child: VtTerminalView(
                  terminal,
                  key: viewKey,
                  theme: _theme,
                  textStyle: const TerminalStyle(
                    fontFamily: 'VtSyncHoldMono',
                    fontSize: 14,
                  ),
                  repaint: repaint,
                  synchronizedOutputTimeout: timeout,
                ),
              ),
            ),
          ),
        );
      }

      await tester.pumpWidget(buildView(terminalA));
      await tester.pump();

      final terminalAFrame = await _captureBoundary(tester, boundaryKey);

      // Put Terminal A into ?2026h and advance 300ms (more than half the timeout).
      _writeString(terminalA, '\x1b[?2026h\x1b[2J\x1b[HTERMINAL_A_PENDING\r\n');
      repaint.trigger();
      await tester.pump(const Duration(milliseconds: 300));
      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);

      // Prepare Terminal B already inside an unclosed ?2026h block.
      _writeString(terminalB, 'TERMINAL_B_PRE_SWAP\r\n\x1b[?2026h');

      // Swap VtTerminalView in place from Terminal A to Terminal B.
      await tester.pumpWidget(buildView(terminalB));
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final heldBFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(terminalAFrame, heldBFrame), lessThan(0.98));

      // Write more content to Terminal B while still inside ?2026h and advance
      // 300ms (600ms since Terminal A entered ?2026h, but only 300ms of
      // Terminal B's fresh 500ms timeout).
      final syncB = StringBuffer('\x1b[2J\x1b[H');
      for (var i = 0; i < 16; i++) {
        syncB.write('TERMINAL_B_SYNC_LINE_$i ####################\r\n');
      }
      _writeString(terminalB, syncB.toString());
      repaint.trigger();
      await tester.pump(const Duration(milliseconds: 300));

      expect(viewKey.currentState!.isHoldingSyncOutput, isTrue);
      final duringHoldB = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(heldBFrame, duringHoldB), 1.0);

      // Advance past Terminal B's 500ms safety timeout: hold releases cleanly
      // and paints Terminal B's pending frame.
      await tester.pump(const Duration(milliseconds: 250));
      await tester.pump();

      expect(viewKey.currentState!.isHoldingSyncOutput, isFalse);
      final releasedBFrame = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(heldBFrame, releasedBFrame), lessThan(0.98));
      expect(_pixelMatchRatio(terminalAFrame, releasedBFrame), lessThan(0.98));

      repaint.trigger();
      await tester.pump();
      final afterRepaintB = await _captureBoundary(tester, boundaryKey);
      expect(_pixelMatchRatio(releasedBFrame, afterRepaintB), 1.0);
    },
  );
}

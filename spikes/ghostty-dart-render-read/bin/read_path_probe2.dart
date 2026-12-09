// Read-path probe v2: iteration-correct reads, scrollback via viewport scroll,
// kitty images with pixel geometry, alt screen read inside iteration.
import 'dart:convert';
import 'dart:typed_data';

import 'package:ghostty_dart/ghostty_dart.dart';

Uint8List b(String s) => Uint8List.fromList(utf8.encode(s));

/// Rows are single-use: read everything INSIDE the iteration.
List<Map<String, Object?>> snap(RenderState s, {bool dirtyOnly = false}) {
  final out = <Map<String, Object?>>[];
  final it = (dirtyOnly ? s.dirtyRows : s.allRows).iterator;
  while (it.moveNext()) {
    final r = it.current;
    final sb = StringBuffer();
    final w = <int>[];
    for (var x = 0; x < r.length; x++) {
      sb.write(r.textAt(x));
      w.add(r.widthAt(x).index);
    }
    out.add({
      'idx': r.index,
      'vy': r.viewportY,
      'dirty': r.isDirty,
      'len': r.length,
      'text': sb.toString().trimRight(),
      'w': w.take(12).join(','),
      'fg0': r.foregroundRgbAt(0)?.toString(),
      'bg0': r.backgroundRgbAt(0)?.toString(),
    });
  }
  return out;
}

void section(String name, void Function() body) {
  print('\n--- $name');
  try {
    body();
  } catch (e) {
    print('  EXCEPTION: ${e.runtimeType}: $e');
  }
}

void main() {
  final t = VtTerminal(cols: 80, rows: 24);
  final state = RenderState();
  try {
    section('B2. rows read INSIDE iteration (single-use handles)', () {
      t.write(b('hello \x1b[1;32mgreen\x1b[0m world\r\n'));
      t.write(b('CJK:\u4e2d\u6587\u5b57 mixed\r\n'));
      state.update(t);
      for (final r in snap(state).take(2)) {
        print('  $r');
      }
    });

    section('D2. incremental dirty after markClean', () {
      state.markClean();
      print('  after markClean: dirty=${state.dirty} dirtyRows=${snap(state, dirtyOnly: true).length}');
      t.write(b('one line\r\n'));
      state.update(t);
      final d = snap(state, dirtyOnly: true);
      print('  after 1 line: dirty=${state.dirty} dirtyRows=${d.length} -> '
          '${d.map((r) => r['idx']).toList()}');
    });

    section('I2. scrollback = viewport scroll, not scrollback rows', () {
      t.write(b('\x1b[2J\x1b[H'));
      for (var i = 0; i < 80; i++) {
        t.write(b('scroll line $i\r\n'));
      }
      state.update(t);
      final sb = t.scrollbar;
      print('  scrollbar total=${sb.total} offset=${sb.offset} length=${sb.length} atBottom=${sb.isAtBottom}');
      final bottom = snap(state);
      print('  at bottom: rows=${bottom.length} first="${bottom.first['text']}" last="${bottom.last['text']}"');
      t.scrollViewport(const ScrollByRows(-40));
      state.update(t);
      final up = snap(state);
      print('  after scroll -40: rows=${up.length} first="${up.first['text']}" (viewportY=${up.first['vy']}) dirty=${state.dirty}');
      t.scrollViewport(const ScrollToBottom());
      state.update(t);
      print('  back to bottom: "${snap(state).first['text']}"');
    });

    section('F2. kitty image needs pixel geometry', () {
      final rgba = Uint8List.fromList([
        255, 0, 0, 255, 0, 255, 0, 255,
        0, 0, 255, 255, 255, 255, 0, 255,
      ]);
      final payload = base64.encode(rgba);
      t.resize(80, 24, cellWidthPx: 9, cellHeightPx: 18);
      t.write(b('before image\r\n'));
      t.write(b('\x1b_Ga=T,f=32,s=2,v=2,i=1;' + payload + '\x1b\\'));
      state.update(t);
      print('  RenderState: gen=${state.imagePlacementsGeneration} placements=${state.imagePlacements().length}');
      final p = state.imagePlacements();
      if (p.isNotEmpty) print('  placement[0]=${p.first}');
    });

    section('J2. alt screen read inside iteration', () {
      t.write(b('\x1b[?1049h'));
      t.write(b('ALTERNATE\r\n'));
      state.update(t);
      final rows = snap(state);
      print('  alt: first="${rows.first['text']}" second="${rows[1]['text']}"');
      t.write(b('\x1b[?1049l'));
      state.update(t);
      print('  back on main: first="${snap(state).first['text']}"');
    });

    section('K. cursor + modes + px', () {
      print('  cursor=${state.cursor}');
      print('  cursorX=${t.cursorX} cursorY=${t.cursorY} visible=${t.isCursorVisible}');
      print('  size=${t.cols}x${t.rows} px=${t.widthPx}x${t.heightPx}');
    });
  } finally {
    state.dispose();
    t.dispose();
  }
  print('\nprobe v2 done');
}

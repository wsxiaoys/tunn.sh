// Read-path probe: can our renderer be driven from ghostty_dart's RenderState?
// Answers: frame read, dirty/incremental, colors, cursor, wide chars,
// image placements, overscan, scrollback reach, resize.
import 'dart:convert';
import 'dart:typed_data';

import 'package:ghostty_dart/ghostty_dart.dart';

Uint8List b(String s) => Uint8List.fromList(utf8.encode(s));

void section(String name, void Function() body) {
  print('\n--- $name');
  try {
    body();
  } catch (e) {
    print('  EXCEPTION: ${e.runtimeType}: $e');
  }
}

void main() {
  print('libghosttyVtVersion = $libghosttyVtVersion');
  final t = VtTerminal(cols: 80, rows: 24);
  final state = RenderState();
  try {
    section('A. construct', () {
      print('  cols=${t.cols} rows=${t.rows}');
    });

    section('B. plain text + SGR + wide char -> rows/cells', () {
      t.write(b('hello \x1b[1;32mgreen\x1b[0m world\r\n'));
      t.write(b('CJK:\u4e2d\u6587\u5b57 mixed\r\n'));
      t.write(b('third line\r\n'));
      state.update(t);
      final rows = state.allRows.toList();
      print('  allRows=${rows.length}  state.dirty=${state.dirty}');
      for (final r in rows.take(3)) {
        final text = StringBuffer();
        final widths = <int>[];
        for (var x = 0; x < r.length; x++) {
          text.write(r.textAt(x));
          widths.add(r.widthAt(x).index);
        }
        print('  row idx=${r.index} viewportY=${r.viewportY} '
            'isDirty=${r.isDirty} len=${r.length} text="${text.toString()}" '
            'widths=[${widths.take(14).join(",")}]');
      }
    });

    section('C. colours we can paint ourselves', () {
      final r = state.allRows.first;
      print('  fg(0)=${r.foregroundRgbAt(0)} bg(0)=${r.backgroundRgbAt(0)}');
      print('  fg(6)=${r.foregroundRgbAt(6)} bg(6)=${r.backgroundRgbAt(6)}');
      print('  colors=${state.colors}');
    });

    section('D. dirty / incremental (the whole point)', () {
      final beforeClean =
          state.allRows.where((r) => r.isDirty).length;
      print('  dirty rows before markClean = $beforeClean (all=${state.allRows.length})');
      state.markClean();
      print('  after markClean: dirtyRows=${state.dirtyRows.length} '
          'anyRowDirty=${state.allRows.any((r) => r.isDirty)} dirty=${state.dirty}');
      t.write(b('one short line\r\n'));
      state.update(t);
      final d = state.dirtyRows.toList();
      print('  after 1 line written: dirtyRows=${d.length} '
          'indices=[${d.map((r) => r.index).join(",")}] dirty=${state.dirty}');
    });

    section('E. cursor', () {
      print('  cursor=${state.cursor}');
    });

    section('F. kitty image placements', () {
      // f=32 raw RGBA 2x2
      final rgba = Uint8List.fromList([255,0,0,255, 0,255,0,255, 0,0,255,255, 255,255,0,255]);
      final payload = base64.encode(rgba);
      t.write(b('\x1b_Ga=T,f=32,s=2,v=2,i=1,q=2;' + payload + '\x1b\\'));
      state.update(t);
      print('  gen=${state.imagePlacementsGeneration} '
          'placements=${state.imagePlacements().length}');
      final p = state.imagePlacements();
      if (p.isNotEmpty) print('  placement[0]=${p.first}');
    });

    section('G. overscan (smooth scroll edges)', () {
      print('  overscan=${state.overscan} request=${state.overscanRequest}');
    });

    section('H. resize with pixels', () {
      t.resize(120, 40, cellWidthPx: 9, cellHeightPx: 18);
      print('  now ${t.cols}x${t.rows}');
      state.update(t);
      print('  rows=${state.cols}x${state.rows} allRows=${state.allRows.length}');
    });

    section('I. scrollback reach (renderer needs history)', () {
      for (var i = 0; i < 80; i++) {
        t.write(b('line $i\r\n'));
      }
      state.update(t);
      final rows = state.allRows.toList();
      print('  allRows=${rows.length} (viewport rows=${state.rows})');
      print('  first row: index=${rows.first.index} viewportY=${rows.first.viewportY} '
          'text="${rows.first.textAt(0)}${rows.first.textAt(1)}${rows.first.textAt(2)}${rows.first.textAt(3)}${rows.first.textAt(4)}${rows.first.textAt(5)}"');
      print('  last  row: index=${rows.last.index} viewportY=${rows.last.viewportY}');
    });

    section('J. alt screen swap', () {
      t.write(b('\x1b[?1049h'));
      t.write(b('ALTERNATE\r\n'));
      state.update(t);
      print('  first row text now = "${state.allRows.first.textAt(0)}${state.allRows.first.textAt(1)}${state.allRows.first.textAt(2)}${state.allRows.first.textAt(3)}${state.allRows.first.textAt(4)}${state.allRows.first.textAt(5)}${state.allRows.first.textAt(6)}${state.allRows.first.textAt(7)}${state.allRows.first.textAt(8)}"');
      t.write(b('\x1b[?1049l'));
    });
  } finally {
    state.dispose();
    t.dispose();
  }
  print('\nprobe done');
}

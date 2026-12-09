import 'dart:convert';
import 'dart:typed_data';
import 'package:ghostty_dart/ghostty_dart.dart';
Uint8List b(String s) => Uint8List.fromList(utf8.encode(s));
String row0(RenderState s) {
  final it = s.allRows.iterator;
  if (!it.moveNext()) return '<no rows>';
  final r = it.current;
  final sb = StringBuffer();
  for (var x = 0; x < r.length; x++) { sb.write(r.textAt(x)); }
  return '"${sb.toString().trimRight()}" isDirty=${r.isDirty}';
}
void main() {
  final t = VtTerminal(cols: 40, rows: 6);
  final s = RenderState();
  try {
    t.write(b('MAIN-LINE\r\n'));
    s.update(t);
    print('main:        ${row0(s)}');
    t.write(b('\x1b[?1049h'));
    s.update(t);
    print('after 1049h: ${row0(s)}  cursor=(${t.cursorX},${t.cursorY}) dirty=${s.dirty}');
    t.write(b('ALT-LINE\r\n'));
    s.update(t);
    print('after write: ${row0(s)}  cursor=(${t.cursorX},${t.cursorY})');
    t.write(b('\x1b[?1049h\x1b[2J\x1b[HALT2\r\n'));
    s.update(t);
    print('retry 1049h: ${row0(s)}');
    t.write(b('\x1b[?1049l'));
    s.update(t);
    print('after 1049l: ${row0(s)}');
  } finally { s.dispose(); t.dispose(); }
}

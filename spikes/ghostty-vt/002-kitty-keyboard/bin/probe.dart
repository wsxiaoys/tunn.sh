// SPDX-License-Identifier: MIT
//
// 002-kitty-keyboard probe (shares the 001 graphics project's pubspec).
//
// 1. Feeds `CSI ? u` and reads the pty reply bytes (the flags query).
// 2. Pushes flags with `CSI > 5 u` and re-reads kittyKeyboardFlags.
// 3. Encodes a modifier chord and arrow keys with the Kitty flags off and
//    on, and prints the byte pairs so they can be compared byte for byte.

import 'dart:convert';

import 'package:ghostty_dart/ghostty_dart.dart';

void main() {
  final replies = <int>[];
  final terminal = VtTerminal(cols: 80, rows: 24);
  terminal.onWritePty = (bytes) => replies.addAll(bytes);

  print('== 1. flags query: CSI ? u ==');
  print('flags before query: ${terminal.kittyKeyboardFlags} '
      '(value ${terminal.kittyKeyboardFlags.value})');
  terminal.write(utf8.encode('\x1b[?u'));
  final queryReply = _drain(replies);
  print('pty reply bytes: ${_bytes(queryReply)}');
  print('pty reply as text: '
      '${_escape(utf8.decode(queryReply, allowMalformed: true))}');
  print('reply is non-empty: ${queryReply.isNotEmpty}');

  print('');
  print('== 2. push flags: CSI > 5 u ==');
  terminal.write(utf8.encode('\x1b[>5u'));
  final pushReply = _drain(replies);
  print('kittyKeyboardFlags after push: ${terminal.kittyKeyboardFlags} '
      '(value ${terminal.kittyKeyboardFlags.value})');
  print('push reply bytes: ${_bytes(pushReply)} (a push has no reply)');
  print('  disambiguate: ${terminal.kittyKeyboardFlags.containsAll(KittyKeyboardFlags.disambiguate)}');
  print('  reportEvents: ${terminal.kittyKeyboardFlags.containsAll(KittyKeyboardFlags.reportEvents)}');
  print('  reportAlternates: ${terminal.kittyKeyboardFlags.containsAll(KittyKeyboardFlags.reportAlternates)}');
  print('  reportAll: ${terminal.kittyKeyboardFlags.containsAll(KittyKeyboardFlags.reportAll)}');

  print('');
  print('== 3. KeyEncoder: same events under flags off vs on ==');
  final encoder = KeyEncoder();

  // Flags on: resync the encoder from the terminal (which holds flags 5).
  encoder.setFromTerminal(terminal);
  final onFlags = terminal.kittyKeyboardFlags.value;
  final on = <String, String>{
    for (final e in _events) e.name: _show(encoder.encode(e.event)),
  };

  // Flags off: pop them (CSI < u) and resync.
  terminal.write(utf8.encode('\x1b[<u'));
  _drain(replies);
  encoder.setFromTerminal(terminal);
  print('flags OFF kittyKeyboardFlags=${terminal.kittyKeyboardFlags.value}  '
      'flags ON kittyKeyboardFlags=$onFlags');
  final off = <String, String>{
    for (final e in _events) e.name: _show(encoder.encode(e.event)),
  };

  // Flags all (31): configure directly, to show the report-all effect too.
  encoder.configure(kittyFlags: KittyKeyboardFlags.all);
  final all = <String, String>{
    for (final e in _events) e.name: _show(encoder.encode(e.event)),
  };

  print('');
  print('event            | flags OFF (0)        | flags ON (5)          '
      '| flags ALL (31)        | OFF!=ON');
  for (final e in _events) {
    final differs = off[e.name] != on[e.name];
    print('${e.name.padRight(16)} | ${off[e.name]!.padRight(20)} | '
        '${on[e.name]!.padRight(21)} | ${all[e.name]!.padRight(21)} | '
        '${differs ? 'DIFFER' : 'same'}');
  }

  encoder.dispose();
  terminal.dispose();

  final chordDiffers = off['Ctrl+Shift+X'] != on['Ctrl+Shift+X'];
  print('');
  print('== assertions ==');
  print('flags query replied: ${queryReply.isNotEmpty}');
  print('push reflected flags 5: ${onFlags == 5}');
  print('Ctrl+Shift+X differs between flags OFF and ON: $chordDiffers');
  print('002 kitty-keyboard '
      '${{true: 'PASS (chord encoding changes with the flags)', false: 'FAIL'}[chordDiffers]}');
}

/// The events the matrix encodes, in display order.
final _events = <_Named>[
  _Named('Ctrl+Shift+X', const VtKeyEvent(
    key: VtKey.x,
    modifiers: KeyModifiers(ctrl: true, shift: true),
    text: 'X',
    unshiftedCodepoint: 0x78,
  )),
  _Named('ArrowUp', const VtKeyEvent(key: VtKey.arrowUp)),
  _Named('Ctrl+ArrowUp', const VtKeyEvent(
    key: VtKey.arrowUp,
    modifiers: KeyModifiers(ctrl: true),
  )),
  _Named('Escape', const VtKeyEvent(key: VtKey.escape)),
  _Named("'a' (text)", const VtKeyEvent(
    key: VtKey.a,
    text: 'a',
    unshiftedCodepoint: 0x61,
  )),
];

class _Named {
  _Named(this.name, this.event);
  final String name;
  final VtKeyEvent event;
}

List<int> _drain(List<int> sink) {
  final out = List<int>.of(sink);
  sink.clear();
  return out;
}

String _bytes(List<int> bytes) =>
    '[${bytes.map((b) => '0x${b.toRadixString(16).padLeft(2, '0')}').join(' ')}]';

String _show(List<int> bytes) =>
    '${_escape(String.fromCharCodes(bytes))} ${_bytes(bytes)}';

String _escape(String text) => text
    .replaceAll('\x1b', r'ESC')
    .replaceAll('\x07', r'BEL')
    .replaceAll('\r', r'\r')
    .replaceAll('\n', r'\n');

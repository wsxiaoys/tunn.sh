// ignore_for_file: avoid_print

import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:ghostty_dart/ghostty_dart.dart';
import 'package:vt/vt.dart';

Uint8List _bytes(String s) => Uint8List.fromList(utf8.encode(s));

String _hex(Uint8List bytes) => bytes.isEmpty
    ? '<empty>'
    : bytes.map((b) => b.toRadixString(16).padLeft(2, '0')).join(' ');

String _readable(Uint8List bytes) {
  if (bytes.isEmpty) return '<empty>';
  final buf = StringBuffer();
  for (final b in bytes) {
    if (b == 0x1b) {
      buf.write('ESC');
    } else if (b >= 0x20 && b <= 0x7e) {
      buf.writeCharCode(b);
    } else {
      buf.write('\\x${b.toRadixString(16).padLeft(2, '0')}');
    }
  }
  return buf.toString();
}

KeyDownEvent _down(
  PhysicalKeyboardKey physical,
  LogicalKeyboardKey logical, {
  String? character,
}) => KeyDownEvent(
  physicalKey: physical,
  logicalKey: logical,
  character: character,
  timeStamp: Duration.zero,
);

KeyRepeatEvent _repeat(
  PhysicalKeyboardKey physical,
  LogicalKeyboardKey logical, {
  String? character,
}) => KeyRepeatEvent(
  physicalKey: physical,
  logicalKey: logical,
  character: character,
  timeStamp: Duration.zero,
);

KeyUpEvent _up(PhysicalKeyboardKey physical, LogicalKeyboardKey logical) =>
    KeyUpEvent(
      physicalKey: physical,
      logicalKey: logical,
      timeStamp: Duration.zero,
    );

void main() {
  test('Kitty flags OFF (default): Ctrl+C -> 0x03, plain i -> 0x69, Ctrl+I fixterms', () {
    final terminal = VtTerminal(cols: 80, rows: 24);
    final keyboard = VtKeyboard(terminal);
    try {
      expect(terminal.kittyKeyboardFlags, KittyKeyboardFlags.disabled);

      const ctrlC = VtKeyEvent(
        key: VtKey.c,
        modifiers: KeyModifiers.ctrl,
        text: 'c',
        unshiftedCodepoint: 0x63,
      );
      const ctrlI = VtKeyEvent(
        key: VtKey.i,
        modifiers: KeyModifiers.ctrl,
        text: 'i',
        unshiftedCodepoint: 0x69,
      );
      const plainI = VtKeyEvent(
        key: VtKey.i,
        text: 'i',
        unshiftedCodepoint: 0x69,
      );

      final ctrlCBytes = keyboard.encode(ctrlC);
      final ctrlIBytes = keyboard.encode(ctrlI);
      final plainIBytes = keyboard.encode(plainI);
      print('kitty OFF Ctrl+C:  ${_hex(ctrlCBytes)} (${_readable(ctrlCBytes)})');
      print('kitty OFF Ctrl+I:  ${_hex(ctrlIBytes)} (${_readable(ctrlIBytes)})');
      print('kitty OFF plain i: ${_hex(plainIBytes)} (${_readable(plainIBytes)})');

      expect(ctrlCBytes, Uint8List.fromList([0x03]));
      expect(plainIBytes, Uint8List.fromList([0x69]));
      // libghostty-vt applies fixterms in legacy mode for Ctrl+I so it does not
      // collide with Tab (0x09), emitting CSI 105;5u even when Kitty flags are OFF.
      expect(utf8.decode(ctrlIBytes), '\x1b[105;5u');
    } finally {
      keyboard.dispose();
      terminal.dispose();
    }
  });

  test(
    'Kitty flags ON: >5u + modifyOtherKeys disambiguates Ctrl+C/Ctrl+I, >7u/>15u distinguishes press/repeat/release',
    () {
      final terminal = VtTerminal(cols: 80, rows: 24);
      final keyboard = VtKeyboard(terminal);
      try {
        // Push disambiguate (1) | reportAlternates (4) = 5, plus modifyOtherKeys state 2.
        terminal.write(_bytes('\x1b[>5u\x1b[>4;2m'));
        expect(
          terminal.kittyKeyboardFlags,
          KittyKeyboardFlags.disambiguate | KittyKeyboardFlags.reportAlternates,
        );

        const ctrlC = VtKeyEvent(
          key: VtKey.c,
          modifiers: KeyModifiers.ctrl,
          text: 'c',
          unshiftedCodepoint: 0x63,
        );
        const ctrlI = VtKeyEvent(
          key: VtKey.i,
          modifiers: KeyModifiers.ctrl,
          text: 'i',
          unshiftedCodepoint: 0x69,
        );
        const plainI = VtKeyEvent(
          key: VtKey.i,
          text: 'i',
          unshiftedCodepoint: 0x69,
        );

        final ctrlC5u = keyboard.encode(ctrlC);
        final ctrlI5u = keyboard.encode(ctrlI);
        final plainI5u = keyboard.encode(plainI);
        print(
          'kitty ON (>5u + modifyOtherKeys) Ctrl+C:  ${_hex(ctrlC5u)} (${_readable(ctrlC5u)})',
        );
        print(
          'kitty ON (>5u + modifyOtherKeys) Ctrl+I:  ${_hex(ctrlI5u)} (${_readable(ctrlI5u)})',
        );
        print(
          'kitty ON (>5u + modifyOtherKeys) plain i: ${_hex(plainI5u)} (${_readable(plainI5u)})',
        );

        expect(utf8.decode(ctrlC5u), '\x1b[99;5u');
        expect(utf8.decode(ctrlI5u), '\x1b[105;5u');
        // Without reportAll (8), plain 'i' remains 'i' (0x69).
        expect(plainI5u, Uint8List.fromList([0x69]));

        // Push flags including reportEvents (2): disambiguate|reportEvents|reportAlternates = 7.
        terminal.write(_bytes('\x1b[>7u'));
        expect(
          terminal.kittyKeyboardFlags,
          KittyKeyboardFlags.disambiguate |
              KittyKeyboardFlags.reportEvents |
              KittyKeyboardFlags.reportAlternates,
        );

        final pressBytes = keyboard.encode(
          ctrlI.copyWith(action: KeyAction.press),
        );
        final repeatBytes = keyboard.encode(
          ctrlI.copyWith(action: KeyAction.repeat),
        );
        final releaseBytes = keyboard.encode(
          ctrlI.copyWith(action: KeyAction.release),
        );
        print(
          'kitty ON (>7u) Ctrl+I press:   ${_hex(pressBytes)} (${_readable(pressBytes)})',
        );
        print(
          'kitty ON (>7u) Ctrl+I repeat:  ${_hex(repeatBytes)} (${_readable(repeatBytes)})',
        );
        print(
          'kitty ON (>7u) Ctrl+I release: ${_hex(releaseBytes)} (${_readable(releaseBytes)})',
        );

        expect(pressBytes, isNotEmpty);
        expect(repeatBytes, isNotEmpty);
        expect(releaseBytes, isNotEmpty);
        expect(pressBytes, isNot(repeatBytes));
        expect(pressBytes, isNot(releaseBytes));
        expect(repeatBytes, isNot(releaseBytes));

        // Push flags including reportAll (8): disambiguate|reportEvents|reportAlternates|reportAll = 15.
        terminal.write(_bytes('\x1b[>15u'));
        expect(
          terminal.kittyKeyboardFlags,
          KittyKeyboardFlags.disambiguate |
              KittyKeyboardFlags.reportEvents |
              KittyKeyboardFlags.reportAlternates |
              KittyKeyboardFlags.reportAll,
        );
        final plainIPress15u = keyboard.encode(
          plainI.copyWith(action: KeyAction.press),
        );
        final plainIRepeat15u = keyboard.encode(
          plainI.copyWith(action: KeyAction.repeat),
        );
        final plainIRelease15u = keyboard.encode(
          plainI.copyWith(action: KeyAction.release),
        );
        print(
          'kitty ON (>15u) plain i press:   ${_hex(plainIPress15u)} (${_readable(plainIPress15u)})',
        );
        print(
          'kitty ON (>15u) plain i repeat:  ${_hex(plainIRepeat15u)} (${_readable(plainIRepeat15u)})',
        );
        print(
          'kitty ON (>15u) plain i release: ${_hex(plainIRelease15u)} (${_readable(plainIRelease15u)})',
        );
        expect(plainIPress15u, isNot(Uint8List.fromList([0x69])));
        expect(plainIPress15u, isNot(plainIRepeat15u));
        expect(plainIPress15u, isNot(plainIRelease15u));
        expect(plainIRepeat15u, isNot(plainIRelease15u));
      } finally {
        keyboard.dispose();
        terminal.dispose();
      }
    },
  );

  test(
    'modifier-only chord: empty in legacy mode, non-empty with reportEvents|reportAll',
    () {
      final terminal = VtTerminal(cols: 80, rows: 24);
      final keyboard = VtKeyboard(terminal);
      try {
        const loneCtrl = VtKeyEvent(
          key: VtKey.controlLeft,
          modifiers: KeyModifiers.ctrl,
        );

        final legacyBytes = keyboard.encode(loneCtrl);
        print('lone Ctrl legacy: ${_hex(legacyBytes)}');
        expect(legacyBytes, isEmpty);

        // Per Kitty keyboard protocol, modifier-only keys require reportAll (8).
        terminal.write(_bytes('\x1b[>2u'));
        final reportEventsOnly = keyboard.encode(loneCtrl);
        print('lone Ctrl (>2u reportEvents): ${_hex(reportEventsOnly)}');
        expect(reportEventsOnly, isEmpty);

        terminal.write(_bytes('\x1b[>10u'));
        final reportAllAndEvents = keyboard.encode(loneCtrl);
        print(
          'lone Ctrl (>10u reportEvents|reportAll): ${_hex(reportAllAndEvents)} (${_readable(reportAllAndEvents)})',
        );
        expect(reportAllAndEvents, isNotEmpty);
        expect(utf8.decode(reportAllAndEvents), '\x1b[57442;5u');
      } finally {
        keyboard.dispose();
        terminal.dispose();
      }
    },
  );

  test('OptionAsAlt on macOS: both encodes ESC+w, default none drops Alt', () {
    final terminal = VtTerminal(cols: 80, rows: 24);
    final kbBoth = VtKeyboard(terminal, optionAsAlt: OptionAsAlt.both);
    final kbNone = VtKeyboard(terminal);
    final hw = HardwareKeyboard();
    try {
      hw.handleKeyEvent(
        _down(PhysicalKeyboardKey.altLeft, LogicalKeyboardKey.altLeft),
      );
      final wDown = _down(
        PhysicalKeyboardKey.keyW,
        LogicalKeyboardKey.keyW,
        character: 'w',
      );

      final mapperBoth = VtKeyEventMapper(
        keyboard: hw,
        platform: TargetPlatform.macOS,
        optionAsAlt: OptionAsAlt.both,
      );
      final mapperNone = VtKeyEventMapper(
        keyboard: hw,
        platform: TargetPlatform.macOS,
      );

      final eventBoth = mapperBoth.map(wDown);
      final eventNone = mapperNone.map(wDown);

      expect(eventBoth.modifiers.hasAlt, isTrue);
      expect(eventNone.modifiers.hasAlt, isFalse);

      final bytesBoth = kbBoth.encode(eventBoth);
      final bytesNone = kbNone.encode(eventNone);
      print(
        'macOS Option+w (OptionAsAlt.both): ${_hex(bytesBoth)} (${_readable(bytesBoth)})',
      );
      print(
        'macOS Option+w (OptionAsAlt.none): ${_hex(bytesNone)} (${_readable(bytesNone)})',
      );

      expect(bytesBoth, Uint8List.fromList([0x1b, 0x77]));
      expect(bytesNone, Uint8List.fromList([0x77]));
    } finally {
      kbBoth.dispose();
      kbNone.dispose();
      terminal.dispose();
    }
  });

  test('paste: mode 2004 wraps in ESC[200~...ESC[201~, mode off is bare', () {
    final terminal = VtTerminal(cols: 80, rows: 24);
    final keyboard = VtKeyboard(terminal);
    final captured = <Uint8List>[];
    terminal.onWritePty = (data) => captured.add(Uint8List.fromList(data));
    try {
      final bareResult = keyboard.paste('hello');
      expect(bareResult, PasteResult.pasted);
      final bareBytes = captured.removeLast();
      print(
        'paste (2004 OFF):       ${_hex(bareBytes)} (${_readable(bareBytes)})',
      );
      expect(utf8.decode(bareBytes), 'hello');

      terminal.write(_bytes('\x1b[?2004h'));
      final bracketedResult = keyboard.paste('hello');
      expect(bracketedResult, PasteResult.pasted);
      final bracketedBytes = captured.removeLast();
      print(
        'paste (2004 ON):        ${_hex(bracketedBytes)} (${_readable(bracketedBytes)})',
      );
      expect(utf8.decode(bracketedBytes), '\x1b[200~hello\x1b[201~');

      terminal.write(_bytes('\x1b[?2004l'));
      final bareAgainResult = keyboard.paste('world');
      expect(bareAgainResult, PasteResult.pasted);
      final bareAgainBytes = captured.removeLast();
      print(
        'paste (2004 OFF again): ${_hex(bareAgainBytes)} (${_readable(bareAgainBytes)})',
      );
      expect(utf8.decode(bareAgainBytes), 'world');
    } finally {
      keyboard.dispose();
      terminal.dispose();
    }
  });

  test(
    'flagsFollowTheTerminal: mid-session flag changes affect next encode',
    () {
      final terminal = VtTerminal(cols: 80, rows: 24);
      final keyboard = VtKeyboard(terminal);
      try {
        const ctrlC = VtKeyEvent(
          key: VtKey.c,
          modifiers: KeyModifiers.ctrl,
          text: 'c',
          unshiftedCodepoint: 0x63,
        );
        const ctrlIRelease = VtKeyEvent(
          key: VtKey.i,
          action: KeyAction.release,
          modifiers: KeyModifiers.ctrl,
          unshiftedCodepoint: 0x69,
        );

        final ctrlCBefore = keyboard.encode(ctrlC);
        final ctrlIRelBefore = keyboard.encode(ctrlIRelease);
        print(
          'flagsFollowTheTerminal before push Ctrl+C:         ${_hex(ctrlCBefore)} (${_readable(ctrlCBefore)})',
        );
        print(
          'flagsFollowTheTerminal before push Ctrl+I release: ${_hex(ctrlIRelBefore)}',
        );
        expect(ctrlCBefore, Uint8List.fromList([0x03]));
        expect(ctrlIRelBefore, isEmpty);

        // Push Kitty disambiguate | reportEvents | reportAlternates (>7u) mid-session.
        terminal.write(_bytes('\x1b[>7u'));
        final ctrlCAfterPush = keyboard.encode(ctrlC);
        final ctrlIRelAfterPush = keyboard.encode(ctrlIRelease);
        print(
          'flagsFollowTheTerminal after >7u Ctrl+C:           ${_hex(ctrlCAfterPush)} (${_readable(ctrlCAfterPush)})',
        );
        print(
          'flagsFollowTheTerminal after >7u Ctrl+I release:   ${_hex(ctrlIRelAfterPush)} (${_readable(ctrlIRelAfterPush)})',
        );
        expect(utf8.decode(ctrlCAfterPush), '\x1b[99;5u');
        expect(utf8.decode(ctrlIRelAfterPush), '\x1b[105;5:3u');

        // Pop Kitty flags back to disabled mid-session.
        terminal.write(_bytes('\x1b[<u'));
        final ctrlCAfterPop = keyboard.encode(ctrlC);
        final ctrlIRelAfterPop = keyboard.encode(ctrlIRelease);
        print(
          'flagsFollowTheTerminal after <u Ctrl+C:            ${_hex(ctrlCAfterPop)} (${_readable(ctrlCAfterPop)})',
        );
        print(
          'flagsFollowTheTerminal after <u Ctrl+I release:    ${_hex(ctrlIRelAfterPop)}',
        );
        expect(ctrlCAfterPop, Uint8List.fromList([0x03]));
        expect(ctrlIRelAfterPop, isEmpty);
      } finally {
        keyboard.dispose();
        terminal.dispose();
      }
    },
  );

  test(
    'VtKeyEventMapper: actions, unknown physical keys, sanitisation, Shift consumed, extraModifiers',
    () {
      final hw = HardwareKeyboard();
      final mapper = VtKeyEventMapper(
        keyboard: hw,
        platform: TargetPlatform.linux,
      );

      // Action mapping: press, repeat, release.
      final downEvt = mapper.map(
        _down(PhysicalKeyboardKey.keyA, LogicalKeyboardKey.keyA, character: 'a'),
      );
      final repeatEvt = mapper.map(
        _repeat(
          PhysicalKeyboardKey.keyA,
          LogicalKeyboardKey.keyA,
          character: 'a',
        ),
      );
      final upEvt = mapper.map(
        _up(PhysicalKeyboardKey.keyA, LogicalKeyboardKey.keyA),
      );
      expect(downEvt.action, KeyAction.press);
      expect(downEvt.key, VtKey.a);
      expect(downEvt.text, 'a');
      expect(downEvt.unshiftedCodepoint, 0x61);
      expect(downEvt.consumedModifiers, KeyModifiers.none);
      expect(repeatEvt.action, KeyAction.repeat);
      expect(upEvt.action, KeyAction.release);
      expect(upEvt.text, isEmpty);

      // Unknown physical key -> VtKey.unidentified, never throws.
      const unknownPhysical = PhysicalKeyboardKey(0x99999999);
      final unknownEvt = mapper.map(
        _down(unknownPhysical, LogicalKeyboardKey.keyA, character: 'a'),
      );
      expect(unknownEvt.key, VtKey.unidentified);
      expect(unknownEvt.text, 'a');

      // encodableCharacter sanitisation: drops C0, DEL, macOS U+F700-U+F8FF.
      expect(VtKeyEventMapper.encodableCharacter(null), '');
      expect(VtKeyEventMapper.encodableCharacter(''), '');
      expect(VtKeyEventMapper.encodableCharacter('\x00'), '');
      expect(VtKeyEventMapper.encodableCharacter('\x1b'), '');
      expect(VtKeyEventMapper.encodableCharacter('\x7f'), '');
      expect(VtKeyEventMapper.encodableCharacter('\uF700'), '');
      expect(VtKeyEventMapper.encodableCharacter('\uF8FF'), '');
      expect(VtKeyEventMapper.encodableCharacter('a'), 'a');
      expect(VtKeyEventMapper.encodableCharacter('é'), 'é');

      // Shift consumed when it changes the text ('A' from keyA).
      hw.handleKeyEvent(
        _down(PhysicalKeyboardKey.shiftRight, LogicalKeyboardKey.shiftRight),
      );
      final shiftedA = mapper.map(
        _down(PhysicalKeyboardKey.keyA, LogicalKeyboardKey.keyA, character: 'A'),
      );
      expect(shiftedA.modifiers.hasShift, isTrue);
      expect(shiftedA.modifiers.isRightShift, isTrue);
      expect(shiftedA.consumedModifiers, KeyModifiers.shift);
      expect(shiftedA.text, 'A');
      expect(shiftedA.unshiftedCodepoint, 0x61);

      // extraModifiers OR-ed in.
      final withExtra = mapper.map(
        _down(PhysicalKeyboardKey.keyA, LogicalKeyboardKey.keyA, character: 'A'),
        extraModifiers: KeyModifiers.ctrl,
      );
      expect(withExtra.modifiers.hasCtrl, isTrue);
      expect(withExtra.modifiers.hasShift, isTrue);
    },
  );
}

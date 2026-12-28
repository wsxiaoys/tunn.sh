import 'dart:convert';
import 'dart:typed_data';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:vt/vt.dart';

/// Manages on-screen latching Ctrl/Alt modifiers and encodes keyboard events,
/// virtual keys, modifier chords, and pastes through `vt`'s [VtKeyboard] and
/// [VtKeyEventMapper].
class TerminalKeyboardController extends ChangeNotifier {
  TerminalKeyboardController(this._keyboard);

  final VtKeyboard _keyboard;

  bool _ctrl = false;
  bool _alt = false;

  bool get ctrl => _ctrl;
  bool get alt => _alt;

  bool get hasModifiers => _ctrl || _alt;

  KeyModifiers get extraModifiers => KeyModifiers(ctrl: _ctrl, alt: _alt);

  set ctrl(bool value) {
    if (_ctrl == value) {
      return;
    }
    _ctrl = value;
    notifyListeners();
  }

  set alt(bool value) {
    if (_alt == value) {
      return;
    }
    _alt = value;
    notifyListeners();
  }

  void clearModifiers() {
    if (!_ctrl && !_alt) {
      return;
    }
    _ctrl = false;
    _alt = false;
    notifyListeners();
  }

  /// Maps a Flutter [KeyEvent] through [VtKeyEventMapper] with any latched
  /// on-screen modifiers OR-ed in, encodes it with [VtKeyboard.encode], and
  /// consumes the latched modifiers when output is produced.
  Uint8List encodeKeyEvent(
    KeyEvent event, {
    HardwareKeyboard? hardwareKeyboard,
    TargetPlatform? platform,
    OptionAsAlt optionAsAlt = OptionAsAlt.none,
  }) {
    final usesToggledModifier = hasModifiers;
    final mapper = VtKeyEventMapper(
      keyboard: hardwareKeyboard ?? HardwareKeyboard.instance,
      platform: platform ?? defaultTargetPlatform,
      optionAsAlt: optionAsAlt,
    );
    final vtEvent = mapper.map(event, extraModifiers: extraModifiers);
    final bytes = _keyboard.encode(
      vtEvent,
      optionAsAlt: _alt ? OptionAsAlt.both : null,
    );
    if (usesToggledModifier && event is! KeyUpEvent && bytes.isNotEmpty) {
      clearModifiers();
    }
    return bytes;
  }

  /// Encodes a programmatic [VtKey] press (e.g. from the keyboard bar or
  /// blocked keypad), merging any latched Ctrl/Alt modifiers and clearing them.
  Uint8List encodeKey(
    VtKey key, {
    bool shift = false,
    bool ctrl = false,
    bool alt = false,
  }) {
    final effectiveCtrl = ctrl || _ctrl;
    final effectiveAlt = alt || _alt;
    final unshifted = _unshiftedCodepointForVtKey(key);
    final bytes = _keyboard.encode(
      VtKeyEvent(
        key: key,
        modifiers: KeyModifiers(
          shift: shift,
          ctrl: effectiveCtrl,
          alt: effectiveAlt,
        ),
        unshiftedCodepoint: unshifted,
      ),
      optionAsAlt: effectiveAlt ? OptionAsAlt.both : null,
    );
    clearModifiers();
    return bytes;
  }

  /// Encodes a single character [char] with the currently latched Ctrl/Alt
  /// modifiers applied and consumes those modifiers. Falls back to UTF-8 plain
  /// text if the engine produces no chord bytes.
  Uint8List encodeModifierChord(String char) {
    if (char.isEmpty) {
      return Uint8List(0);
    }
    final rune = char.runes.first;
    final effectiveCtrl = _ctrl;
    final effectiveAlt = _alt;
    final key = _vtKeyForChar(rune);
    final unshifted = _unshiftedCodepointForRune(rune);
    final isUpperAscii = rune >= 0x41 && rune <= 0x5A;
    final bytes = _keyboard.encode(
      VtKeyEvent(
        key: key,
        modifiers: KeyModifiers(
          shift: isUpperAscii,
          ctrl: effectiveCtrl,
          alt: effectiveAlt,
        ),
        consumedModifiers: isUpperAscii ? KeyModifiers.shift : KeyModifiers.none,
        text: effectiveCtrl ? '' : char,
        unshiftedCodepoint: unshifted,
      ),
      optionAsAlt: effectiveAlt ? OptionAsAlt.both : null,
    );
    clearModifiers();
    if (bytes.isEmpty) {
      return Uint8List.fromList(utf8.encode(char));
    }
    return bytes;
  }

  /// Routes [text] through [VtKeyboard.paste] and clears latched modifiers.
  PasteResult paste(
    String text, {
    bool allowUnsafe = true,
    PasteSource source = PasteSource.clipboard,
  }) {
    final result = _keyboard.paste(
      text,
      allowUnsafe: allowUnsafe,
      source: source,
    );
    clearModifiers();
    return result;
  }

  static int _unshiftedCodepointForVtKey(VtKey key) {
    if (key.index >= VtKey.a.index && key.index <= VtKey.z.index) {
      return 0x61 + (key.index - VtKey.a.index);
    }
    if (key.index >= VtKey.digit0.index && key.index <= VtKey.digit9.index) {
      return 0x30 + (key.index - VtKey.digit0.index);
    }
    return switch (key) {
      VtKey.space => 0x20,
      VtKey.backquote => 0x60,
      VtKey.backslash => 0x5C,
      VtKey.bracketLeft => 0x5B,
      VtKey.bracketRight => 0x5D,
      VtKey.comma => 0x2C,
      VtKey.equal => 0x3D,
      VtKey.minus => 0x2D,
      VtKey.period => 0x2E,
      VtKey.quote => 0x27,
      VtKey.semicolon => 0x3B,
      VtKey.slash => 0x2F,
      _ => 0,
    };
  }

  static int _unshiftedCodepointForRune(int rune) {
    if (rune >= 0x41 && rune <= 0x5A) {
      return rune + 0x20;
    }
    return rune < 0x20 || rune == 0x7F ? 0 : rune;
  }

  static VtKey _vtKeyForChar(int rune) {
    final lower = (rune >= 0x41 && rune <= 0x5A) ? rune + 0x20 : rune;
    if (lower >= 0x61 && lower <= 0x7A) {
      return VtKey.values[VtKey.a.index + (lower - 0x61)];
    }
    if (lower >= 0x30 && lower <= 0x39) {
      return VtKey.values[VtKey.digit0.index + (lower - 0x30)];
    }
    return switch (lower) {
      0x20 => VtKey.space,
      0x60 || 0x7E => VtKey.backquote,
      0x5C || 0x7C => VtKey.backslash,
      0x5B || 0x7B => VtKey.bracketLeft,
      0x5D || 0x7D => VtKey.bracketRight,
      0x2C || 0x3C => VtKey.comma,
      0x3D || 0x2B => VtKey.equal,
      0x2D || 0x5F => VtKey.minus,
      0x2E || 0x3E => VtKey.period,
      0x27 || 0x22 => VtKey.quote,
      0x3B || 0x3A => VtKey.semicolon,
      0x2F || 0x3F => VtKey.slash,
      _ => VtKey.unidentified,
    };
  }
}

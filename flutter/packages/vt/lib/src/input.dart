import 'package:flutter/services.dart';
import 'package:ghostty_dart/ghostty_dart.dart';

/// Thin input facade over a [VtTerminal]: encodes [VtKeyEvent]s via
/// libghostty-vt's [KeyEncoder] and routes clipboard/text pastes through the
/// terminal's engine paste path.
///
/// ## Live mode tracking
///
/// [encode] calls [KeyEncoder.setFromTerminal] on **every** call and then
/// re-applies [optionAsAlt] (because `setFromTerminal` resets
/// `macosOptionAsAlt` to [OptionAsAlt.none]). No keyboard flags or DEC modes
/// are cached: whenever the remote program pushes or pops Kitty keyboard flags
/// or toggles `modifyOtherKeys` / application cursor keys mid-session, the very
/// next [encode] reflects the new terminal state.
///
/// ## Ownership
///
/// [VtKeyboard] owns its internal [KeyEncoder] and borrows [terminal]. Call
/// [dispose] when done to free the native encoder; disposing [VtKeyboard] does
/// **not** dispose [terminal].
final class VtKeyboard {
  /// Creates a keyboard encoder bound to [terminal].
  ///
  /// Defaults:
  /// - [optionAsAlt]: [OptionAsAlt.none] (matches libghostty-vt's default,
  ///   where macOS Option composes layout characters instead of acting as Alt).
  VtKeyboard(
    VtTerminal terminal, {
    this.optionAsAlt = OptionAsAlt.none,
  }) : _terminal = terminal,
       _encoder = KeyEncoder() {
    _syncFromTerminal();
  }

  final VtTerminal _terminal;
  final KeyEncoder _encoder;

  /// Which macOS Option keys act as Alt.
  ///
  /// Re-applied after every [KeyEncoder.setFromTerminal] sync because
  /// libghostty-vt resets `macosOptionAsAlt` to [OptionAsAlt.none] when
  /// copying modes from the terminal.
  final OptionAsAlt optionAsAlt;

  /// Whether [dispose] has been called on the underlying [KeyEncoder].
  bool get isDisposed => _encoder.isDisposed;

  /// Re-syncs every keyboard mode from the terminal (Kitty keyboard flags,
  /// `modifyOtherKeys`, application cursor/keypad, backarrow, Alt ESC prefix),
  /// re-applies [optionAsAlt], and encodes [event] into the bytes to send to
  /// the pty.
  ///
  /// Flags are never cached: mode changes written to the terminal take effect
  /// on the next [encode] call.
  Uint8List encode(VtKeyEvent event, {OptionAsAlt? optionAsAlt}) {
    _syncFromTerminal(optionAsAlt: optionAsAlt);
    return _encoder.encode(event);
  }

  /// Pastes [text] through the terminal's engine paste path
  /// ([VtTerminal.pasteText]), respecting bracketed paste (DEC mode 2004),
  /// Kitty paste events (mode 5522), and unsafe-paste checks.
  ///
  /// The framed bytes are delivered synchronously through the terminal's
  /// `onWritePty` callback.
  ///
  /// Defaults:
  /// - [allowUnsafe]: `false` (rejects payloads that could inject commands,
  ///   such as newlines outside bracketed paste mode).
  /// - [source]: [PasteSource.clipboard].
  PasteResult paste(
    String text, {
    bool allowUnsafe = false,
    PasteSource source = PasteSource.clipboard,
  }) => _terminal.pasteText(
    text,
    source: source,
    allowUnsafe: allowUnsafe,
  );

  /// Frees the owned [KeyEncoder]. Does not dispose the borrowed [VtTerminal].
  /// Safe to call more than once.
  void dispose() => _encoder.dispose();

  void _syncFromTerminal({OptionAsAlt? optionAsAlt}) {
    _encoder
      ..setFromTerminal(_terminal)
      ..configure(macosOptionAsAlt: optionAsAlt ?? this.optionAsAlt);
  }
}

/// Maps Flutter [KeyEvent]s into engine [VtKeyEvent]s.
///
/// - **Physical key**: mapped via W3C `KeyboardEvent.code` names. Any physical
///   key not present in the table maps to [VtKey.unidentified]; [map] never
///   throws on unknown physical keys.
/// - **Action**: [KeyDownEvent] → [KeyAction.press], [KeyRepeatEvent] →
///   [KeyAction.repeat], [KeyUpEvent] → [KeyAction.release].
/// - **Modifiers**: read from [keyboard], including right-side modifier bits
///   and Caps Lock / Num Lock. On Apple platforms (`macOS` / `iOS`), when
///   Option is held for a text key (or a key producing text) and [optionAsAlt]
///   does not treat the held Option side as Alt, Alt is cleared so Option
///   composes layout characters.
/// - **Text**: [KeyEvent.character] sanitised with [encodableCharacter] (empty
///   on key release).
/// - **Consumed modifiers**: [KeyModifiers.shift] when Shift was held and
///   changed the text relative to the unshifted codepoint, otherwise
///   [KeyModifiers.none].
/// - **Unshifted codepoint**: extracted from [KeyEvent.logicalKey] when it
///   lies in Flutter's Unicode plane (excluding C0 controls and DEL), else `0`.
///
/// **Intentionally omitted**: Linux/Windows AltGr heuristics (such as
/// stripping Windows' synthetic left-Ctrl prefix for `AltRight` + character)
/// are not implemented here yet.
final class VtKeyEventMapper {
  /// Creates a mapper reading modifier state from [keyboard] for [platform].
  ///
  /// [optionAsAlt] defaults to [OptionAsAlt.none].
  const VtKeyEventMapper({
    required this.keyboard,
    required this.platform,
    this.optionAsAlt = OptionAsAlt.none,
  });

  /// Source of currently held modifier keys and lock modes.
  final HardwareKeyboard keyboard;

  /// Target platform, used for Apple Option-as-Alt handling.
  final TargetPlatform platform;

  /// Which Option keys act as Alt on macOS and iOS.
  final OptionAsAlt optionAsAlt;

  /// Sanitises a Flutter [KeyEvent.character] for [VtKeyEvent.text] or the
  /// plain-character fallback path.
  ///
  /// Returns `''` when [character] is `null`, empty, or contains any C0
  /// control (U+0000–U+001F), DEL (U+007F), or macOS `NSEvent` function-key
  /// codepoint (U+F700–U+F8FF). Otherwise returns [character] unchanged.
  static String encodableCharacter(String? character) {
    if (character == null || character.isEmpty) return '';
    for (final rune in character.runes) {
      if (rune < 0x20 ||
          rune == 0x7F ||
          (rune >= _macFunctionKeyFirst && rune <= _macFunctionKeyLast)) {
        return '';
      }
    }
    return character;
  }

  /// Maps [event] to a [VtKeyEvent], OR-ing [extraModifiers] (e.g. from an
  /// on-screen modifier bar) into the held modifiers.
  ///
  /// Never throws on unknown physical keys: unmapped keys produce
  /// [VtKey.unidentified].
  VtKeyEvent map(
    KeyEvent event, {
    KeyModifiers extraModifiers = KeyModifiers.none,
  }) {
    final action = switch (event) {
      KeyUpEvent() => KeyAction.release,
      KeyRepeatEvent() => KeyAction.repeat,
      KeyDownEvent() => KeyAction.press,
      _ => KeyAction.press,
    };
    final key = _vtKeyForPhysicalKey(event.physicalKey);
    final modifiers = _modifiersFor(event, key) | extraModifiers;
    final unshifted = _unshiftedCodepointOf(event.logicalKey);
    final text = action == KeyAction.release
        ? ''
        : encodableCharacter(event.character);
    final shiftConsumed =
        modifiers.hasShift &&
        text.isNotEmpty &&
        unshifted != 0 &&
        text != String.fromCharCode(unshifted);
    return VtKeyEvent(
      key: key,
      action: action,
      modifiers: modifiers,
      consumedModifiers: shiftConsumed ? KeyModifiers.shift : KeyModifiers.none,
      text: text,
      unshiftedCodepoint: unshifted,
    );
  }

  bool get _isApple =>
      platform == TargetPlatform.macOS || platform == TargetPlatform.iOS;

  bool get _optionIsAlt {
    final left = keyboard.isPhysicalKeyPressed(PhysicalKeyboardKey.altLeft);
    final right = keyboard.isPhysicalKeyPressed(PhysicalKeyboardKey.altRight);
    return switch (optionAsAlt) {
      OptionAsAlt.both => true,
      OptionAsAlt.left => left,
      OptionAsAlt.right => right,
      OptionAsAlt.none || OptionAsAlt.unknown => false,
    };
  }

  bool _isOptionText(KeyEvent event, VtKey key) {
    if (!_isApple || !keyboard.isAltPressed || _optionIsAlt) {
      return false;
    }
    return _isTextKey(key) || encodableCharacter(event.character).isNotEmpty;
  }

  KeyModifiers _modifiersFor(KeyEvent event, VtKey key) {
    final optionText = _isOptionText(event, key);
    final lockModes = keyboard.lockModesEnabled;
    bool pressed(PhysicalKeyboardKey k) => keyboard.isPhysicalKeyPressed(k);
    bool onlyRight(PhysicalKeyboardKey left, PhysicalKeyboardKey right) =>
        pressed(right) && !pressed(left);

    final ctrl = keyboard.isControlPressed;
    final alt = keyboard.isAltPressed && !optionText;
    return KeyModifiers(
      shift: keyboard.isShiftPressed,
      ctrl: ctrl,
      alt: alt,
      superKey: keyboard.isMetaPressed,
      capsLock: lockModes.contains(KeyboardLockMode.capsLock),
      numLock: lockModes.contains(KeyboardLockMode.numLock),
      rightShift: onlyRight(
        PhysicalKeyboardKey.shiftLeft,
        PhysicalKeyboardKey.shiftRight,
      ),
      rightCtrl:
          ctrl &&
          onlyRight(
            PhysicalKeyboardKey.controlLeft,
            PhysicalKeyboardKey.controlRight,
          ),
      rightAlt:
          alt &&
          onlyRight(PhysicalKeyboardKey.altLeft, PhysicalKeyboardKey.altRight),
      rightSuper: onlyRight(
        PhysicalKeyboardKey.metaLeft,
        PhysicalKeyboardKey.metaRight,
      ),
    );
  }

  static int _unshiftedCodepointOf(LogicalKeyboardKey key) {
    if (key.keyId & LogicalKeyboardKey.planeMask !=
        LogicalKeyboardKey.unicodePlane) {
      return 0;
    }
    final codepoint = key.keyId & LogicalKeyboardKey.valueMask;
    return codepoint < 0x20 || codepoint == 0x7F ? 0 : codepoint;
  }
}

/// First and last of the macOS `NSEvent` function-key Unicode values
/// (`NSUpArrowFunctionKey` …), which macOS places in `KeyEvent.character`.
const _macFunctionKeyFirst = 0xF700;
const _macFunctionKeyLast = 0xF8FF;

/// Whether [key] is a writing-system key (W3C §3.1.1: `backquote` through
/// `slash`) or `space`.
bool _isTextKey(VtKey key) =>
    key == VtKey.space ||
    (key.index >= VtKey.backquote.index && key.index <= VtKey.slash.index);

VtKey _vtKeyForPhysicalKey(PhysicalKeyboardKey key) =>
    _physicalKeyToVtKey[key] ?? VtKey.unidentified;

/// Static W3C `KeyboardEvent.code` mapping from Flutter [PhysicalKeyboardKey]
/// to libghostty-vt [VtKey]. Unknown keys fall back to [VtKey.unidentified].
final Map<PhysicalKeyboardKey, VtKey> _physicalKeyToVtKey = Map.unmodifiable({
  // Writing System Keys (W3C § 3.1.1)
  PhysicalKeyboardKey.backquote: VtKey.backquote,
  PhysicalKeyboardKey.backslash: VtKey.backslash,
  PhysicalKeyboardKey.bracketLeft: VtKey.bracketLeft,
  PhysicalKeyboardKey.bracketRight: VtKey.bracketRight,
  PhysicalKeyboardKey.comma: VtKey.comma,
  PhysicalKeyboardKey.digit0: VtKey.digit0,
  PhysicalKeyboardKey.digit1: VtKey.digit1,
  PhysicalKeyboardKey.digit2: VtKey.digit2,
  PhysicalKeyboardKey.digit3: VtKey.digit3,
  PhysicalKeyboardKey.digit4: VtKey.digit4,
  PhysicalKeyboardKey.digit5: VtKey.digit5,
  PhysicalKeyboardKey.digit6: VtKey.digit6,
  PhysicalKeyboardKey.digit7: VtKey.digit7,
  PhysicalKeyboardKey.digit8: VtKey.digit8,
  PhysicalKeyboardKey.digit9: VtKey.digit9,
  PhysicalKeyboardKey.equal: VtKey.equal,
  PhysicalKeyboardKey.intlBackslash: VtKey.intlBackslash,
  PhysicalKeyboardKey.intlRo: VtKey.intlRo,
  PhysicalKeyboardKey.intlYen: VtKey.intlYen,
  PhysicalKeyboardKey.keyA: VtKey.a,
  PhysicalKeyboardKey.keyB: VtKey.b,
  PhysicalKeyboardKey.keyC: VtKey.c,
  PhysicalKeyboardKey.keyD: VtKey.d,
  PhysicalKeyboardKey.keyE: VtKey.e,
  PhysicalKeyboardKey.keyF: VtKey.f,
  PhysicalKeyboardKey.keyG: VtKey.g,
  PhysicalKeyboardKey.keyH: VtKey.h,
  PhysicalKeyboardKey.keyI: VtKey.i,
  PhysicalKeyboardKey.keyJ: VtKey.j,
  PhysicalKeyboardKey.keyK: VtKey.k,
  PhysicalKeyboardKey.keyL: VtKey.l,
  PhysicalKeyboardKey.keyM: VtKey.m,
  PhysicalKeyboardKey.keyN: VtKey.n,
  PhysicalKeyboardKey.keyO: VtKey.o,
  PhysicalKeyboardKey.keyP: VtKey.p,
  PhysicalKeyboardKey.keyQ: VtKey.q,
  PhysicalKeyboardKey.keyR: VtKey.r,
  PhysicalKeyboardKey.keyS: VtKey.s,
  PhysicalKeyboardKey.keyT: VtKey.t,
  PhysicalKeyboardKey.keyU: VtKey.u,
  PhysicalKeyboardKey.keyV: VtKey.v,
  PhysicalKeyboardKey.keyW: VtKey.w,
  PhysicalKeyboardKey.keyX: VtKey.x,
  PhysicalKeyboardKey.keyY: VtKey.y,
  PhysicalKeyboardKey.keyZ: VtKey.z,
  PhysicalKeyboardKey.minus: VtKey.minus,
  PhysicalKeyboardKey.period: VtKey.period,
  PhysicalKeyboardKey.quote: VtKey.quote,
  PhysicalKeyboardKey.semicolon: VtKey.semicolon,
  PhysicalKeyboardKey.slash: VtKey.slash,

  // Functional Keys (W3C § 3.1.2)
  PhysicalKeyboardKey.altLeft: VtKey.altLeft,
  PhysicalKeyboardKey.altRight: VtKey.altRight,
  PhysicalKeyboardKey.backspace: VtKey.backspace,
  PhysicalKeyboardKey.capsLock: VtKey.capsLock,
  PhysicalKeyboardKey.contextMenu: VtKey.contextMenu,
  PhysicalKeyboardKey.controlLeft: VtKey.controlLeft,
  PhysicalKeyboardKey.controlRight: VtKey.controlRight,
  PhysicalKeyboardKey.enter: VtKey.enter,
  PhysicalKeyboardKey.metaLeft: VtKey.metaLeft,
  PhysicalKeyboardKey.metaRight: VtKey.metaRight,
  PhysicalKeyboardKey.shiftLeft: VtKey.shiftLeft,
  PhysicalKeyboardKey.shiftRight: VtKey.shiftRight,
  PhysicalKeyboardKey.space: VtKey.space,
  PhysicalKeyboardKey.tab: VtKey.tab,
  PhysicalKeyboardKey.convert: VtKey.convert,
  PhysicalKeyboardKey.kanaMode: VtKey.kanaMode,
  PhysicalKeyboardKey.nonConvert: VtKey.nonConvert,

  // Control Pad Section (W3C § 3.2)
  PhysicalKeyboardKey.delete: VtKey.delete,
  PhysicalKeyboardKey.end: VtKey.end,
  PhysicalKeyboardKey.help: VtKey.help,
  PhysicalKeyboardKey.home: VtKey.home,
  PhysicalKeyboardKey.insert: VtKey.insert,
  PhysicalKeyboardKey.pageDown: VtKey.pageDown,
  PhysicalKeyboardKey.pageUp: VtKey.pageUp,

  // Arrow Pad Section (W3C § 3.3)
  PhysicalKeyboardKey.arrowDown: VtKey.arrowDown,
  PhysicalKeyboardKey.arrowLeft: VtKey.arrowLeft,
  PhysicalKeyboardKey.arrowRight: VtKey.arrowRight,
  PhysicalKeyboardKey.arrowUp: VtKey.arrowUp,

  // Numpad Section (W3C § 3.4)
  PhysicalKeyboardKey.numLock: VtKey.numLock,
  PhysicalKeyboardKey.numpad0: VtKey.numpad0,
  PhysicalKeyboardKey.numpad1: VtKey.numpad1,
  PhysicalKeyboardKey.numpad2: VtKey.numpad2,
  PhysicalKeyboardKey.numpad3: VtKey.numpad3,
  PhysicalKeyboardKey.numpad4: VtKey.numpad4,
  PhysicalKeyboardKey.numpad5: VtKey.numpad5,
  PhysicalKeyboardKey.numpad6: VtKey.numpad6,
  PhysicalKeyboardKey.numpad7: VtKey.numpad7,
  PhysicalKeyboardKey.numpad8: VtKey.numpad8,
  PhysicalKeyboardKey.numpad9: VtKey.numpad9,
  PhysicalKeyboardKey.numpadAdd: VtKey.numpadAdd,
  PhysicalKeyboardKey.numpadBackspace: VtKey.numpadBackspace,
  PhysicalKeyboardKey.numpadClear: VtKey.numpadClear,
  PhysicalKeyboardKey.numpadClearEntry: VtKey.numpadClearEntry,
  PhysicalKeyboardKey.numpadComma: VtKey.numpadComma,
  PhysicalKeyboardKey.numpadDecimal: VtKey.numpadDecimal,
  PhysicalKeyboardKey.numpadDivide: VtKey.numpadDivide,
  PhysicalKeyboardKey.numpadEnter: VtKey.numpadEnter,
  PhysicalKeyboardKey.numpadEqual: VtKey.numpadEqual,
  PhysicalKeyboardKey.numpadMemoryAdd: VtKey.numpadMemoryAdd,
  PhysicalKeyboardKey.numpadMemoryClear: VtKey.numpadMemoryClear,
  PhysicalKeyboardKey.numpadMemoryRecall: VtKey.numpadMemoryRecall,
  PhysicalKeyboardKey.numpadMemoryStore: VtKey.numpadMemoryStore,
  PhysicalKeyboardKey.numpadMemorySubtract: VtKey.numpadMemorySubtract,
  PhysicalKeyboardKey.numpadMultiply: VtKey.numpadMultiply,
  PhysicalKeyboardKey.numpadParenLeft: VtKey.numpadParenLeft,
  PhysicalKeyboardKey.numpadParenRight: VtKey.numpadParenRight,
  PhysicalKeyboardKey.numpadSubtract: VtKey.numpadSubtract,

  // Function Section (W3C § 3.5)
  PhysicalKeyboardKey.escape: VtKey.escape,
  PhysicalKeyboardKey.f1: VtKey.f1,
  PhysicalKeyboardKey.f2: VtKey.f2,
  PhysicalKeyboardKey.f3: VtKey.f3,
  PhysicalKeyboardKey.f4: VtKey.f4,
  PhysicalKeyboardKey.f5: VtKey.f5,
  PhysicalKeyboardKey.f6: VtKey.f6,
  PhysicalKeyboardKey.f7: VtKey.f7,
  PhysicalKeyboardKey.f8: VtKey.f8,
  PhysicalKeyboardKey.f9: VtKey.f9,
  PhysicalKeyboardKey.f10: VtKey.f10,
  PhysicalKeyboardKey.f11: VtKey.f11,
  PhysicalKeyboardKey.f12: VtKey.f12,
  PhysicalKeyboardKey.f13: VtKey.f13,
  PhysicalKeyboardKey.f14: VtKey.f14,
  PhysicalKeyboardKey.f15: VtKey.f15,
  PhysicalKeyboardKey.f16: VtKey.f16,
  PhysicalKeyboardKey.f17: VtKey.f17,
  PhysicalKeyboardKey.f18: VtKey.f18,
  PhysicalKeyboardKey.f19: VtKey.f19,
  PhysicalKeyboardKey.f20: VtKey.f20,
  PhysicalKeyboardKey.f21: VtKey.f21,
  PhysicalKeyboardKey.f22: VtKey.f22,
  PhysicalKeyboardKey.f23: VtKey.f23,
  PhysicalKeyboardKey.f24: VtKey.f24,
  PhysicalKeyboardKey.fn: VtKey.fn,
  PhysicalKeyboardKey.fnLock: VtKey.fnLock,
  PhysicalKeyboardKey.printScreen: VtKey.printScreen,
  PhysicalKeyboardKey.scrollLock: VtKey.scrollLock,
  PhysicalKeyboardKey.pause: VtKey.pause,

  // Media Keys (W3C § 3.6)
  PhysicalKeyboardKey.browserBack: VtKey.browserBack,
  PhysicalKeyboardKey.browserFavorites: VtKey.browserFavorites,
  PhysicalKeyboardKey.browserForward: VtKey.browserForward,
  PhysicalKeyboardKey.browserHome: VtKey.browserHome,
  PhysicalKeyboardKey.browserRefresh: VtKey.browserRefresh,
  PhysicalKeyboardKey.browserSearch: VtKey.browserSearch,
  PhysicalKeyboardKey.browserStop: VtKey.browserStop,
  PhysicalKeyboardKey.eject: VtKey.eject,
  PhysicalKeyboardKey.launchApp1: VtKey.launchApp1,
  PhysicalKeyboardKey.launchApp2: VtKey.launchApp2,
  PhysicalKeyboardKey.launchMail: VtKey.launchMail,
  PhysicalKeyboardKey.mediaPlayPause: VtKey.mediaPlayPause,
  PhysicalKeyboardKey.mediaSelect: VtKey.mediaSelect,
  PhysicalKeyboardKey.mediaStop: VtKey.mediaStop,
  PhysicalKeyboardKey.mediaTrackNext: VtKey.mediaTrackNext,
  PhysicalKeyboardKey.mediaTrackPrevious: VtKey.mediaTrackPrevious,
  PhysicalKeyboardKey.power: VtKey.power,
  PhysicalKeyboardKey.sleep: VtKey.sleep,
  PhysicalKeyboardKey.audioVolumeDown: VtKey.audioVolumeDown,
  PhysicalKeyboardKey.audioVolumeMute: VtKey.audioVolumeMute,
  PhysicalKeyboardKey.audioVolumeUp: VtKey.audioVolumeUp,
  PhysicalKeyboardKey.wakeUp: VtKey.wakeUp,

  // Legacy, Non-standard, and Special Keys (W3C § 3.7)
  PhysicalKeyboardKey.copy: VtKey.copy,
  PhysicalKeyboardKey.cut: VtKey.cut,
  PhysicalKeyboardKey.paste: VtKey.paste,
});

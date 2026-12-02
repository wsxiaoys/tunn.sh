enum TerminalFontOption { systemMonospace, atkynsonNerdFont }

enum TerminalEnterSequence { cr, lf, crlf }

/// Which view a terminal opens in when the Appearance sheet's "Default view"
/// says so. The Chat view is only ever offered by a shell running a coding
/// agent, so [chat] falls back to the terminal for everything else (a plain
/// shell, a tmux target, a node with no harness).
enum DefaultView { chat, terminal }

const terminalFontSizeDefault = 13.5;
const terminalFontSizeMin = 4.0;
const terminalFontSizeMax = 30.0;
const terminalFontSizeStep = 0.5;
const terminalFontSizeDivisions = 52;

double clampTerminalFontSize(num size) {
  return size.clamp(terminalFontSizeMin, terminalFontSizeMax).toDouble();
}

double normalizeTerminalFontSize(double size) {
  final normalized =
      (size / terminalFontSizeStep).round() * terminalFontSizeStep;
  return clampTerminalFontSize(normalized);
}

extension TerminalFontOptionDetails on TerminalFontOption {
  String get label => switch (this) {
    TerminalFontOption.systemMonospace => 'System mono',
    TerminalFontOption.atkynsonNerdFont => 'Nerd Font',
  };

  String get fontFamily => switch (this) {
    TerminalFontOption.systemMonospace => 'monospace',
    TerminalFontOption.atkynsonNerdFont => 'AtkynsonMonoNerdFontMono',
  };
}

extension TerminalEnterSequenceDetails on TerminalEnterSequence {
  String get label => switch (this) {
    TerminalEnterSequence.cr => 'CR',
    TerminalEnterSequence.lf => 'LF',
    TerminalEnterSequence.crlf => 'CRLF',
  };

  String get description => switch (this) {
    TerminalEnterSequence.cr => 'Carriage return',
    TerminalEnterSequence.lf => 'Line feed',
    TerminalEnterSequence.crlf => 'Carriage return + line feed',
  };

  String get value => switch (this) {
    TerminalEnterSequence.cr => '\r',
    TerminalEnterSequence.lf => '\n',
    TerminalEnterSequence.crlf => '\r\n',
  };
}

extension DefaultViewDetails on DefaultView {
  String get label => switch (this) {
    DefaultView.chat => 'Chat',
    DefaultView.terminal => 'Terminal',
  };

  String get description => switch (this) {
    DefaultView.chat =>
      'A terminal opens in the Chat view when its focused tab runs a coding '
          'agent, and in the terminal otherwise.',
    DefaultView.terminal => 'A terminal always opens in the terminal.',
  };
}

enum TerminalKeyboardAction {
  escape,
  control,
  alt,
  tab,
  arrowUp,
  arrowDown,
  arrowLeft,
  arrowRight,
  home,
  end,
  pageUp,
  pageDown,
  controlC,
  controlD,
  controlZ,
  controlL,
  colon,
  slash,
  pipe,
  dash,
  paste,
  upload,
  functionKeys,
}

enum TerminalKeyboardItemKind { builtIn, customText, customControl }

class TerminalKeyboardItem {
  const TerminalKeyboardItem({
    required this.id,
    required this.kind,
    required this.label,
    this.action,
    this.text,
    this.controlKey,
    this.submit = false,
  });

  const TerminalKeyboardItem.builtIn(TerminalKeyboardAction this.action)
    : id = '',
      kind = TerminalKeyboardItemKind.builtIn,
      label = '',
      text = null,
      controlKey = null,
      submit = false;

  final String id;
  final TerminalKeyboardItemKind kind;
  final String label;
  final TerminalKeyboardAction? action;
  final String? text;
  final String? controlKey;
  final bool submit;

  String get stableId {
    final action = this.action;
    if (kind == TerminalKeyboardItemKind.builtIn && action != null) {
      return 'builtIn:${action.name}';
    }
    return id;
  }

  String get displayLabel {
    final action = this.action;
    if (kind == TerminalKeyboardItemKind.builtIn && action != null) {
      return action.label;
    }
    return label;
  }

  @override
  bool operator ==(Object other) {
    return other is TerminalKeyboardItem &&
        other.id == id &&
        other.kind == kind &&
        other.label == label &&
        other.action == action &&
        other.text == text &&
        other.controlKey == controlKey &&
        other.submit == submit;
  }

  @override
  int get hashCode =>
      Object.hash(id, kind, label, action, text, controlKey, submit);
}

const defaultTerminalKeyboardActions = [
  TerminalKeyboardAction.escape,
  TerminalKeyboardAction.tab,
  TerminalKeyboardAction.controlC,
  TerminalKeyboardAction.control,
  TerminalKeyboardAction.alt,
  TerminalKeyboardAction.paste,
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
  TerminalKeyboardAction.functionKeys,
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.dash,
  TerminalKeyboardAction.colon,
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
  TerminalKeyboardAction.arrowLeft,
  TerminalKeyboardAction.arrowRight,
];

const legacyDefaultTerminalKeyboardActions = [
  TerminalKeyboardAction.escape,
  TerminalKeyboardAction.control,
  TerminalKeyboardAction.alt,
  TerminalKeyboardAction.tab,
  TerminalKeyboardAction.arrowUp,
  TerminalKeyboardAction.arrowDown,
  TerminalKeyboardAction.arrowLeft,
  TerminalKeyboardAction.arrowRight,
  TerminalKeyboardAction.home,
  TerminalKeyboardAction.end,
  TerminalKeyboardAction.pageUp,
  TerminalKeyboardAction.pageDown,
  TerminalKeyboardAction.controlC,
  TerminalKeyboardAction.controlD,
  TerminalKeyboardAction.controlZ,
  TerminalKeyboardAction.controlL,
  TerminalKeyboardAction.colon,
  TerminalKeyboardAction.slash,
  TerminalKeyboardAction.pipe,
  TerminalKeyboardAction.dash,
  TerminalKeyboardAction.paste,
  TerminalKeyboardAction.functionKeys,
];

/// The previous shipped default key set, by action name, in its saved order —
/// including the app-level tools (`muxer`, `snippets`, `upload`, `fullscreen`)
/// that are no longer keyboard keys. A saved layout that is exactly this list
/// was never customised, so it loads as the current default instead of
/// keeping the old 26-key strip.
const previousDefaultTerminalKeyboardActionNames = [
  'escape',
  'tab',
  'controlC',
  'control',
  'alt',
  'muxer',
  'paste',
  'controlD',
  'controlZ',
  'controlL',
  'home',
  'end',
  'pageUp',
  'pageDown',
  'snippets',
  'functionKeys',
  'upload',
  'fullscreen',
  'pipe',
  'slash',
  'dash',
  'colon',
  'arrowUp',
  'arrowDown',
  'arrowLeft',
  'arrowRight',
];

/// The current shipped default strip as it stood *before* the Upload / Paste
/// swap, by action name, in its saved order — the same 20 built-ins with Paste
/// ahead of Upload. A saved single row that is exactly this list was never
/// customised either, so it loads as the new default (Upload, then Paste)
/// instead of carrying the old order forward.
const preSwapDefaultTerminalKeyboardActionNames = [
  'escape',
  'tab',
  'controlC',
  'control',
  'alt',
  'paste',
  'upload',
  'home',
  'end',
  'pageUp',
  'pageDown',
  'functionKeys',
  'pipe',
  'slash',
  'dash',
  'colon',
  'arrowUp',
  'arrowDown',
  'arrowLeft',
  'arrowRight',
];

const preTrackingTerminalKeyboardActionNames = <String>{
  'escape',
  'control',
  'alt',
  'tab',
  'fullscreen',
  'arrowUp',
  'arrowDown',
  'arrowLeft',
  'arrowRight',
  'home',
  'end',
  'pageUp',
  'pageDown',
  'controlC',
  'controlD',
  'controlZ',
  'controlL',
  'colon',
  'slash',
  'pipe',
  'dash',
  'paste',
  'functionKeys',
};

const defaultTerminalKeyboardItems = [
  // Order matters: the collapsed strip shows these primary keys, in this
  // order, and must fit a phone without scrolling: Esc, Tab, ^C, Ctrl, Alt,
  // Upload, Paste, then Up / Down.
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.escape),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.tab),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.controlC),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.control),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.alt),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.upload),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.paste),
  // Navigation and function keys live in the expanded drawer only…
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.home),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.end),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.pageUp),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.pageDown),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.functionKeys),
  // …with the shell symbols on its top row…
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.pipe),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.slash),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.dash),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.colon),
  // …and the arrows: Up / Down close the collapsed strip, and the drawer
  // shows all four as the pinned inverted-T pad.
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowUp),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowDown),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowLeft),
  TerminalKeyboardItem.builtIn(TerminalKeyboardAction.arrowRight),
];

const terminalKeyboardRowHeightDefault = 50.0;
const terminalKeyboardRowHeightMin = 40.0;
const terminalKeyboardRowHeightMax = 80.0;

double clampTerminalKeyboardRowHeight(double height) {
  return height.clamp(
    terminalKeyboardRowHeightMin,
    terminalKeyboardRowHeightMax,
  );
}

class TerminalKeyboardRow {
  const TerminalKeyboardRow({
    required this.items,
    this.height = terminalKeyboardRowHeightDefault,
  });

  final List<TerminalKeyboardItem> items;
  final double height;

  TerminalKeyboardRow copyWith({
    List<TerminalKeyboardItem>? items,
    double? height,
  }) {
    return TerminalKeyboardRow(
      items: items ?? this.items,
      height: height ?? this.height,
    );
  }

  @override
  bool operator ==(Object other) {
    if (other is! TerminalKeyboardRow ||
        other.height != height ||
        other.items.length != items.length) {
      return false;
    }
    for (var index = 0; index < items.length; index += 1) {
      if (other.items[index] != items[index]) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(height, Object.hashAll(items));
}

const defaultTerminalKeyboardRows = [
  TerminalKeyboardRow(items: defaultTerminalKeyboardItems),
];

const terminalKeyboardControlKeys = [
  'A',
  'B',
  'C',
  'D',
  'E',
  'F',
  'G',
  'H',
  'I',
  'J',
  'K',
  'L',
  'M',
  'N',
  'O',
  'P',
  'Q',
  'R',
  'S',
  'T',
  'U',
  'V',
  'W',
  'X',
  'Y',
  'Z',
];

extension TerminalKeyboardActionDetails on TerminalKeyboardAction {
  String get label => switch (this) {
    TerminalKeyboardAction.escape => 'Esc',
    TerminalKeyboardAction.control => 'Ctrl',
    TerminalKeyboardAction.alt => 'Alt',
    TerminalKeyboardAction.tab => 'Tab',
    TerminalKeyboardAction.arrowUp => 'Up',
    TerminalKeyboardAction.arrowDown => 'Down',
    TerminalKeyboardAction.arrowLeft => 'Left',
    TerminalKeyboardAction.arrowRight => 'Right',
    TerminalKeyboardAction.home => 'Home',
    TerminalKeyboardAction.end => 'End',
    TerminalKeyboardAction.pageUp => 'PgUp',
    TerminalKeyboardAction.pageDown => 'PgDn',
    TerminalKeyboardAction.controlC => '^C',
    TerminalKeyboardAction.controlD => '^D',
    TerminalKeyboardAction.controlZ => '^Z',
    TerminalKeyboardAction.controlL => '^L',
    TerminalKeyboardAction.colon => ':',
    TerminalKeyboardAction.slash => '/',
    TerminalKeyboardAction.pipe => '|',
    TerminalKeyboardAction.dash => '-',
    TerminalKeyboardAction.paste => 'Paste',
    TerminalKeyboardAction.upload => 'Upload',
    TerminalKeyboardAction.functionKeys => 'Fn',
  };
}

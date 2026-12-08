class EscapeEmitter {
  const EscapeEmitter();

  String primaryDeviceAttributes() {
    return '\x1b[?1;2c';
  }

  String secondaryDeviceAttributes() {
    const model = 0;
    const version = 0;
    return '\x1b[>$model;$version;0c';
  }

  String tertiaryDeviceAttributes() {
    return '\x1bP!|00000000\x1b\\';
  }

  String operatingStatus() {
    return '\x1b[0n';
  }

  String cursorPosition(int x, int y) {
    return '\x1b[$y;${x}R';
  }

  String bracketedPaste(String text) {
    return '\x1b[200~$text\x1b[201~';
  }

  String size(int rows, int cols) {
    return '\x1b[8;$rows;${cols}t';
  }

  /// DECRPM response to DECRQM (`CSI ? Ps $ p` or `CSI Ps $ p`).
  /// [status]: 0 = not recognized, 1 = set, 2 = reset.
  String modeReport(int mode, int status, {bool isDecPrivate = true}) {
    final prefix = isDecPrivate ? '?' : '';
    return '\x1b[$prefix$mode;$status\$y';
  }

  /// A color report for an OSC 10 / OSC 11 query. Each 8-bit channel is
  /// doubled to a 16-bit hex value (0xf6 -> f6f6), matching xterm.
  String colorReport(int code, int r, int g, int b) {
    String channel(int value) {
      final hex = value.toRadixString(16).padLeft(2, '0');
      return '$hex$hex';
    }

    return '\x1b]$code;rgb:${channel(r)}/${channel(g)}/${channel(b)}\x1b\\';
  }
}

import 'package:conduit_vt/src/core/cell.dart';

/// The OSC 8 hyperlink targets of one terminal, interned so a cell only stores
/// a small index (see [CellAttr.linkShift]).
///
/// Identities are bounded and never evicted: once [capacity] distinct URIs are
/// in use, a new one is rejected (its cells render and behave as plain text)
/// instead of reusing an index that cells still on screen or in scrollback
/// point at. This mirrors the web client's `@wterm` core.
class TerminalHyperlinks {
  TerminalHyperlinks({
    this.capacity = CellAttr.linkMask,
    this.maxUriLength = 8192,
  }) : assert(capacity >= 0 && capacity <= CellAttr.linkMask);

  /// The most distinct URIs held at once; index 0 is reserved for "no link".
  final int capacity;

  /// URIs longer than this are rejected as plain text.
  final int maxUriLength;

  final _uris = <String>[];
  final _indexOf = <String, int>{};
  int _rejected = 0;

  /// Distinct URIs interned so far.
  int get count => _uris.length;

  /// True when no new URI can be interned.
  bool get saturated => _uris.length >= capacity;

  /// Opens that were dropped because the table was full or the URI too long.
  int get rejected => _rejected;

  /// Returns the index cells should record for [uri], or 0 when it cannot be
  /// held (empty, oversized, or the table is saturated).
  int open(String uri) {
    if (uri.isEmpty) return 0;
    final existing = _indexOf[uri];
    if (existing != null) return existing;
    if (uri.length > maxUriLength || saturated) {
      _rejected++;
      return 0;
    }
    _uris.add(uri);
    return _indexOf[uri] = _uris.length;
  }

  /// The URI behind [index], or null for 0 / an unknown index.
  String? uriOf(int index) {
    if (index <= 0 || index > _uris.length) return null;
    return _uris[index - 1];
  }

  /// Clears all interned URIs and resets counters.
  void clear() {
    _uris.clear();
    _indexOf.clear();
    _rejected = 0;
  }
}

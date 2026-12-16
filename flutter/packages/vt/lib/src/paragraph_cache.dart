import 'dart:collection';
import 'dart:ui';

import 'package:flutter/painting.dart';

/// An LRU cache of laid-out [Paragraph]s to avoid re-laying out identical
/// glyphs across frames.
class ParagraphCache<K extends Object> {
  ParagraphCache(this.maximumSize) : assert(maximumSize > 0);

  /// Maximum number of [Paragraph] entries retained before evicting the
  /// least-recently-used entry.
  final int maximumSize;

  final LinkedHashMap<K, Paragraph> _cache = LinkedHashMap<K, Paragraph>();

  /// Returns the cached [Paragraph] for [key], promoting it to most-recently
  /// used, or `null` on a cache miss.
  Paragraph? getLayoutFromCache(K key) {
    final paragraph = _cache.remove(key);
    if (paragraph != null) {
      _cache[key] = paragraph;
    }
    return paragraph;
  }

  /// Lays out [text] using [style] and [textScaler], caches the resulting
  /// [Paragraph] under [key], and returns it.
  Paragraph performAndCacheLayout(
    String text,
    TextStyle style,
    TextScaler textScaler,
    K key,
  ) {
    final builder = ParagraphBuilder(style.getParagraphStyle())
      ..pushStyle(style.getTextStyle(textScaler: textScaler))
      ..addText(text);

    final paragraph = builder.build()
      ..layout(const ParagraphConstraints(width: double.infinity));

    final previous = _cache.remove(key);
    previous?.dispose();
    if (_cache.length >= maximumSize) {
      final oldestKey = _cache.keys.first;
      _cache.remove(oldestKey)?.dispose();
    }
    _cache[key] = paragraph;
    return paragraph;
  }

  /// Disposes and removes all cached [Paragraph]s.
  void clear() {
    for (final paragraph in _cache.values) {
      paragraph.dispose();
    }
    _cache.clear();
  }

  /// Number of [Paragraph]s currently cached.
  int get length => _cache.length;
}

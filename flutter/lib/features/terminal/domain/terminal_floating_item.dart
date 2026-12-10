import 'dart:typed_data';

/// Which horizontal edge of the terminal viewport the floating bubble docks to.
enum TerminalFloatingDockEdge { left, right }

/// Ephemeral snapshot of a minimized terminal file viewer docked to the edge of
/// the terminal viewport.
///
/// Strictly scoped to a single node ([nodeId]) so switching nodes never leaks
/// floated items across hosts.
class TerminalFloatingItem {
  const TerminalFloatingItem({
    required this.id,
    required this.nodeId,
    required this.path,
    required this.title,
    required this.subtitle,
    required this.floatedAt,
    this.scrollOffset = 0.0,
    this.showSource = false,
    this.cachedText,
    this.cachedImageBytes,
    this.cachedTruncated = false,
    this.cachedSize = 0,
  });

  /// Deterministic identity for deduplicating floated files.
  static String idFor(String path) => 'file:$path';

  final String id;
  final String nodeId;
  final String path;
  final String title;
  final String subtitle;
  final double scrollOffset;
  final bool showSource;
  final String? cachedText;
  final Uint8List? cachedImageBytes;
  final bool cachedTruncated;
  final int cachedSize;
  final DateTime floatedAt;

  TerminalFloatingItem copyWith({
    String? id,
    String? nodeId,
    String? path,
    String? title,
    String? subtitle,
    double? scrollOffset,
    bool? showSource,
    String? cachedText,
    Uint8List? cachedImageBytes,
    bool? cachedTruncated,
    int? cachedSize,
    DateTime? floatedAt,
  }) {
    return TerminalFloatingItem(
      id: id ?? this.id,
      nodeId: nodeId ?? this.nodeId,
      path: path ?? this.path,
      title: title ?? this.title,
      subtitle: subtitle ?? this.subtitle,
      scrollOffset: scrollOffset ?? this.scrollOffset,
      showSource: showSource ?? this.showSource,
      cachedText: cachedText ?? this.cachedText,
      cachedImageBytes: cachedImageBytes ?? this.cachedImageBytes,
      cachedTruncated: cachedTruncated ?? this.cachedTruncated,
      cachedSize: cachedSize ?? this.cachedSize,
      floatedAt: floatedAt ?? this.floatedAt,
    );
  }
}

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// Which horizontal edge of the terminal viewport the floating bubble docks to.
enum TerminalFloatingDockEdge { left, right }

/// Distinguishes floated file viewers, git diffs, minimized Dev Preview
/// sessions, and minimized external browser windows.
enum TerminalFloatingItemKind { file, diff, devPreview, browser }

/// Ephemeral snapshot of a minimized terminal file viewer, git diff viewer, or
/// Dev Preview session docked to the edge of the terminal viewport.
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
    this.kind = TerminalFloatingItemKind.file,
    this.previewUrl,
    this.browserTabId,
    this.hmrConnected = false,
    this.diffRepo,
    this.diffStaged = false,
    this.scrollOffset = 0.0,
    this.showSource = false,
    this.cachedText,
    this.cachedImageBytes,
    this.cachedVideoPath,
    this.cachedTruncated = false,
    this.cachedSize = 0,
    this.comments = const <TerminalInlineComment>[],
  });

  /// Deterministic identity for deduplicating floated files.
  static String idFor(String path) => 'file:$path';

  /// Deterministic identity for deduplicating floated git diffs.
  static String idForDiff(String path, {required bool staged}) =>
      'diff:${staged ? 'staged' : 'unstaged'}:$path';

  /// Deterministic identity for deduplicating floated Dev Preview sessions.
  static String idForDevPreview(String hostLabel) => 'preview:$hostLabel';

  /// Deterministic identity for deduplicating floated external browser windows.
  static String idForBrowser(String tabId) => 'browser:$tabId';

  final String id;
  final String nodeId;
  final String path;
  final String title;
  final String subtitle;
  final TerminalFloatingItemKind kind;
  final String? previewUrl;
  final String? browserTabId;
  final bool hmrConnected;
  final String? diffRepo;
  final bool diffStaged;
  final double scrollOffset;
  final bool showSource;
  final String? cachedText;
  final Uint8List? cachedImageBytes;
  final String? cachedVideoPath;
  final bool cachedTruncated;
  final int cachedSize;
  final List<TerminalInlineComment> comments;
  final DateTime floatedAt;

  bool get isFile => kind == TerminalFloatingItemKind.file;
  bool get isDiff => kind == TerminalFloatingItemKind.diff;
  bool get isDevPreview => kind == TerminalFloatingItemKind.devPreview;
  bool get isBrowser => kind == TerminalFloatingItemKind.browser;
  int get commentCount => comments.length;

  TerminalFloatingItem copyWith({
    String? id,
    String? nodeId,
    String? path,
    String? title,
    String? subtitle,
    TerminalFloatingItemKind? kind,
    String? previewUrl,
    String? browserTabId,
    bool? hmrConnected,
    String? diffRepo,
    bool? diffStaged,
    double? scrollOffset,
    bool? showSource,
    String? cachedText,
    Uint8List? cachedImageBytes,
    String? cachedVideoPath,
    bool? cachedTruncated,
    int? cachedSize,
    List<TerminalInlineComment>? comments,
    DateTime? floatedAt,
  }) {
    return TerminalFloatingItem(
      id: id ?? this.id,
      nodeId: nodeId ?? this.nodeId,
      path: path ?? this.path,
      title: title ?? this.title,
      subtitle: subtitle ?? this.subtitle,
      kind: kind ?? this.kind,
      previewUrl: previewUrl ?? this.previewUrl,
      browserTabId: browserTabId ?? this.browserTabId,
      hmrConnected: hmrConnected ?? this.hmrConnected,
      diffRepo: diffRepo ?? this.diffRepo,
      diffStaged: diffStaged ?? this.diffStaged,
      scrollOffset: scrollOffset ?? this.scrollOffset,
      showSource: showSource ?? this.showSource,
      cachedText: cachedText ?? this.cachedText,
      cachedImageBytes: cachedImageBytes ?? this.cachedImageBytes,
      cachedVideoPath: cachedVideoPath ?? this.cachedVideoPath,
      cachedTruncated: cachedTruncated ?? this.cachedTruncated,
      cachedSize: cachedSize ?? this.cachedSize,
      comments: comments ?? this.comments,
      floatedAt: floatedAt ?? this.floatedAt,
    );
  }

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is TerminalFloatingItem &&
          other.id == id &&
          other.nodeId == nodeId &&
          other.path == path &&
          other.title == title &&
          other.subtitle == subtitle &&
          other.kind == kind &&
          other.previewUrl == previewUrl &&
          other.browserTabId == browserTabId &&
          other.hmrConnected == hmrConnected &&
          other.diffRepo == diffRepo &&
          other.diffStaged == diffStaged &&
          other.scrollOffset == scrollOffset &&
          other.showSource == showSource &&
          other.cachedText == cachedText &&
          listEquals(other.cachedImageBytes, cachedImageBytes) &&
          other.cachedVideoPath == cachedVideoPath &&
          other.cachedTruncated == cachedTruncated &&
          other.cachedSize == cachedSize &&
          listEquals(other.comments, comments) &&
          other.floatedAt == floatedAt;

  @override
  int get hashCode => Object.hashAll(<Object?>[
    id,
    nodeId,
    path,
    title,
    subtitle,
    kind,
    previewUrl,
    browserTabId,
    hmrConnected,
    diffRepo,
    diffStaged,
    scrollOffset,
    showSource,
    cachedText,
    cachedImageBytes == null ? null : Object.hashAll(cachedImageBytes!),
    cachedVideoPath,
    cachedTruncated,
    cachedSize,
    Object.hashAll(comments),
    floatedAt,
  ]);
}

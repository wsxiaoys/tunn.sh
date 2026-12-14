import 'dart:async';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// Builder override for rendering a downloaded video file in
/// [TerminalFileViewer], primarily for tests and golden checks.
typedef TerminalVideoPlayerBuilder =
    Widget Function(
      BuildContext context,
      String filePath,
      AppPalette palette,
      Brightness brightness,
    );

/// Target file metadata displayed and loaded by [TerminalFileViewer].
@immutable
class TerminalFileViewerTarget {
  const TerminalFileViewerTarget({
    required this.path,
    required this.name,
    required this.subtitle,
    this.displayPath,
  });

  final String path;

  /// The file's name, shown as the title.
  final String name;

  /// The file's folder, already shortened for display.
  final String subtitle;

  /// Shortened path used in inline comment anchors and agent prompts; falls
  /// back to [path] when omitted.
  final String? displayPath;
}

/// Snapshot of a [TerminalFileViewer]'s reading position, loaded content, and
/// queued inline comments, captured when minimizing the viewer to an
/// edge-docked floating window and passed back on restore.
@immutable
class TerminalFileViewerSnapshot {
  const TerminalFileViewerSnapshot({
    this.scrollOffset = 0,
    this.showSource = false,
    this.cachedText,
    this.cachedImageBytes,
    this.cachedVideoPath,
    this.cachedTruncated = false,
    this.cachedSize = 0,
    this.comments = const <TerminalInlineComment>[],
  });

  /// Initial vertical scroll offset when restoring a floated viewer.
  final double scrollOffset;

  /// Initial Markdown source-mode toggle when restoring a floated viewer.
  final bool showSource;

  /// Cached text content for instant restore while refreshing in background.
  final String? cachedText;

  /// Cached image bytes for instant restore while refreshing in background.
  final Uint8List? cachedImageBytes;

  /// Cached local video file path for instant restore from a floating window.
  final String? cachedVideoPath;

  /// Whether [cachedText] was truncated at `textMaxBytes`.
  final bool cachedTruncated;

  /// Byte size associated with [cachedText], [cachedImageBytes], or
  /// [cachedVideoPath].
  final int cachedSize;

  /// Queued inline comments (e.g. captured and restored via a floating window).
  final List<TerminalInlineComment> comments;
}

/// Inline-comment configuration and callbacks for [TerminalFileViewer].
@immutable
class TerminalFileViewerCommentsConfig {
  const TerminalFileViewerCommentsConfig({
    this.initialInlineDraft,
    this.initialTrayOpen = false,
    this.onSendComments,
    this.onCommentsChanged,
  });

  /// Optional initial inline comment draft to open immediately.
  final TerminalInlineCommentDraft? initialInlineDraft;

  /// Optional initial open state for the comments review tray.
  final bool initialTrayOpen;

  /// Invoked when the user sends queued inline comments to the terminal agent.
  /// Returns `true` on success so the viewer clears its queue.
  final FutureOr<bool> Function(String prompt, int commentCount)?
  onSendComments;

  /// Invoked whenever the queued inline comments change so a hosting route can
  /// keep a persisted floating window in sync.
  final ValueChanged<List<TerminalInlineComment>>? onCommentsChanged;
}

/// Navigation, link, float, and video-rendering hooks for [TerminalFileViewer].
@immutable
class TerminalFileViewerActions {
  const TerminalFileViewerActions({
    required this.onBack,
    required this.onInsert,
    this.onOpenLink,
    this.onMinimize,
    this.videoPlayerBuilder,
  });

  final VoidCallback onBack;
  final ValueChanged<String> onInsert;

  /// Opens a link tapped in a rendered document; null leaves links inert.
  final ValueChanged<String>? onOpenLink;

  /// Minimizes the viewer into a floating window, passing a snapshot of its
  /// current scroll position, mode, loaded content, and queued comments.
  final ValueChanged<TerminalFileViewerSnapshot>? onMinimize;

  /// Optional builder for the video player body; defaults to
  /// `TerminalVideoPlayer`.
  final TerminalVideoPlayerBuilder? videoPlayerBuilder;
}

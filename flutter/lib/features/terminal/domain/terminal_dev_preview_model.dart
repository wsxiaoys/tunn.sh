import 'dart:typed_data';

import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// Kind of target anchored by a [TerminalDevPreviewComment].
enum TerminalDevPreviewCommentTargetKind { text, element, screenshot }

/// Pure Dart domain model for an inline UI/copy/screenshot comment anchored to
/// a selected target inside the in-terminal Dev Preview overlay.
class TerminalDevPreviewComment {
  const TerminalDevPreviewComment({
    required this.id,
    required this.selectedText,
    required this.selector,
    required this.comment,
    this.targetKind = TerminalDevPreviewCommentTargetKind.text,
    this.screenshotBytes,
  });

  final String id;
  final String selectedText;
  final String selector;
  final String comment;
  final TerminalDevPreviewCommentTargetKind targetKind;
  final Uint8List? screenshotBytes;

  TerminalInlineComment toInlineComment() {
    return TerminalInlineComment(
      id: id,
      kind: switch (targetKind) {
        TerminalDevPreviewCommentTargetKind.text =>
          TerminalInlineCommentKind.text,
        TerminalDevPreviewCommentTargetKind.element =>
          TerminalInlineCommentKind.element,
        TerminalDevPreviewCommentTargetKind.screenshot =>
          TerminalInlineCommentKind.screenshot,
      },
      targetLabel: selectedText,
      anchor: selector,
      comment: comment,
      screenshotBytes: screenshotBytes,
    );
  }

  factory TerminalDevPreviewComment.fromInlineComment(
    TerminalInlineComment item,
  ) {
    return TerminalDevPreviewComment(
      id: item.id,
      selectedText: item.targetLabel,
      selector: item.anchor,
      comment: item.comment,
      targetKind: switch (item.kind) {
        TerminalInlineCommentKind.element =>
          TerminalDevPreviewCommentTargetKind.element,
        TerminalInlineCommentKind.screenshot =>
          TerminalDevPreviewCommentTargetKind.screenshot,
        TerminalInlineCommentKind.text ||
        TerminalInlineCommentKind.line ||
        TerminalInlineCommentKind.hunk ||
        TerminalInlineCommentKind.quote =>
          TerminalDevPreviewCommentTargetKind.text,
      },
      screenshotBytes: item.screenshotBytes,
    );
  }
}

/// Pure Dart domain model for the in-terminal Dev Preview overlay mock.
///
/// Kept free of Flutter UI imports so `architecture_boundary_test.dart`
/// enforces a clean domain boundary. Designed to integrate with detected
/// ports (#720), the edge-docked floating window (#756), and the image
/// markup editor (#759).
class TerminalDevPreviewSession {
  const TerminalDevPreviewSession({
    required this.nodeName,
    required this.port,
    this.path = '/dashboard',
    this.scheme = 'http',
    this.hmrConnected = true,
    this.rewriteHostToLocalhost = true,
    this.comments = const <TerminalDevPreviewComment>[],
  });

  /// Parses a room/loopback dev-server URL into a [TerminalDevPreviewSession].
  ///
  /// Returns `null` when [rawUrl] is not a valid `http`/`https` URL with a
  /// non-empty host.
  static TerminalDevPreviewSession? fromUrl(
    String rawUrl, {
    required String fallbackNodeName,
  }) {
    final uri = Uri.tryParse(rawUrl.trim());
    if (uri == null ||
        (uri.scheme != 'http' && uri.scheme != 'https') ||
        uri.host.isEmpty) {
      return null;
    }
    final host = uri.host;
    final String nodeName;
    if (host.endsWith('.tunn') && host.length > '.tunn'.length) {
      nodeName = host.substring(0, host.length - '.tunn'.length);
    } else {
      nodeName = fallbackNodeName.isNotEmpty ? fallbackNodeName : host;
    }
    final port = uri.hasPort ? uri.port : (uri.scheme == 'https' ? 443 : 80);
    final basePath = uri.path.isEmpty ? '/' : uri.path;
    final path = uri.hasQuery ? '$basePath?${uri.query}' : basePath;
    return TerminalDevPreviewSession(
      nodeName: nodeName,
      port: port,
      path: path,
      scheme: uri.scheme,
      rewriteHostToLocalhost: uri.scheme == 'http',
    );
  }

  final String nodeName;
  final int port;
  final String path;
  final String scheme;
  final bool hmrConnected;
  final bool rewriteHostToLocalhost;
  final List<TerminalDevPreviewComment> comments;

  String get hostLabel => '$nodeName.tunn:$port';

  String get url => '$scheme://$nodeName.tunn:$port$path';

  bool get supportsRewriteHost => scheme == 'http';

  String get localhostHostHeader => port == 80 ? 'localhost' : 'localhost:$port';

  bool get effectiveRewriteHost =>
      supportsRewriteHost && rewriteHostToLocalhost;

  int get commentCount => comments.length;

  TerminalDevPreviewSession copyWith({
    String? nodeName,
    int? port,
    String? path,
    String? scheme,
    bool? hmrConnected,
    bool? rewriteHostToLocalhost,
    List<TerminalDevPreviewComment>? comments,
  }) {
    return TerminalDevPreviewSession(
      nodeName: nodeName ?? this.nodeName,
      port: port ?? this.port,
      path: path ?? this.path,
      scheme: scheme ?? this.scheme,
      hmrConnected: hmrConnected ?? this.hmrConnected,
      rewriteHostToLocalhost:
          rewriteHostToLocalhost ?? this.rewriteHostToLocalhost,
      comments: comments ?? this.comments,
    );
  }

  @override
  bool operator ==(Object other) {
    if (identical(this, other)) {
      return true;
    }
    if (other is! TerminalDevPreviewSession) {
      return false;
    }
    if (nodeName != other.nodeName ||
        port != other.port ||
        path != other.path ||
        scheme != other.scheme ||
        hmrConnected != other.hmrConnected ||
        rewriteHostToLocalhost != other.rewriteHostToLocalhost ||
        comments.length != other.comments.length) {
      return false;
    }
    for (var i = 0; i < comments.length; i++) {
      if (comments[i] != other.comments[i]) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(
    nodeName,
    port,
    path,
    scheme,
    hmrConnected,
    rewriteHostToLocalhost,
    Object.hashAll(comments),
  );

  /// Formats the preview URL and each numbered inline comment for handoff to
  /// the active terminal agent.
  String formatAgentCommentsPrompt({
    Map<String, String> uploadedScreenshotPaths = const <String, String>{},
    String? summary,
  }) {
    if (comments.isEmpty) {
      return 'Inline UI comments on $url: (none)';
    }
    final buffer = StringBuffer()..writeln('Inline UI comments on $url:');
    for (var i = 0; i < comments.length; i++) {
      final item = comments[i];
      final kindLabel = switch (item.targetKind) {
        TerminalDevPreviewCommentTargetKind.text => 'Text',
        TerminalDevPreviewCommentTargetKind.element => 'Element',
        TerminalDevPreviewCommentTargetKind.screenshot => 'Screenshot',
      };
      final targetLabel = switch (item.targetKind) {
        TerminalDevPreviewCommentTargetKind.text => '"${item.selectedText}"',
        TerminalDevPreviewCommentTargetKind.element ||
        TerminalDevPreviewCommentTargetKind.screenshot => item.selectedText,
      };
      buffer.writeln(
        '${i + 1}. [$kindLabel] $targetLabel (${item.selector}): ${item.comment}',
      );
      if (item.targetKind == TerminalDevPreviewCommentTargetKind.screenshot) {
        final uploadedPath = uploadedScreenshotPaths[item.id];
        if (uploadedPath != null && uploadedPath.isNotEmpty) {
          buffer.writeln('  Image: $uploadedPath');
        }
      }
    }
    final body = buffer.toString().trimRight();
    final trimmedSummary = summary?.trim() ?? '';
    if (trimmedSummary.isNotEmpty) {
      return '$body\n\n$trimmedSummary';
    }
    return body;
  }
}

/// Returns realistic mock inline UI/copy/screenshot review comments for UI
/// previews and widget tests, covering all three target kinds folded together.
List<TerminalDevPreviewComment> mockTerminalDevPreviewComments() {
  return const <TerminalDevPreviewComment>[
    TerminalDevPreviewComment(
      id: 'comment-1',
      selectedText: 'ACTIVE TUNNELS',
      selector: '.kpi-card[data-metric="tunnels"] .label',
      comment: 'Shorten label to "TUNNELS" to match mobile density',
    ),
    TerminalDevPreviewComment(
      id: 'comment-2',
      targetKind: TerminalDevPreviewCommentTargetKind.element,
      selectedText: '<LatencyChart />',
      selector: 'section.latency-chart',
      comment: 'Increase bar corner radius and add a 20ms max label',
    ),
    TerminalDevPreviewComment(
      id: 'comment-3',
      targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
      selectedText: 'Annotated screenshot',
      selector: 'viewport · 390×844',
      comment:
          'Circled header spacing and arrowed the chart title (via #759 markup)',
    ),
  ];
}

/// Returns a realistic mock [TerminalDevPreviewSession] for UI previews and
/// widget tests, using neutral host names.
TerminalDevPreviewSession mockTerminalDevPreviewSession({
  String nodeName = 'workstation-a',
  int port = 5173,
  List<TerminalDevPreviewComment> comments =
      const <TerminalDevPreviewComment>[],
}) {
  return TerminalDevPreviewSession(
    nodeName: nodeName,
    port: port,
    comments: comments,
  );
}

import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';

/// Resolved native action for a link emitted from the embedded `tunn-sh-chat`
/// WebView (`openNewTab` / `target="_blank"`).
sealed class TerminalChatLinkAction {
  const TerminalChatLinkAction();
}

/// A validated chat-origin `/__tunn_tabs` sentinel link requesting the native
/// `TerminalTabSelector` bottom sheet.
final class TerminalChatTabsAction extends TerminalChatLinkAction {
  const TerminalChatTabsAction();

  @override
  bool operator ==(Object other) => other is TerminalChatTabsAction;

  @override
  int get hashCode => runtimeType.hashCode;

  @override
  String toString() => 'TerminalChatTabsAction()';
}

/// A validated chat-origin `/__tunn_file?uri=file://...` file link target to
/// route through `handleTerminalFilePathTap`.
final class TerminalChatFileLinkAction extends TerminalChatLinkAction {
  const TerminalChatFileLinkAction(this.target);

  final TerminalFilePathTarget target;

  @override
  bool operator ==(Object other) =>
      other is TerminalChatFileLinkAction && other.target == target;

  @override
  int get hashCode => target.hashCode;

  @override
  String toString() => 'TerminalChatFileLinkAction($target)';
}

/// An external or loopback `http://` / `https://` URL to route through
/// `TerminalUrlSheet`.
final class TerminalChatUrlLinkAction extends TerminalChatLinkAction {
  const TerminalChatUrlLinkAction(this.url);

  final String url;

  @override
  bool operator ==(Object other) =>
      other is TerminalChatUrlLinkAction && other.url == url;

  @override
  int get hashCode => url.hashCode;

  @override
  String toString() => 'TerminalChatUrlLinkAction($url)';
}

/// Classifies a tapped link [rawUrl] emitted from the embedded `tunn-sh-chat`
/// WebView for a node named [nodeName] serving chat on [chatPort].
///
/// - Chat-origin `/__tunn_tabs` sentinels (exact `http`, host
///   `<nodeName>.tunn`, port `chatPort`, path `/__tunn_tabs`, empty userInfo)
///   return [TerminalChatTabsAction].
/// - Chat-origin `/__tunn_file?uri=...` redirects (exact `http`, host
///   `<nodeName>.tunn`, port `chatPort`, path `/__tunn_file`, empty userInfo)
///   validate the inner `file://` URI and parse it via [parseOsc8FileUri] into
///   a [TerminalChatFileLinkAction]. Invalid or empty `/__tunn_file` params
///   return `null` so broken internal sentinel URLs never open
///   `TerminalUrlSheet`.
/// - All other `http://` / `https://` URLs with a non-empty host return a
///   [TerminalChatUrlLinkAction].
/// - Non-HTTP(S) schemes or malformed/empty URLs return `null`.
TerminalChatLinkAction? resolveTerminalChatLink(
  String rawUrl, {
  required String nodeName,
  required int chatPort,
}) {
  final trimmed = rawUrl.trim();
  if (trimmed.isEmpty) {
    return null;
  }
  final uri = Uri.tryParse(trimmed);
  if (uri == null) {
    return null;
  }
  final scheme = uri.scheme.toLowerCase();
  if ((scheme != 'http' && scheme != 'https') || uri.host.isEmpty) {
    return null;
  }

  final normalizedNode = nodeName.trim().toLowerCase();
  final isChatOrigin =
      chatPort > 0 &&
      chatPort <= 65535 &&
      normalizedNode.isNotEmpty &&
      scheme == 'http' &&
      uri.userInfo.isEmpty &&
      uri.host.toLowerCase() == '$normalizedNode.tunn' &&
      uri.port == chatPort;

  if (isChatOrigin && uri.path == '/__tunn_tabs') {
    return const TerminalChatTabsAction();
  }

  if (isChatOrigin && uri.path == '/__tunn_file') {
    final String? rawFileUri;
    try {
      rawFileUri = uri.queryParameters['uri']?.trim();
    } on FormatException {
      return null;
    }
    if (rawFileUri == null || rawFileUri.isEmpty) {
      return null;
    }
    final fileUri = Uri.tryParse(rawFileUri);
    if (fileUri == null ||
        fileUri.scheme.toLowerCase() != 'file' ||
        !fileUri.hasAuthority ||
        !hasExplicitFileUriPath(rawFileUri, fileUri)) {
      return null;
    }
    final target = parseOsc8FileUri(fileUri);
    if (target == null) {
      return null;
    }
    return TerminalChatFileLinkAction(target);
  }

  return TerminalChatUrlLinkAction(trimmed);
}

import 'dart:typed_data';

import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/upload_path.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

/// Default coding-agent harness ids used when a node has no live session yet
/// (for example, an unconnected or sleeping node). Shell (`''`) is
/// intentionally excluded.
const defaultShareToAgentHarnesses = <String>[
  'claude',
  'antigravity',
  'codex',
  'opencode',
  'pi',
];

const Map<String, String> _knownHarnessLabels = <String, String>{
  'claude': 'Claude Code',
  'antigravity': 'Antigravity',
  'codex': 'Codex',
  'opencode': 'OpenCode',
  'pi': 'Pi',
};

/// Display label for a coding-agent harness id.
String shareToAgentHarnessLabel(String harnessId) {
  final normalized = harnessId.trim().toLowerCase();
  final known = _knownHarnessLabels[normalized];
  if (known != null) {
    return known;
  }
  if (normalized.isEmpty) {
    return 'Agent';
  }
  return '${normalized[0].toUpperCase()}${normalized.substring(1)}';
}

/// One shared file or image attached to a Share-to-Agent request.
class ShareToAgentAttachment {
  const ShareToAgentAttachment({
    required this.id,
    required this.fileName,
    required this.sizeBytes,
    required this.isImage,
    this.localPath,
    this.thumbnailBytes,
    this.updatedBytes,
    this.markupApplied = false,
  });

  final String id;
  final String fileName;
  final int sizeBytes;
  final bool isImage;
  final String? localPath;
  final Uint8List? thumbnailBytes;
  final Uint8List? updatedBytes;
  final bool markupApplied;

  ShareToAgentAttachment copyWith({
    String? id,
    String? fileName,
    int? sizeBytes,
    bool? isImage,
    String? localPath,
    Uint8List? thumbnailBytes,
    Uint8List? updatedBytes,
    bool? markupApplied,
  }) {
    return ShareToAgentAttachment(
      id: id ?? this.id,
      fileName: fileName ?? this.fileName,
      sizeBytes: sizeBytes ?? this.sizeBytes,
      isImage: isImage ?? this.isImage,
      localPath: localPath ?? this.localPath,
      thumbnailBytes: thumbnailBytes ?? this.thumbnailBytes,
      updatedBytes: updatedBytes ?? this.updatedBytes,
      markupApplied: markupApplied ?? this.markupApplied,
    );
  }
}

/// Composes the final prompt passed to a new coding-agent tab from the user's
/// typed/shared prompt and any space-separated quoted uploaded remote paths.
String composeShareToAgentPrompt({
  required String userPrompt,
  required String uploadedPathsText,
}) {
  final prompt = userPrompt.trim();
  final paths = uploadedPathsText.trim();
  if (prompt.isEmpty) {
    return paths;
  }
  if (paths.isEmpty) {
    return prompt;
  }
  return '$prompt\n$paths';
}

/// Incoming OS share content to hand off to a new coding-agent tab.
class ShareToAgentPayload {
  const ShareToAgentPayload({
    this.sharedText,
    this.sharedUrl,
    this.attachments = const <ShareToAgentAttachment>[],
  });

  final String? sharedText;
  final String? sharedUrl;
  final List<ShareToAgentAttachment> attachments;

  /// Computes the initial prompt text by combining [sharedText] and [sharedUrl]
  /// cleanly without duplicating a URL that already appears in [sharedText].
  String get initialPromptText {
    final text = sharedText?.trim() ?? '';
    final url = sharedUrl?.trim() ?? '';
    if (text.isEmpty) {
      return url;
    }
    if (url.isEmpty || text.contains(url)) {
      return text;
    }
    return '$text\n$url';
  }

  bool get isEmpty => initialPromptText.isEmpty && attachments.isEmpty;
}

/// A room node offered as a target for starting a new coding-agent tab.
class ShareToAgentNodeOption {
  const ShareToAgentNodeOption({
    required this.name,
    required this.isOnline,
    this.isSleeping = false,
    this.isRecent = false,
    this.harnesses = defaultShareToAgentHarnesses,
    this.recentDirs = const <String>[],
    this.home,
    this.supportsCwd = true,
    this.uploadDirectory,
    this.platform,
  });

  final String name;
  final bool isOnline;
  final bool isSleeping;
  final bool isRecent;

  /// Whether this node can be targeted for a share handoff (currently online
  /// or sleeping and wakeable on connect).
  bool get isSelectable => isOnline || isSleeping;

  /// Coding-agent harness ids available on this node. Any empty (`''`) shell
  /// entries are filtered out by [codingAgentHarnesses].
  final List<String> harnesses;
  final List<String> recentDirs;
  final String? home;
  final bool supportsCwd;

  /// Optional per-host custom upload directory override (matching
  /// `RoomTarget.uploadDirectory`).
  final String? uploadDirectory;

  /// Optional node platform in `os/arch` form (e.g. `windows/amd64`).
  final String? platform;

  /// Coding-agent harnesses available on this node (strictly excluding Shell),
  /// deduplicated case-insensitively. Returns an empty list when the node
  /// reports no coding agents.
  List<String> get codingAgentHarnesses {
    final filtered = <String>[];
    final seen = <String>{};
    for (final raw in harnesses) {
      final id = raw.trim().toLowerCase();
      if (id.isEmpty || !seen.add(id)) {
        continue;
      }
      filtered.add(id);
    }
    return List<String>.unmodifiable(filtered);
  }

  /// Display path for where shared attachments will be uploaded on this node,
  /// reusing the exact convention from `TerminalUploadController`.
  String uploadDestinationDisplay(DateTime now) {
    final isWindows = isWindowsPlatform(platform);
    final resolvedHome = home?.trim();
    if (resolvedHome != null && resolvedHome.isNotEmpty) {
      final absolute = resolveUploadDirectory(
        home: resolvedHome,
        now: now,
        custom: uploadDirectory,
        isWindows: isWindows,
      );
      final normalizedHome = isWindows || isWindowsDrivePath(resolvedHome)
          ? toSftpWindowsPath(resolvedHome)
          : resolvedHome;
      return tildePath(absolute, normalizedHome);
    }
    final custom = uploadDirectory?.trim();
    if (custom != null && custom.isNotEmpty) {
      return custom;
    }
    return '~/$defaultUploadDirectoryName/${uploadDateDirectory(now)}';
  }
}

/// Picks the default target node: prefers the first online recent node, then
/// the first online node, then the first sleeping recent node, then the first
/// sleeping node, or `null` if no node is online or sleeping.
ShareToAgentNodeOption? selectDefaultShareNode(
  List<ShareToAgentNodeOption> nodes,
) {
  for (final node in nodes) {
    if (node.isOnline && node.isRecent) {
      return node;
    }
  }
  for (final node in nodes) {
    if (node.isOnline) {
      return node;
    }
  }
  for (final node in nodes) {
    if (node.isSleeping && node.isRecent) {
      return node;
    }
  }
  for (final node in nodes) {
    if (node.isSleeping) {
      return node;
    }
  }
  return null;
}

/// Final user-confirmed submission to upload attachments (if any) and launch a
/// new coding-agent tab on [nodeName].
class ShareToAgentSubmission {
  const ShareToAgentSubmission({
    required this.nodeName,
    required this.harness,
    required this.prompt,
    required this.attachments,
    this.cwd,
  });

  final String nodeName;
  final String harness;
  final String? cwd;
  final String prompt;
  final List<ShareToAgentAttachment> attachments;
}

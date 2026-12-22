import 'package:file_picker/file_picker.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/platform/external_url_opener.dart';
import 'package:tunn_app/core/presentation/adaptive_modal_sheet.dart';
import 'package:tunn_app/core/presentation/tunn_toast.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/terminal_file_path_extractor.dart';
import 'package:tunn_app/features/terminal/domain/terminal_url_extractor.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_file_path_resolver.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page_deps.dart'
    show TerminalUploadSource;
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_file_sheet.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_url_sheet.dart';

/// Resolves [rawPath] against [cwd] / [home] synchronously for immediate display
/// in the file confirmation sheet while remote SFTP stat resolves.
String bestEffortInitialTerminalPath(
  String rawPath, {
  required String? cwd,
  required String? home,
}) {
  final trimmed = rawPath.trim();
  if (trimmed == '~' || trimmed.startsWith('~/')) {
    if (home != null && home.isNotEmpty) {
      final normalized = normalizePosixPath(expandTildePath(trimmed, home));
      if (normalized.isNotEmpty) {
        return normalized;
      }
    }
    return trimmed;
  }
  if (trimmed.startsWith('/')) {
    final normalized = normalizePosixPath(trimmed);
    return normalized.isEmpty ? trimmed : normalized;
  }
  if (cwd != null && cwd.startsWith('/')) {
    final normalized = normalizePosixPath(joinPath(cwd, trimmed));
    if (normalized.isNotEmpty) {
      return normalized;
    }
  }
  return trimmed;
}

/// Handles a tap on an `http://` / `https://` link in the terminal — a URL
/// printed as text, or an OSC 8 hyperlink whose label is just `#376`.
///
/// Routing by target: a loopback host (`localhost`, `127.0.0.1`, …) is the
/// node's own dev server, so it is rewritten to the node's room name and
/// only offers the in-app Browser (the system browser cannot route through
/// the room's SOCKS5 proxy). Every other link defaults to opening in the
/// in-app Browser (`Open`), with `External` (system browser on this device)
/// and `Copy` as secondary actions. Either way the user confirms first — a
/// tap in Input line mode is usually meant to dismiss the keyboard, not to
/// navigate.
Future<void> handleTerminalUrlTap({
  required BuildContext context,
  required String rawUrl,
  required String nodeName,
  required ValueChanged<String>? onOpenBrowserUrl,
  ValueChanged<String>? onOpenDevPreview,
}) async {
  if (onOpenBrowserUrl == null && onOpenDevPreview == null) {
    return;
  }
  final inAppOnly = isLoopbackUrl(rawUrl);
  final resolvedUrl = inAppOnly
      ? rewriteLoopbackForNode(rawUrl, nodeName)
      : rawUrl;
  final action = await showTunnAdaptiveSheet<TerminalUrlAction>(
    context: context,
    useSafeArea: false,
    maxWidth: 460,
    showDragHandle: true,
    isScrollControlled: false,
    builder: (context) => TerminalUrlSheet(
      url: resolvedUrl,
      rewrittenFrom: resolvedUrl == rawUrl ? null : rawUrl,
      external: !inAppOnly,
      preferDevPreview: inAppOnly && onOpenDevPreview != null,
      canOpenInApp: inAppOnly || onOpenBrowserUrl != null,
    ),
  );
  if (!context.mounted || action == null) {
    return;
  }
  switch (action) {
    case TerminalUrlAction.openInApp:
      if (inAppOnly && onOpenDevPreview != null) {
        onOpenDevPreview(resolvedUrl);
      } else {
        onOpenBrowserUrl?.call(resolvedUrl);
      }
    case TerminalUrlAction.openExternal:
      final opened = await openExternalUrl(resolvedUrl);
      if (!opened && context.mounted) {
        showTunnToast(context, 'Could not open link');
      }
    case TerminalUrlAction.copy:
      await Clipboard.setData(ClipboardData(text: resolvedUrl));
      if (!context.mounted) {
        return;
      }
      showTunnToast(context, 'URL copied');
  }
}

/// Handles a tap on an OSC 8 `file://` hyperlink or plain-text POSIX path in
/// the terminal.
///
/// - Explicit OSC 8 `file://` links open the confirmation sheet immediately
///   (0 ms) — already resolved on a fresh browse-cache hit, or resolving
///   concurrently with the sheet animation while keeping `Copy` enabled.
/// - Plain-text paths confirm existence first (0-RTT positive cache fast-path
///   or parallel `stat`) so non-existent prose tokens stay completely silent.
Future<void> handleTerminalFilePathTap({
  required BuildContext context,
  required TerminalSessionController session,
  required TerminalFilePathTarget target,
  required bool Function() isStillCurrent,
  required Future<void> Function(
    TerminalSessionController session, {
    String? initialDirectory,
  })
  onOpenFilesPanel,
  required Future<void> Function(TerminalSessionController session, String path)
  onOpenFileViewer,
  ResolvedTerminalFile? resolvedHint,
}) async {
  if (!session.isConnected) {
    if (target.fromOsc8 &&
        context.mounted &&
        ModalRoute.of(context)?.isCurrent == true) {
      showTunnToast(context, 'Not connected');
    }
    return;
  }

  final TerminalFileSheetResult? result;
  if (target.fromOsc8) {
    if (!context.mounted || ModalRoute.of(context)?.isCurrent != true) {
      return;
    }
    final cached = peekResolvedTerminalFilePath(
      target: target,
      filesCache: session.filesCache,
      cwd: session.cwd,
    );
    if (cached != null) {
      result = await showTunnAdaptiveSheet<TerminalFileSheetResult>(
        context: context,
        useSafeArea: false,
        maxWidth: 460,
        showDragHandle: true,
        isScrollControlled: false,
        builder: (context) => TerminalFileSheet(resolved: cached),
      );
    } else {
      final home = session.filesCache.peekHome;
      final initialPath = bestEffortInitialTerminalPath(
        target.rawPath,
        cwd: session.cwd,
        home: home,
      );
      final initialDisplayPath = home != null && home.isNotEmpty
          ? tildePath(initialPath, home)
          : initialPath;
      final resolution =
          resolveTerminalFilePath(
            target: target,
            filesCache: session.filesCache,
            cwd: session.cwd,
          ).then<TerminalFileResolutionOutcome>(
            (resolved) => (resolved: resolved, error: null),
            onError: (Object error, StackTrace _) =>
                (resolved: null, error: error),
          );
      result = await showTunnAdaptiveSheet<TerminalFileSheetResult>(
        context: context,
        useSafeArea: false,
        maxWidth: 460,
        showDragHandle: true,
        isScrollControlled: false,
        builder: (context) => TerminalFileSheet(
          initialTarget: target,
          initialPath: initialPath,
          initialDisplayPath: initialDisplayPath,
          resolution: resolution,
        ),
      );
    }
  } else {
    final ResolvedTerminalFile? resolved;
    if (resolvedHint != null) {
      resolved = resolvedHint;
    } else {
      try {
        resolved = await resolveTerminalFilePath(
          target: target,
          filesCache: session.filesCache,
          cwd: session.cwd,
        );
      } catch (_) {
        return;
      }
    }
    if (!context.mounted ||
        !isStillCurrent() ||
        ModalRoute.of(context)?.isCurrent != true ||
        resolved == null) {
      return;
    }
    result = await showTunnAdaptiveSheet<TerminalFileSheetResult>(
      context: context,
      useSafeArea: false,
      maxWidth: 460,
      showDragHandle: true,
      isScrollControlled: false,
      builder: (context) => TerminalFileSheet(resolved: resolved),
    );
  }

  if (!context.mounted || result == null) {
    return;
  }
  switch (result.kind) {
    case TerminalFileActionKind.copy:
      await Clipboard.setData(ClipboardData(text: result.path));
      if (!context.mounted) {
        return;
      }
      showTunnToast(context, 'Path copied');
    case TerminalFileActionKind.openFolder:
      final dir = result.isDirectory ? result.path : dirName(result.path);
      await onOpenFilesPanel(
        session,
        initialDirectory: dir.isEmpty ? '/' : dir,
      );
    case TerminalFileActionKind.open:
      await onOpenFileViewer(session, result.path);
  }
}

/// Default file picker for the terminal's attach flow.
///
/// Tapping the upload keycap requests [TerminalUploadSource.image]
/// (`FileType.image` — PHPicker on iOS, no photo permission needed) so
/// screenshots and photos are one tap away. Long-pressing requests
/// [TerminalUploadSource.file] (`FileType.any` — local document picker)
/// so arbitrary files can be uploaded without leaving the terminal.
Future<List<SftpUploadFile>?> pickDefaultTerminalUploadFiles({
  TerminalUploadSource source = TerminalUploadSource.image,
}) async {
  final List<PlatformFile> picked = await FilePicker.pickFiles(
    type: switch (source) {
      TerminalUploadSource.image => FileType.image,
      TerminalUploadSource.file => FileType.any,
    },
  );
  if (picked.isEmpty) {
    return null;
  }
  final files = <SftpUploadFile>[];
  for (final file in picked) {
    final size = file.lengthSync() ?? await file.length() ?? 0;
    final path = file.path;
    files.add(
      path != null
          ? SftpUploadFile.local(localPath: path, name: file.name, size: size)
          : SftpUploadFile(
              source: file.readAsByteStream,
              name: file.name,
              size: size,
            ),
    );
  }
  return files;
}

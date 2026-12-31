import 'dart:async';
import 'dart:collection';
import 'dart:io';
import 'dart:typed_data';

import 'package:flutter/material.dart';
import 'package:flutter/scheduler.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/platform/share_handoff_service.dart';
import 'package:tunn_app/core/presentation/image_markup/image_markup_page.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/core/theme/theme_controller.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart';
import 'package:tunn_app/features/terminal/domain/share_to_agent_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/share_to_agent_sheet.dart';

/// Maximum image file size (8 MiB) eagerly read into memory for thumbnail
/// previews in [ShareToAgentSheet]. Larger images still upload from disk.
const int maxShareThumbnailBytes = 8 * 1024 * 1024;

/// Signature for presenting the fullscreen image markup editor.
typedef ShareToAgentImageAnnotator =
    Future<TerminalImageMarkupResult?> Function({
      required BuildContext context,
      required Uint8List imageBytes,
      required AppPalette palette,
    });

/// Coordinates incoming OS share handoffs (Android Share Intent / iOS Share
/// Extension) end-to-end: presents [ShareToAgentSheet], handles optional image
/// markup, uploads attachments over SFTP via [TerminalUploadController], opens
/// the target node's terminal, launches a new coding-agent tab with the
/// composed prompt, and cleans up staged share batches.
class ShareToAgentCoordinator {
  ShareToAgentCoordinator({
    required this._shareHandoffService,
    required this._roomController,
    required this._workspaceController,
    required this._sftpRepository,
    required this._themeController,
    required this._contextProvider,
    required this._openTerminalForNode,
    this._clock = DateTime.now,
    this._ctrlReadyTimeout = const Duration(seconds: 15),
    this._roomLoadTimeout = const Duration(seconds: 5),
    ShareToAgentImageAnnotator? annotateImage,
  }) : _annotateImage = annotateImage ?? _defaultAnnotateImage;

  ShareHandoffService _shareHandoffService;
  RoomController _roomController;
  TerminalWorkspaceController _workspaceController;
  SftpRepository _sftpRepository;
  ThemeController _themeController;
  final BuildContext? Function() _contextProvider;
  final Future<void> Function(RoomNode node) _openTerminalForNode;
  DateTime Function() _clock;
  final Duration _ctrlReadyTimeout;
  final Duration _roomLoadTimeout;
  final ShareToAgentImageAnnotator _annotateImage;

  StreamSubscription<BridgeSharePayload>? _subscription;
  final Queue<BridgeSharePayload> _queue = Queue<BridgeSharePayload>();
  final Set<String> _seenBatchIds = <String>{};
  final Set<VoidCallback> _activeWaitCancels = <VoidCallback>{};
  final _ForwardingListenable _nodesListenable = _ForwardingListenable();
  RoomController? _attachedRoomController;
  TerminalWorkspaceController? _attachedWorkspaceController;
  bool _started = false;
  bool _presenting = false;
  bool _disposed = false;

  /// Begins listening to [ShareHandoffService] and drains any cold-start
  /// pending share payload. Safe to call once; subsequent calls are no-ops.
  void start() {
    if (_disposed || _started) {
      return;
    }
    _started = true;
    _subscribe();
    unawaited(_drainInitialPendingShare());
  }

  /// Updates mutable dependencies when [AppShell] rebuilds with new instances.
  void update({
    required ShareHandoffService shareHandoffService,
    required RoomController roomController,
    required TerminalWorkspaceController workspaceController,
    required SftpRepository sftpRepository,
    required ThemeController themeController,
    required DateTime Function() clock,
  }) {
    final serviceChanged = !identical(
      _shareHandoffService,
      shareHandoffService,
    );
    final nodeSourcesChanged =
        !identical(_roomController, roomController) ||
        !identical(_workspaceController, workspaceController);
    final wasListeningToNodes = _hasAttachedNodeListeners;
    if (wasListeningToNodes && nodeSourcesChanged) {
      _detachNodeListeners();
    }
    _shareHandoffService = shareHandoffService;
    _roomController = roomController;
    _workspaceController = workspaceController;
    _sftpRepository = sftpRepository;
    _themeController = themeController;
    _clock = clock;
    if (wasListeningToNodes && nodeSourcesChanged && !_disposed) {
      _attachNodeListeners();
      _scheduleNodesNotification();
    }
    if (serviceChanged && _started && !_disposed) {
      unawaited(_subscription?.cancel());
      _subscription = null;
      _subscribe();
      unawaited(_drainInitialPendingShare());
    }
  }

  bool get _hasAttachedNodeListeners =>
      _attachedRoomController != null || _attachedWorkspaceController != null;

  void _attachNodeListeners() {
    if (_disposed) {
      return;
    }
    _detachNodeListeners();
    _attachedRoomController = _roomController;
    _attachedWorkspaceController = _workspaceController;
    _roomController.addListener(_onNodesSourceChanged);
    _workspaceController.addListener(_onNodesSourceChanged);
  }

  void _detachNodeListeners() {
    final room = _attachedRoomController;
    _attachedRoomController = null;
    if (room != null) {
      room.removeListener(_onNodesSourceChanged);
    }
    final workspace = _attachedWorkspaceController;
    _attachedWorkspaceController = null;
    if (workspace != null) {
      workspace.removeListener(_onNodesSourceChanged);
    }
  }

  void _onNodesSourceChanged() {
    if (_disposed) {
      return;
    }
    _scheduleNodesNotification();
  }

  void _scheduleNodesNotification() {
    final phase = WidgetsBinding.instance.schedulerPhase;
    if (phase == SchedulerPhase.persistentCallbacks) {
      WidgetsBinding.instance.addPostFrameCallback((_) {
        if (!_disposed && _hasAttachedNodeListeners) {
          _nodesListenable.notify();
        }
      });
      return;
    }
    _nodesListenable.notify();
  }

  void _subscribe() {
    _subscription = _shareHandoffService.incomingShares.listen(
      _enqueue,
      onError: (Object _) {
        // Ignore stream errors; platform bridge already swallows channel errors.
      },
    );
  }

  Future<void> _drainInitialPendingShare() async {
    try {
      final pending = await _shareHandoffService.takePendingShare();
      if (_disposed || pending == null) {
        return;
      }
      _enqueue(pending);
    } catch (_) {
      // Best-effort cold-start drain.
    }
  }

  void _enqueue(BridgeSharePayload payload) {
    if (_disposed) {
      return;
    }
    if (payload.batchId.isNotEmpty && !_seenBatchIds.add(payload.batchId)) {
      return;
    }
    _queue.addLast(payload);
    if (!_presenting) {
      unawaited(_processQueue());
    }
  }

  Future<void> _processQueue() async {
    if (_presenting || _disposed) {
      return;
    }
    _presenting = true;
    try {
      while (!_disposed && _queue.isNotEmpty) {
        final bridgePayload = _queue.removeFirst();
        await _handleBatch(bridgePayload);
      }
    } finally {
      _presenting = false;
    }
  }

  Future<void> _handleBatch(BridgeSharePayload bridgePayload) async {
    final batchId = bridgePayload.batchId;
    try {
      final payload = await _convertPayload(bridgePayload);
      if (_disposed || payload.isEmpty) {
        return;
      }
      await _waitForRoomLoad();
      if (_disposed) {
        return;
      }
      final context = _contextProvider();
      if (context == null || !context.mounted) {
        return;
      }

      final nodes = buildNodeOptions();
      final brightness = Theme.of(context).brightness;
      RoomNode? submittedNode;

      _attachNodeListeners();
      final ShareToAgentSubmission? submission;
      try {
        submission = await showShareToAgentSheet(
          context: context,
          palette: _themeController.palette,
          brightness: brightness,
          payload: payload,
          nodes: nodes,
          nodesListenable: _nodesListenable,
          nodesBuilder: () =>
              _disposed ? const <ShareToAgentNodeOption>[] : buildNodeOptions(),
          clock: _clock,
          onAnnotateAttachment: _handleAnnotateAttachment,
          onExecuteSubmit: (submission, onProgress) async {
            final result = await _executeSubmit(submission, onProgress);
            if (result.error != null) {
              return result.error;
            }
            submittedNode = result.node;
            return null;
          },
        );
      } finally {
        _detachNodeListeners();
      }

      if (!_disposed && submission != null && submittedNode != null) {
        await _openTerminalForNode(submittedNode!);
      }
    } finally {
      if (batchId.isNotEmpty) {
        unawaited(_shareHandoffService.cleanupShareBatch(batchId));
      }
    }
  }

  static bool _shouldWaitForRoom(RoomController controller) =>
      controller.status == RoomStatus.loading ||
      (controller.status == RoomStatus.connecting && controller.room == null);

  Future<void> _waitForRoomLoad() async {
    final roomController = _roomController;
    if (!_shouldWaitForRoom(roomController)) {
      return;
    }
    final completer = Completer<void>();
    void listener() {
      if (!_shouldWaitForRoom(roomController) && !completer.isCompleted) {
        completer.complete();
      }
    }

    roomController.addListener(listener);
    final timer = Timer(_roomLoadTimeout, () {
      if (!completer.isCompleted) {
        completer.complete();
      }
    });
    void cancelWait() {
      timer.cancel();
      if (!completer.isCompleted) {
        completer.complete();
      }
    }

    _activeWaitCancels.add(cancelWait);
    try {
      listener();
      await completer.future;
    } finally {
      _activeWaitCancels.remove(cancelWait);
      timer.cancel();
      roomController.removeListener(listener);
    }
  }

  Future<ShareToAgentPayload> _convertPayload(
    BridgeSharePayload bridgePayload,
  ) async {
    final attachments = <ShareToAgentAttachment>[];
    for (final raw in bridgePayload.attachments) {
      Uint8List? thumbnailBytes;
      var sizeBytes = raw.sizeBytes;
      if (raw.localPath.isNotEmpty) {
        try {
          final file = File(raw.localPath);
          if (await file.exists()) {
            final fileSize = await file.length();
            if (sizeBytes <= 0 && fileSize > 0) {
              sizeBytes = fileSize;
            }
            if (raw.isImage &&
                fileSize > 0 &&
                fileSize <= maxShareThumbnailBytes) {
              thumbnailBytes = await file.readAsBytes();
            }
          }
        } catch (_) {
          // Leave thumbnail null; upload will surface any unreadable file.
        }
      }
      attachments.add(
        ShareToAgentAttachment(
          id: raw.id,
          fileName: raw.fileName,
          sizeBytes: sizeBytes,
          isImage: raw.isImage,
          localPath: raw.localPath.isNotEmpty ? raw.localPath : null,
          thumbnailBytes: thumbnailBytes,
        ),
      );
    }
    return ShareToAgentPayload(
      sharedText: bridgePayload.sharedText,
      sharedUrl: bridgePayload.sharedUrl,
      attachments: List<ShareToAgentAttachment>.unmodifiable(attachments),
    );
  }

  /// Builds the ordered node options for [ShareToAgentSheet]: online nodes
  /// first, then wakeable sleeping nodes (each with the currently active/recent
  /// terminal node flagged as `isRecent` promoted first), then offline nodes,
  /// enriched with live metadata from any cached terminal session.
  @visibleForTesting
  List<ShareToAgentNodeOption> buildNodeOptions() {
    final roomNodes = _roomController.room?.nodes ?? const <RoomNode>[];
    if (roomNodes.isEmpty) {
      return const <ShareToAgentNodeOption>[];
    }
    final activeSession = _workspaceController.activeSession;
    final sessionsByName = <String, TerminalSessionController>{
      for (final session in _workspaceController.sessions)
        session.host.name: session,
    };

    final onlineOptions = <ShareToAgentNodeOption>[];
    final sleepingOptions = <ShareToAgentNodeOption>[];
    final offlineOptions = <ShareToAgentNodeOption>[];

    for (final node in roomNodes) {
      final session = sessionsByName[node.name];
      final isRecent =
          session != null &&
          (activeSession == null || identical(session, activeSession));
      final hasLiveSession =
          session != null &&
          session.isConnected &&
          !session.isUsingSnapshotTabs;

      final reportedHarnesses = session == null
          ? const <String>[]
          : <String>[
              for (final harness in session.availableHarnesses)
                if (harness.id.trim().isNotEmpty) harness.id.trim(),
            ];
      final harnesses = hasLiveSession
          ? reportedHarnesses
          : (reportedHarnesses.isNotEmpty
                ? reportedHarnesses
                : defaultShareToAgentHarnesses);

      final home = session?.filesCache.peekHome;
      final supportsCwd = hasLiveSession ? session.muxer.isNotEmpty : true;
      final recentDirs = _collectRecentDirs(
        node: node,
        session: session,
        home: home,
      );

      final option = ShareToAgentNodeOption(
        name: node.name,
        isOnline: node.online,
        isSleeping: node.sleeping,
        isRecent: isRecent,
        harnesses: harnesses,
        recentDirs: recentDirs,
        home: home,
        supportsCwd: supportsCwd,
        uploadDirectory: session?.host.uploadDirectory,
        platform: node.platform,
      );

      if (node.online) {
        if (isRecent) {
          onlineOptions.insert(0, option);
        } else {
          onlineOptions.add(option);
        }
      } else if (node.sleeping) {
        if (isRecent) {
          sleepingOptions.insert(0, option);
        } else {
          sleepingOptions.add(option);
        }
      } else {
        offlineOptions.add(option);
      }
    }

    return List<ShareToAgentNodeOption>.unmodifiable(<ShareToAgentNodeOption>[
      ...onlineOptions,
      ...sleepingOptions,
      ...offlineOptions,
    ]);
  }

  List<String> _collectRecentDirs({
    required RoomNode node,
    required TerminalSessionController? session,
    required String? home,
  }) => collectRecentFolderSuggestions(
    <String?>[
      if (session != null) ...[
        session.cwd,
        for (final tab in session.tabs) tab.cwd,
      ],
      for (final agent in node.agents) agent.cwd,
      home,
    ],
    home: home,
  );

  Future<ShareToAgentAttachment?> _handleAnnotateAttachment(
    ShareToAgentAttachment attachment,
  ) async {
    Uint8List? originalBytes = attachment.updatedBytes;
    if (originalBytes == null &&
        attachment.localPath != null &&
        attachment.localPath!.isNotEmpty) {
      try {
        final file = File(attachment.localPath!);
        if (await file.exists()) {
          originalBytes = await file.readAsBytes();
        }
      } catch (_) {
        originalBytes = null;
      }
    }
    originalBytes ??= attachment.thumbnailBytes;
    if (originalBytes == null || originalBytes.isEmpty) {
      return null;
    }

    final context = _contextProvider();
    if (context == null || !context.mounted) {
      return null;
    }

    final result = await _annotateImage(
      context: context,
      imageBytes: originalBytes,
      palette: _themeController.palette,
    );
    final pngBytes = result?.pngBytes;
    if (pngBytes == null || pngBytes.isEmpty) {
      return null;
    }

    return attachment.copyWith(
      fileName: _ensurePngExtension(attachment.fileName),
      thumbnailBytes: pngBytes,
      updatedBytes: pngBytes,
      sizeBytes: pngBytes.length,
      markupApplied: true,
    );
  }

  Future<({RoomNode? node, String? error})> _executeSubmit(
    ShareToAgentSubmission submission,
    ShareToAgentProgressCallback onProgress,
  ) async {
    final node = _findReachableNode(submission.nodeName);
    if (node == null) {
      return (node: null, error: 'Node "${submission.nodeName}" is offline.');
    }

    var uploadFiles = const <SftpUploadFile>[];
    if (submission.attachments.isNotEmpty) {
      final uploadFilesResult = await _buildUploadFiles(submission.attachments);
      if (uploadFilesResult.error != null) {
        return (node: null, error: uploadFilesResult.error);
      }
      uploadFiles = uploadFilesResult.files;
    }

    if (_disposed) {
      return (node: null, error: 'Share cancelled.');
    }

    final host = _roomController.hostFor(node);
    final session = _workspaceController.open(
      host,
      snapshotAgents: node.agents,
    );
    _ensureSessionConnecting(session);

    final isSessionReady =
        session.isConnected && session.isSessionAlive && session.hasCtrl;
    if (!isSessionReady) {
      onProgress(null, 'Connecting to ${node.name}…');
    }

    final readyError = await _waitForCtrlReady(session, node.name);
    if (readyError != null) {
      return (node: null, error: readyError);
    }
    if (_disposed) {
      return (node: null, error: 'Share cancelled.');
    }

    var uploadedPathsText = '';
    if (uploadFiles.isNotEmpty) {
      final uploader = TerminalUploadController(
        host: host,
        repository: _sftpRepository,
        openSftp: session.openSftp,
        now: _clock,
      );
      void onUploadChanged() {
        switch (uploader.phase) {
          case TerminalUploadPhase.connecting:
            onProgress(null, 'Connecting to ${node.name}…');
          case TerminalUploadPhase.uploading:
            final items = uploader.items;
            var totalBytes = 0;
            var sentBytes = 0;
            var doneCount = 0;
            for (final item in items) {
              totalBytes += item.file.size;
              sentBytes += item.done ? item.file.size : item.bytesSent;
              if (item.done) {
                doneCount += 1;
              }
            }
            final double? fraction = totalBytes > 0
                ? (sentBytes / totalBytes).clamp(0.0, 1.0)
                : (items.isNotEmpty ? doneCount / items.length : null);
            final status = items.length == 1
                ? 'Uploading ${items.first.file.name}…'
                : 'Uploading ${doneCount < items.length ? doneCount + 1 : items.length} of ${items.length} files…';
            onProgress(fraction, status);
          case TerminalUploadPhase.confirming:
          case TerminalUploadPhase.success:
          case TerminalUploadPhase.failed:
          case TerminalUploadPhase.cancelled:
            break;
        }
      }

      void cancelUpload() {
        unawaited(uploader.cancel());
      }

      uploader.addListener(onUploadChanged);
      _activeWaitCancels.add(cancelUpload);
      try {
        uploader.prepare(uploadFiles);
        await uploader.uploadAll();
        if (_disposed || uploader.phase == TerminalUploadPhase.cancelled) {
          return (node: null, error: 'Share cancelled.');
        }
        if (uploader.phase != TerminalUploadPhase.success) {
          return (node: null, error: uploader.error ?? 'Upload failed.');
        }
        uploadedPathsText = uploader.quotedPathsForInsertion;
      } finally {
        _activeWaitCancels.remove(cancelUpload);
        uploader.removeListener(onUploadChanged);
        uploader.dispose();
      }
    }

    if (_disposed) {
      return (node: null, error: 'Share cancelled.');
    }

    if (uploadFiles.isNotEmpty) {
      _ensureSessionConnecting(session);
      final postUploadReadyError = await _waitForCtrlReady(session, node.name);
      if (postUploadReadyError != null) {
        return (node: null, error: postUploadReadyError);
      }
      if (_disposed) {
        return (node: null, error: 'Share cancelled.');
      }
    }

    final finalPrompt = composeShareToAgentPrompt(
      userPrompt: submission.prompt,
      uploadedPathsText: uploadedPathsText,
    );

    final harnessLabel = shareToAgentHarnessLabel(submission.harness);
    onProgress(null, 'Starting $harnessLabel on ${node.name}…');

    final ok = await session.newTab(
      cwd: submission.cwd,
      harness: submission.harness,
      prompt: finalPrompt.isEmpty ? null : finalPrompt,
    );
    if (!ok) {
      return (
        node: null,
        error:
            session.tabActionFailure ??
            'Could not start $harnessLabel on ${node.name}.',
      );
    }

    return (node: node, error: null);
  }

  RoomNode? _findReachableNode(String nodeName) {
    final nodes = _roomController.room?.nodes;
    if (nodes == null) {
      return null;
    }
    for (final node in nodes) {
      if (node.name == nodeName && (node.online || node.sleeping)) {
        return node;
      }
    }
    return null;
  }

  Future<({List<SftpUploadFile> files, String? error})> _buildUploadFiles(
    List<ShareToAgentAttachment> attachments,
  ) async {
    final files = <SftpUploadFile>[];
    for (final attachment in attachments) {
      final updated = attachment.updatedBytes;
      if (updated != null) {
        files.add(
          SftpUploadFile(
            source: () => Stream<List<int>>.value(updated),
            name: attachment.fileName,
            size: updated.length,
          ),
        );
        continue;
      }
      final localPath = attachment.localPath;
      if (localPath != null && localPath.isNotEmpty) {
        final file = File(localPath);
        if (!await file.exists()) {
          return (
            files: const <SftpUploadFile>[],
            error: 'Attachment "${attachment.fileName}" is no longer available.',
          );
        }
        final size = await file.length();
        files.add(
          SftpUploadFile.local(
            localPath: localPath,
            name: attachment.fileName,
            size: size,
          ),
        );
        continue;
      }
      final thumb = attachment.thumbnailBytes;
      if (thumb != null && thumb.isNotEmpty) {
        files.add(
          SftpUploadFile(
            source: () => Stream<List<int>>.value(thumb),
            name: attachment.fileName,
            size: thumb.length,
          ),
        );
        continue;
      }
      return (
        files: const <SftpUploadFile>[],
        error: 'Attachment "${attachment.fileName}" has no readable data.',
      );
    }
    return (files: files, error: null);
  }

  void _ensureSessionConnecting(TerminalSessionController session) {
    if (session.shouldConnect) {
      unawaited(session.connect());
    } else if ((!session.isConnected || !session.isSessionAlive) &&
        !session.isReconnecting &&
        session.status != TerminalConnectionStatus.connecting) {
      unawaited(session.handleAppResumed());
    }
  }

  Future<String?> _waitForCtrlReady(
    TerminalSessionController session,
    String nodeName,
  ) async {
    bool isReady() =>
        session.isConnected && session.isSessionAlive && session.hasCtrl;

    if (isReady()) {
      return null;
    }
    final completer = Completer<String?>();
    void onChanged() {
      if (completer.isCompleted) {
        return;
      }
      if (isReady()) {
        completer.complete(null);
        return;
      }
      if ((session.status == TerminalConnectionStatus.failed ||
              session.status == TerminalConnectionStatus.disconnected) &&
          !session.isReconnecting) {
        completer.complete('Could not connect to $nodeName.');
      }
    }

    session.addListener(onChanged);
    final timer = Timer(_ctrlReadyTimeout, () {
      if (!completer.isCompleted) {
        completer.complete(
          'Timed out waiting for $nodeName to become ready.',
        );
      }
    });
    void cancelWait() {
      timer.cancel();
      if (!completer.isCompleted) {
        completer.complete('Share cancelled.');
      }
    }

    _activeWaitCancels.add(cancelWait);
    try {
      onChanged();
      return await completer.future;
    } finally {
      _activeWaitCancels.remove(cancelWait);
      timer.cancel();
      session.removeListener(onChanged);
    }
  }

  static Future<TerminalImageMarkupResult?> _defaultAnnotateImage({
    required BuildContext context,
    required Uint8List imageBytes,
    required AppPalette palette,
  }) {
    return showTerminalImageMarkupPage(
      context: context,
      imageBytes: imageBytes,
      palette: palette,
    );
  }

  static String _ensurePngExtension(String name) {
    final lower = name.toLowerCase();
    if (lower.endsWith('.png')) {
      return name;
    }
    final dot = name.lastIndexOf('.');
    if (dot > 0) {
      return '${name.substring(0, dot)}.png';
    }
    return '$name.png';
  }

  void dispose() {
    _disposed = true;
    _detachNodeListeners();
    _queue.clear();
    for (final cancel in List<VoidCallback>.of(_activeWaitCancels)) {
      cancel();
    }
    _activeWaitCancels.clear();
    final sub = _subscription;
    _subscription = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
  }
}

class _ForwardingListenable implements Listenable {
  final Set<VoidCallback> _listeners = <VoidCallback>{};

  @override
  void addListener(VoidCallback listener) {
    _listeners.add(listener);
  }

  @override
  void removeListener(VoidCallback listener) {
    _listeners.remove(listener);
  }

  void notify() {
    if (_listeners.isEmpty) {
      return;
    }
    for (final listener in List<VoidCallback>.of(_listeners)) {
      if (_listeners.contains(listener)) {
        listener();
      }
    }
  }
}

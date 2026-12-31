import 'dart:async';
import 'dart:typed_data';

import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/terminal/domain/node_status.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_page.dart'
    show TerminalSendCommentsPrompt;
import 'package:tunn_app/features/terminal/presentation/terminal_prompt_delivery.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_workspace_controller.dart';
import 'package:vt/vt.dart' show VtKey;

/// Result of preparing a floating-browser launch or restore target.
typedef FloatingBrowserLaunchTarget = ({
  String? floatNodeId,
  bool expandFromFloat,
});

/// Single coordinator bridging live floating [BrowserTab]s in
/// [BrowserTabState] and docked [TerminalFloatingItem] cards in
/// [TerminalFloatingController].
///
/// [BrowserTab] is the single source of truth for floated browser metadata
/// (`url`, `title`, `commentModeEnabled`, `comments`): any mutation or closure
/// on a live floated tab is canonically projected onto its docked
/// [TerminalFloatingItem] in-place, while dock eviction closes the underlying
/// floating tab.
class FloatingBrowserCoordinator {
  FloatingBrowserCoordinator({
    required this._browserWorkspace,
    required this._workspaceController,
    required this._sftpRepository,
    required this._isMounted,
    required this._showToast,
    this._clock = DateTime.now,
  }) {
    _attach();
  }

  BrowserWorkspaceController _browserWorkspace;
  TerminalWorkspaceController _workspaceController;
  SftpRepository _sftpRepository;
  final bool Function() _isMounted;
  final void Function(String message) _showToast;
  DateTime Function() _clock;

  /// Optional live sender registered by `TerminalPage` while mounted so
  /// comments reuse its compose-enter coordination and draft clearing.
  TerminalSendCommentsPrompt? commentSender;

  bool _sendingComments = false;
  bool _disposed = false;
  Timer? _pendingEnterTimer;
  TerminalSessionController? _pendingEnterSession;
  TerminalUploadController? _activeUploader;

  void _attach() {
    _browserWorkspace.rootTabState.addFloatingTabChangedListener(
      _onFloatingTabChanged,
    );
    _browserWorkspace.rootTabState.addFloatingTabClosedListener(
      _onFloatingTabClosed,
    );
    _workspaceController.floatingWindows.addEvictionListener(
      _onFloatingItemEvicted,
    );
  }

  void _detach() {
    _browserWorkspace.rootTabState.removeFloatingTabChangedListener(
      _onFloatingTabChanged,
    );
    _browserWorkspace.rootTabState.removeFloatingTabClosedListener(
      _onFloatingTabClosed,
    );
    _workspaceController.floatingWindows.removeEvictionListener(
      _onFloatingItemEvicted,
    );
  }

  void update({
    required BrowserWorkspaceController browserWorkspace,
    required TerminalWorkspaceController workspaceController,
    required SftpRepository sftpRepository,
    required DateTime Function() clock,
  }) {
    final rebind =
        !identical(_browserWorkspace, browserWorkspace) ||
        !identical(_workspaceController, workspaceController);
    if (rebind) {
      _detach();
    }
    _browserWorkspace = browserWorkspace;
    _workspaceController = workspaceController;
    _sftpRepository = sftpRepository;
    _clock = clock;
    if (rebind && !_disposed) {
      _attach();
    }
  }

  /// Canonical projection of [tab] into a browser [TerminalFloatingItem].
  TerminalFloatingItem projectFloatingItem(
    BrowserTab tab, {
    required String nodeId,
    Uint8List? cachedImageBytes,
    DateTime? floatedAt,
  }) {
    final tabUrl = tab.url;
    final displayUrl = formatBrowserDisplayUrl(tabUrl);
    final title = tab.title.trim().isNotEmpty
        ? tab.title.trim()
        : (browserHostOf(tabUrl) ?? displayUrl);
    return TerminalFloatingItem(
      id: TerminalFloatingItem.idForBrowser(tab.id),
      nodeId: nodeId,
      path: tabUrl,
      previewUrl: tabUrl,
      browserTabId: tab.id,
      title: title,
      subtitle: displayUrl,
      kind: TerminalFloatingItemKind.browser,
      commentModeEnabled: tab.commentModeEnabled,
      cachedImageBytes: cachedImageBytes,
      comments: tab.comments,
      floatedAt: floatedAt ?? _clock(),
    );
  }

  /// Prepares to open [url] from a terminal link tap.
  ///
  /// Reuses and restores a matching floated browser tab on the active node
  /// (exact URL match first, then same `scheme://host:port` origin), or opens a
  /// new isolated floating tab. Returns `null` when [url] is blank.
  FloatingBrowserLaunchTarget? prepareOpenTerminalUrl(
    String url, {
    bool initialCommentMode = false,
  }) {
    final resolvedUrl = normalizeBrowserUrl(
      url,
      knownNodes: _browserWorkspace.libraryState.knownNodeNames,
    );
    if (resolvedUrl.isEmpty) {
      return null;
    }
    if (initialCommentMode) {
      _browserWorkspace.registerDefaultRewriteOrigin(resolvedUrl);
    }
    final nodeId = _workspaceController.activeSession?.host.id;
    if (nodeId == null) {
      _browserWorkspace.newTab(url: resolvedUrl);
      return (floatNodeId: null, expandFromFloat: false);
    }
    final matched = _findMatchingFloatedBrowserItem(nodeId, resolvedUrl);
    if (matched != null) {
      final rootTabs = _browserWorkspace.rootTabState;
      final matchedTabId = matched.browserTabId;
      final liveTab = (matchedTabId != null && matchedTabId.isNotEmpty)
          ? rootTabs.floatingTabById(matchedTabId)
          : null;
      if (liveTab != null) {
        rootTabs.switchFloatingTab(nodeId, liveTab.id);
        if (liveTab.comments.isEmpty && matched.comments.isNotEmpty) {
          liveTab.setComments(matched.comments);
        }
        if (!_sameBrowserTargetUrl(liveTab.url, resolvedUrl)) {
          unawaited(liveTab.navigate(resolvedUrl));
        }
      } else {
        final replacement = rootTabs.openFloatingTab(
          nodeId: nodeId,
          url: resolvedUrl,
          commentModeEnabled: matched.commentModeEnabled,
          initialComments: matched.comments,
        );
        _migrateStaleFloatingItem(matched, replacement);
      }
      return (floatNodeId: nodeId, expandFromFloat: true);
    }
    _browserWorkspace.rootTabState.openFloatingTab(
      nodeId: nodeId,
      url: resolvedUrl,
      commentModeEnabled: initialCommentMode,
    );
    return (floatNodeId: nodeId, expandFromFloat: false);
  }

  /// Prepares to restore a docked browser [TerminalFloatingItem].
  ///
  /// Activates its live [BrowserTab], or recreates one from `previewUrl` and
  /// migrates the floating item ID in-place when the original tab was closed.
  /// Returns `null` when neither a live tab nor a fallback URL exists.
  FloatingBrowserLaunchTarget? prepareRestoreFloatedItem(
    TerminalFloatingItem item,
  ) {
    final rootTabs = _browserWorkspace.rootTabState;
    final tabId = item.browserTabId;
    final liveTab = (tabId != null && tabId.isNotEmpty)
        ? rootTabs.floatingTabById(tabId)
        : null;
    if (liveTab != null) {
      if (liveTab.comments.isEmpty && item.comments.isNotEmpty) {
        liveTab.setComments(item.comments);
      }
      rootTabs.switchFloatingTab(item.nodeId, liveTab.id);
      return (floatNodeId: item.nodeId, expandFromFloat: true);
    }
    final fallbackUrl = item.previewUrl;
    if (fallbackUrl == null || fallbackUrl.isEmpty) {
      return null;
    }
    final replacement = rootTabs.openFloatingTab(
      nodeId: item.nodeId,
      url: fallbackUrl,
      commentModeEnabled: item.commentModeEnabled,
      initialComments: item.comments,
    );
    _migrateStaleFloatingItem(item, replacement);
    return (floatNodeId: item.nodeId, expandFromFloat: true);
  }

  /// Captures an optional viewport snapshot of [pageWorkspace]'s active tab and
  /// floats it into [nodeId]'s dock, preserving any existing thumbnail when
  /// snapshot capture returns null. Returns `true` when the item was floated.
  Future<bool> floatActiveTab({
    required String nodeId,
    required BrowserWorkspaceController pageWorkspace,
    required bool Function() canStillFloat,
  }) async {
    final activeTab = pageWorkspace.activeTab;
    if (activeTab == null || activeTab.url.isEmpty) {
      return false;
    }
    Uint8List? snapshot;
    try {
      snapshot = await activeTab.takeSnapshot();
    } catch (_) {
      snapshot = null;
    }
    if (!canStillFloat() || _browserWorkspace.isDisposed) {
      return false;
    }
    final latestTab = pageWorkspace.activeTab ?? activeTab;
    if (latestTab.url.isEmpty) {
      return false;
    }
    final nextId = TerminalFloatingItem.idForBrowser(latestTab.id);
    final existing = _workspaceController.floatingWindows.findItem(
      nodeId,
      nextId,
    );
    final floatingItem = projectFloatingItem(
      latestTab,
      nodeId: nodeId,
      cachedImageBytes: snapshot ?? existing?.cachedImageBytes,
      floatedAt: _clock(),
    );
    _workspaceController.floatingWindows.floatItem(floatingItem);
    return true;
  }

  /// Closes every unfloated floating tab on [nodeId], preserving only tabs
  /// still docked in `floatingWindows`.
  Future<void> cleanupUnfloatedTabs(String nodeId) async {
    if (_browserWorkspace.isDisposed) {
      return;
    }
    final keepTabIds = _workspaceController.floatingWindows
        .floatedBrowserTabIds();
    await _browserWorkspace.rootTabState.closeUnfloatedTabsForNode(
      nodeId,
      keepTabIds: keepTabIds,
    );
  }

  /// Uploads any annotated screenshot comments over SFTP, formats the prompt,
  /// clears [tab]'s queued comments, floats back to the terminal, and delivers
  /// the prompt to [nodeId]'s terminal session.
  Future<bool> sendComments({
    required String nodeId,
    required BrowserTab tab,
    required List<TerminalInlineComment> comments,
    String? summary,
    required Future<void> Function() floatToTerminal,
  }) async {
    if (_disposed ||
        _sendingComments ||
        comments.isEmpty ||
        _browserWorkspace.isDisposed ||
        tab.isDisposed ||
        !_isMounted() ||
        _browserWorkspace.rootTabState.floatingTabById(tab.id) != tab) {
      return false;
    }
    final session = _terminalSessionForNode(nodeId);
    if (session == null) {
      return false;
    }
    _sendingComments = true;
    try {
      final uploadedPaths = await _uploadCommentScreenshots(session, comments);
      if (uploadedPaths == null ||
          _disposed ||
          _browserWorkspace.isDisposed ||
          tab.isDisposed ||
          !_isMounted() ||
          _browserWorkspace.rootTabState.floatingTabById(tab.id) != tab ||
          !_workspaceController.sessions.contains(session)) {
        return false;
      }
      final prompt = formatWebPageCommentsPrompt(
        url: tab.url,
        comments: comments,
        uploadedScreenshotPaths: uploadedPaths,
        summary: summary,
      );
      tab.setComments(const <TerminalInlineComment>[]);
      await floatToTerminal();
      if (_disposed ||
          !_isMounted() ||
          !_workspaceController.sessions.contains(session)) {
        return false;
      }
      _deliverCommentsToTerminal(session, prompt, comments.length);
      return true;
    } finally {
      _sendingComments = false;
    }
  }

  Future<Map<String, String>?> _uploadCommentScreenshots(
    TerminalSessionController session,
    List<TerminalInlineComment> comments,
  ) async {
    if (_disposed) {
      return null;
    }
    final screenshotComments = comments
        .where(
          (item) =>
              item.screenshotBytes != null && item.screenshotBytes!.isNotEmpty,
        )
        .toList();
    if (screenshotComments.isEmpty) {
      return const <String, String>{};
    }
    final uploadFiles = <SftpUploadFile>[
      for (final item in screenshotComments)
        SftpUploadFile(
          source: () => Stream<List<int>>.value(item.screenshotBytes!),
          name: _screenshotFileName(),
          size: item.screenshotBytes!.length,
        ),
    ];
    final uploader = TerminalUploadController(
      host: session.host,
      repository: _sftpRepository,
      openSftp: session.openSftp,
    );
    _activeUploader = uploader;
    final uploadedPaths = <String, String>{};
    try {
      uploader.prepare(uploadFiles);
      await uploader.uploadAll();
      if (_disposed || uploader.phase == TerminalUploadPhase.cancelled) {
        return null;
      }
      final isWindows = isWindowsPlatform(session.host.platform);
      for (var i = 0; i < screenshotComments.length; i++) {
        final uploaded = uploader.items[i];
        final remotePath = uploaded.remotePath;
        if (uploaded.done && remotePath != null && remotePath.isNotEmpty) {
          uploadedPaths[screenshotComments[i].id] =
              formatRemotePathForAgentPrompt(remotePath, isWindows: isWindows);
        }
      }
      if (uploader.phase == TerminalUploadPhase.failed ||
          uploadedPaths.length != screenshotComments.length) {
        if (!_disposed && _isMounted()) {
          _showToast(
            uploader.error ?? 'Failed to upload annotated screenshot',
          );
        }
        return null;
      }
      return uploadedPaths;
    } finally {
      if (identical(_activeUploader, uploader)) {
        _activeUploader = null;
      }
      uploader.dispose();
    }
  }

  void _cancelPendingEnter() {
    _pendingEnterTimer?.cancel();
    _pendingEnterTimer = null;
    _pendingEnterSession = null;
  }

  void _flushPendingEnterIfMatching(TerminalSessionController session) {
    final wasActive = _pendingEnterTimer?.isActive ?? false;
    final priorSession = _pendingEnterSession;
    _cancelPendingEnter();
    if (!wasActive) {
      return;
    }
    if (!_disposed &&
        _isMounted() &&
        identical(priorSession, session) &&
        _workspaceController.sessions.contains(session) &&
        session.isConnected) {
      session.sendKey(VtKey.enter);
    }
  }

  void _deliverCommentsToTerminal(
    TerminalSessionController session,
    String prompt,
    int commentCount,
  ) {
    final sender = commentSender;
    if (sender != null && sender(session, prompt, commentCount)) {
      return;
    }
    _flushPendingEnterIfMatching(session);
    _pendingEnterSession = session;
    _pendingEnterTimer = sendTerminalLineWithDelayedEnter(
      session,
      prompt,
      shouldSubmitEnter: () =>
          !_disposed &&
          _isMounted() &&
          _workspaceController.sessions.contains(session),
      onEnterTimerFired: () {
        _pendingEnterTimer = null;
        _pendingEnterSession = null;
      },
    );
    if (!_disposed && _isMounted()) {
      _showToast(
        'Sent $commentCount comment${commentCount == 1 ? '' : 's'} to agent',
      );
    }
  }

  void _migrateStaleFloatingItem(
    TerminalFloatingItem staleItem,
    BrowserTab replacement,
  ) {
    if (replacement.url.isEmpty) {
      return;
    }
    final existing = _workspaceController.floatingWindows.findItem(
      staleItem.nodeId,
      staleItem.id,
    );
    if (existing == null) {
      return;
    }
    final migrated = projectFloatingItem(
      replacement,
      nodeId: staleItem.nodeId,
      cachedImageBytes: existing.cachedImageBytes,
      floatedAt: existing.floatedAt,
    );
    _workspaceController.floatingWindows.updateItemInPlace(
      staleItem.nodeId,
      staleItem.id,
      migrated,
      notifyEviction: false,
    );
  }

  void _onFloatingTabChanged(String nodeId, BrowserTab tab) {
    if (_disposed || tab.url.isEmpty) {
      return;
    }
    final itemId = TerminalFloatingItem.idForBrowser(tab.id);
    final existing = _workspaceController.floatingWindows.findItem(
      nodeId,
      itemId,
    );
    if (existing == null) {
      return;
    }
    final updated = projectFloatingItem(
      tab,
      nodeId: nodeId,
      cachedImageBytes: existing.cachedImageBytes,
      floatedAt: existing.floatedAt,
    );
    if (updated != existing) {
      _workspaceController.floatingWindows.updateItemInPlace(
        nodeId,
        itemId,
        updated,
        notifyEviction: false,
      );
    }
  }

  void _onFloatingTabClosed(String nodeId, String tabId) {
    if (_disposed) {
      return;
    }
    _workspaceController.floatingWindows.removeItem(
      nodeId,
      TerminalFloatingItem.idForBrowser(tabId),
      notifyEviction: false,
    );
  }

  void _onFloatingItemEvicted(TerminalFloatingItem item) {
    if (_disposed) {
      return;
    }
    final tabId = item.browserTabId;
    if (!item.isBrowser || tabId == null || tabId.isEmpty) {
      return;
    }
    unawaited(_browserWorkspace.rootTabState.closeFloatingTab(tabId));
  }

  TerminalFloatingItem? _findMatchingFloatedBrowserItem(
    String nodeId,
    String resolvedUrl,
  ) {
    final items = _workspaceController.floatingWindows.itemsForNode(nodeId);
    final rootTabs = _browserWorkspace.rootTabState;
    TerminalFloatingItem? originMatch;
    for (final item in items) {
      if (!item.isBrowser) continue;
      final tabId = item.browserTabId;
      final liveTab = (tabId != null && tabId.isNotEmpty)
          ? rootTabs.floatingTabById(tabId)
          : null;
      final candidateUrl = (liveTab != null && liveTab.url.isNotEmpty)
          ? liveTab.url
          : (item.previewUrl ?? item.path);
      if (candidateUrl.isEmpty) continue;
      if (_sameBrowserTargetUrl(candidateUrl, resolvedUrl)) {
        return item;
      }
      if (originMatch == null && _sameBrowserOrigin(candidateUrl, resolvedUrl)) {
        originMatch = item;
      }
    }
    return originMatch;
  }

  TerminalSessionController? _terminalSessionForNode(String nodeId) {
    final active = _workspaceController.activeSession;
    if (active != null && active.host.id == nodeId) {
      return active;
    }
    for (final session in _workspaceController.sessions) {
      if (session.host.id == nodeId) {
        return session;
      }
    }
    return active;
  }

  String _screenshotFileName() {
    final now = _clock();
    String two(int value) => value.toString().padLeft(2, '0');
    final stamp =
        '${now.year}${two(now.month)}${two(now.day)}-'
        '${two(now.hour)}${two(now.minute)}${two(now.second)}';
    return 'screenshot-$stamp.png';
  }

  static bool _sameBrowserOrigin(String a, String b) {
    final ua = Uri.tryParse(a);
    final ub = Uri.tryParse(b);
    if (ua == null || ub == null || ua.host.isEmpty || ub.host.isEmpty) {
      return false;
    }
    return ua.scheme.toLowerCase() == ub.scheme.toLowerCase() &&
        ua.host.toLowerCase() == ub.host.toLowerCase() &&
        ua.port == ub.port;
  }

  static bool _sameBrowserTargetUrl(String a, String b) {
    final ua = Uri.tryParse(a);
    final ub = Uri.tryParse(b);
    if (ua == null || ub == null) {
      return a.trim() == b.trim();
    }
    final pathA = ua.path.isEmpty ? '/' : ua.path;
    final pathB = ub.path.isEmpty ? '/' : ub.path;
    return _sameBrowserOrigin(a, b) &&
        pathA == pathB &&
        ua.query == ub.query &&
        ua.fragment == ub.fragment;
  }

  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    _cancelPendingEnter();
    final uploader = _activeUploader;
    _activeUploader = null;
    if (uploader != null) {
      unawaited(uploader.cancel());
    }
    commentSender = null;
    _detach();
  }
}

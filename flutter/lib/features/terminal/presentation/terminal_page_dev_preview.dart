part of 'terminal_page.dart';

extension _TerminalPageDevPreview on _TerminalPageState {
  bool _isBridgeFloated(
    TerminalDevPreviewWebViewBridge bridge,
    String? nodeId,
  ) {
    if (nodeId == null) {
      return false;
    }
    final items = widget.workspace.floatingWindows.itemsForNode(nodeId);
    final tabId = bridge.tabId;
    if (tabId != null) {
      return items.any(
        (item) => item.isDevPreview && item.browserTabId == tabId,
      );
    }
    final itemId = _devPreviewFloatingItemId;
    return itemId != null && items.any((item) => item.id == itemId);
  }

  TerminalFloatingItem? _activeFloatedPreview(String nodeId) {
    final items = widget.workspace.floatingWindows.itemsForNode(nodeId);
    final tabId = _devPreviewBridge?.tabId;
    if (tabId != null) {
      for (final item in items) {
        if (item.isDevPreview && item.browserTabId == tabId) {
          return item;
        }
      }
    }
    final itemId = _devPreviewFloatingItemId;
    if (itemId != null) {
      for (final item in items) {
        if (item.isDevPreview && item.id == itemId) {
          return item;
        }
      }
    }
    return null;
  }

  List<TerminalDevPreviewComment> _previewCommentsFromFloating(
    List<TerminalInlineComment> comments,
  ) {
    return comments
        .map(
          (comment) => TerminalDevPreviewComment(
            id: comment.id,
            selectedText: comment.targetLabel,
            selector: comment.anchor,
            comment: comment.comment,
            targetKind: switch (comment.kind) {
              TerminalInlineCommentKind.text =>
                TerminalDevPreviewCommentTargetKind.text,
              TerminalInlineCommentKind.element =>
                TerminalDevPreviewCommentTargetKind.element,
              TerminalInlineCommentKind.screenshot =>
                TerminalDevPreviewCommentTargetKind.screenshot,
              TerminalInlineCommentKind.line ||
              TerminalInlineCommentKind.hunk ||
              TerminalInlineCommentKind.quote =>
                TerminalDevPreviewCommentTargetKind.text,
            },
          ),
        )
        .toList(growable: false);
  }

  void _releaseDevPreviewBridge({bool forceClose = false}) {
    final bridge = _devPreviewBridge;
    _devPreviewBridge = null;
    if (bridge == null) {
      return;
    }
    if (!forceClose && _isBridgeFloated(bridge, _devPreviewNodeId)) {
      unawaited(bridge.dispose());
    } else {
      unawaited(bridge.close());
    }
  }

  void _openDevPreview(
    String resolvedUrl, {
    String? floatingItemId,
    String? browserTabId,
    bool forceReload = false,
    bool expandFromFloat = false,
  }) {
    final activeSession = widget.workspace.activeSession;
    final factory = widget.deps.devPreviewBridgeFactory;
    if (activeSession == null || factory == null || _devPreviewRouteOpen) {
      return;
    }
    final parsed = TerminalDevPreviewSession.fromUrl(
      resolvedUrl,
      fallbackNodeName: activeSession.host.name,
    );
    if (parsed == null) {
      widget.deps.onOpenBrowserUrl?.call(resolvedUrl);
      return;
    }
    final nodeId = activeSession.host.id;
    final fallbackName = activeSession.host.name;
    final existingFloating = floatingItemId != null
        ? widget.workspace.floatingWindows.findItem(nodeId, floatingItemId)
        : widget.workspace.floatingWindows.findItem(
            nodeId,
            TerminalFloatingItem.idForDevPreview(parsed.hostLabel),
          );
    final targetTabId = browserTabId ?? existingFloating?.browserTabId;
    final wasDead =
        forceReload ||
        (targetTabId != null &&
            targetTabId.isNotEmpty &&
            (widget.deps.devPreviewViewPool?.takeViewDead(targetTabId) ?? false));
    final liveUrl =
        existingFloating?.previewUrl != null &&
            existingFloating!.previewUrl!.isNotEmpty
        ? existingFloating.previewUrl!
        : resolvedUrl;
    final matchesCurrent =
        !wasDead &&
        _devPreviewNodeId == nodeId &&
        _devPreviewBridge != null &&
        _devPreviewSessionNotifier != null &&
        (targetTabId != null
            ? _devPreviewBridge!.tabId == targetTabId
            : (_devPreviewFloatingItemId == null &&
                  _devPreviewSession?.url == parsed.url));
    final rewriteHost =
        widget.deps.devPreviewHost?.resolvePreviewRewriteHost?.call(parsed.url) ??
        parsed.rewriteHostToLocalhost;
    if (matchesCurrent) {
      _devPreviewSessionNotifier!.value = _devPreviewSession!.copyWith(
        nodeName: parsed.nodeName,
        port: parsed.port,
        path: parsed.path,
        scheme: parsed.scheme,
        rewriteHostToLocalhost: rewriteHost,
      );
      unawaited(_pushDevPreviewRoute(expandFromFloat: expandFromFloat));
      return;
    }
    _releaseDevPreviewBridge();
    _devPreviewSessionNotifier?.dispose();
    final bridge = factory(
      initialUrl: wasDead ? liveUrl : resolvedUrl,
      onUrlChanged: (nextUrl) =>
          _handleDevPreviewUrlChanged(nodeId, fallbackName, nextUrl),
      tabId: targetTabId,
    );
    final baseSession = parsed.copyWith(rewriteHostToLocalhost: rewriteHost);
    final initialSession = existingFloating == null
        ? baseSession
        : baseSession.copyWith(
            hmrConnected: existingFloating.hmrConnected,
            comments: _previewCommentsFromFloating(existingFloating.comments),
          );
    _devPreviewNodeId = nodeId;
    _devPreviewFloatingItemId = existingFloating?.id;
    _devPreviewSessionNotifier = ValueNotifier<TerminalDevPreviewSession>(
      initialSession,
    );
    _devPreviewBridge = bridge;
    unawaited(_pushDevPreviewRoute(expandFromFloat: expandFromFloat));
  }

  Future<void> _pushDevPreviewRoute({bool expandFromFloat = false}) async {
    final notifier = _devPreviewSessionNotifier;
    if (notifier == null || _devPreviewRouteOpen || !mounted) {
      return;
    }
    _devPreviewRouteOpen = true;
    final tabId = _devPreviewBridge?.tabId;
    if (tabId != null && tabId.isNotEmpty) {
      widget.deps.devPreviewViewPool?.markVisible(tabId);
    }
    final host = widget.deps.devPreviewHost;
    final previewHost = DevPreviewHost.callbacks(
      onBookmarkPreview: host?.onBookmarkPreview,
      isPreviewBookmarked: host?.isPreviewBookmarked,
      previewBookmarkListenable: host?.previewBookmarkListenable,
      resolvePreviewRewriteHost: host?.resolvePreviewRewriteHost,
      onPreviewRewriteHostChanged: (url, enabled) {
        final current = _devPreviewSession;
        if (current == null || _devPreviewSessionNotifier == null) {
          return;
        }
        host?.onPreviewRewriteHostChanged?.call(current.url, enabled);
        _devPreviewSessionNotifier!.value = current.copyWith(
          rewriteHostToLocalhost: enabled,
        );
      },
    );
    final minimized = await showTerminalDevPreview(
      context: context,
      sessionListenable: notifier,
      palette: widget.themeController.palette,
      brightness: Theme.of(context).brightness,
      bridge: _devPreviewBridge,
      devPreviewHost: previewHost,
      onFloat: () => unawaited(_minimizeDevPreview()),
      onCaptureScreenshot: _captureDevPreviewScreenshot,
      onSendComments: _sendDevPreviewComments,
      onCommentsChanged: _handleDevPreviewCommentsChanged,
      onNavigateUrl: (nextUrl) {
        final nodeId = _devPreviewNodeId;
        final fallbackName =
            widget.workspace.activeSession?.host.name ??
            _devPreviewSession?.nodeName ??
            '';
        if (nodeId != null) {
          _handleDevPreviewUrlChanged(nodeId, fallbackName, nextUrl);
        }
      },
      onRouteCreated: (route) => _devPreviewRoute = route,
      floatTargetAlignment: _floatingTargetAlignment,
      expandFromFloat: expandFromFloat,
    );
    _devPreviewRoute = null;
    _devPreviewRouteOpen = false;
    if (!mounted) {
      if (tabId != null && tabId.isNotEmpty) {
        unawaited(widget.deps.devPreviewViewPool?.markHidden(tabId));
      }
      return;
    }
    final switchedAway =
        _devPreviewNodeId != null &&
        widget.workspace.activeSession?.host.id != _devPreviewNodeId;
    if (minimized || switchedAway) {
      if (tabId != null && tabId.isNotEmpty) {
        unawaited(widget.deps.devPreviewViewPool?.markHidden(tabId));
      }
      _focusTerminalIfDirect();
    } else {
      final nodeId = _devPreviewNodeId;
      final floatedPreview = nodeId == null
          ? null
          : _activeFloatedPreview(nodeId);
      if (floatedPreview != null) {
        final latest = _devPreviewSession;
        if (latest != null) {
          final nextId = TerminalFloatingItem.idForDevPreview(latest.hostLabel);
          final nextTitle = ':${latest.port} · ${latest.nodeName}';
          final nextComments = latest.comments
              .map((c) => c.toInlineComment())
              .toList(growable: false);
          final nextTabId =
              _devPreviewBridge?.tabId ?? floatedPreview.browserTabId;
          final commentsChanged = !_inlineCommentsEqual(
            floatedPreview.comments,
            nextComments,
          );
          if (floatedPreview.id != nextId ||
              floatedPreview.previewUrl != latest.url ||
              floatedPreview.browserTabId != nextTabId ||
              floatedPreview.title != nextTitle ||
              floatedPreview.subtitle != latest.url ||
              floatedPreview.hmrConnected != latest.hmrConnected ||
              commentsChanged) {
            if (floatedPreview.id != nextId) {
              widget.workspace.floatingWindows.removeItem(
                nodeId!,
                floatedPreview.id,
                notifyEviction: false,
              );
            }
            widget.workspace.floatingWindows.floatItem(
              floatedPreview.copyWith(
                id: nextId,
                path: latest.url,
                title: nextTitle,
                subtitle: latest.url,
                previewUrl: latest.url,
                browserTabId: nextTabId,
                hmrConnected: latest.hmrConnected,
                comments: nextComments,
              ),
            );
            _devPreviewFloatingItemId = nextId;
          }
        }
        if (tabId != null && tabId.isNotEmpty) {
          unawaited(widget.deps.devPreviewViewPool?.markHidden(tabId));
        }
        widget.workspace.floatingWindows.setTucked(true);
        _focusTerminalIfDirect();
      } else {
        _closeDevPreview(removeFloatingItem: false);
      }
    }
  }

  void _handleDevPreviewUrlChanged(
    String nodeId,
    String fallbackNodeName,
    String nextUrl,
  ) {
    final notifier = _devPreviewSessionNotifier;
    if (!mounted || _devPreviewNodeId != nodeId || notifier == null) {
      return;
    }
    final updated = TerminalDevPreviewSession.fromUrl(
      nextUrl,
      fallbackNodeName: fallbackNodeName,
    );
    if (updated == null) {
      return;
    }
    final rewriteHost =
        widget.deps.devPreviewHost?.resolvePreviewRewriteHost?.call(updated.url) ??
        updated.rewriteHostToLocalhost;
    notifier.value = notifier.value.copyWith(
      nodeName: updated.nodeName,
      port: updated.port,
      path: updated.path,
      scheme: updated.scheme,
      rewriteHostToLocalhost: rewriteHost,
    );
  }

  bool _inlineCommentsEqual(
    List<TerminalInlineComment> a,
    List<TerminalInlineComment> b,
  ) {
    if (a.length != b.length) {
      return false;
    }
    for (var i = 0; i < a.length; i++) {
      if (a[i].id != b[i].id || a[i].comment != b[i].comment) {
        return false;
      }
    }
    return true;
  }

  void _syncFloatingItemComments(
    String nodeId,
    String itemId,
    List<TerminalInlineComment> comments,
  ) {
    final existing = widget.workspace.floatingWindows.findItem(nodeId, itemId);
    if (existing == null) {
      return;
    }
    widget.workspace.floatingWindows.floatItem(
      existing.copyWith(
        comments: List<TerminalInlineComment>.unmodifiable(comments),
      ),
    );
  }

  void _handleDevPreviewCommentsChanged(
    List<TerminalDevPreviewComment> comments,
  ) {
    final notifier = _devPreviewSessionNotifier;
    if (notifier == null) {
      return;
    }
    final nextComments = List<TerminalDevPreviewComment>.unmodifiable(comments);
    notifier.value = notifier.value.copyWith(comments: nextComments);
    final nodeId = _devPreviewNodeId;
    if (nodeId != null) {
      final floatedPreview = _activeFloatedPreview(nodeId);
      if (floatedPreview != null) {
        widget.workspace.floatingWindows.floatItem(
          floatedPreview.copyWith(
            comments: nextComments
                .map((c) => c.toInlineComment())
                .toList(growable: false),
          ),
        );
      }
    }
  }

  Future<void> _minimizeDevPreview() async {
    if (_minimizingDevPreview) {
      return;
    }
    final session = _devPreviewSession;
    final nodeId = _devPreviewNodeId;
    if (session == null || nodeId == null) {
      return;
    }
    _minimizingDevPreview = true;
    try {
      Uint8List? snapshot;
      try {
        snapshot = await _devPreviewBridge?.takeSnapshot();
      } catch (_) {
        snapshot = null;
      }
      if (!mounted ||
          _devPreviewSession == null ||
          _devPreviewNodeId != nodeId) {
        return;
      }
      final latest = _devPreviewSession!;
      final nextId = TerminalFloatingItem.idForDevPreview(latest.hostLabel);
      final previousFloatingId = _devPreviewFloatingItemId;
      if (previousFloatingId != null && previousFloatingId != nextId) {
        widget.workspace.floatingWindows.removeItem(
          nodeId,
          previousFloatingId,
          notifyEviction: false,
        );
      }
      widget.workspace.floatingWindows.floatItem(
        TerminalFloatingItem(
          id: nextId,
          nodeId: nodeId,
          path: latest.url,
          title: ':${latest.port} · ${latest.nodeName}',
          subtitle: latest.url,
          floatedAt: DateTime.now(),
          kind: TerminalFloatingItemKind.devPreview,
          previewUrl: latest.url,
          browserTabId: _devPreviewBridge?.tabId,
          hmrConnected: latest.hmrConnected,
          cachedImageBytes: snapshot,
          comments: latest.comments
              .map((comment) => comment.toInlineComment())
              .toList(growable: false),
        ),
      );
      _devPreviewFloatingItemId = nextId;
      final route = _devPreviewRoute;
      if (_devPreviewRouteOpen && route != null && route.isCurrent && mounted) {
        if (route is TerminalFloatablePageRoute<bool>) {
          route.markPopAsFloat();
        }
        Navigator.of(context).pop(true);
      } else {
        _focusTerminalIfDirect();
      }
    } finally {
      _minimizingDevPreview = false;
    }
  }

  void _closeDevPreview({bool removeFloatingItem = true}) {
    final nodeId = _devPreviewNodeId;
    if (removeFloatingItem && nodeId != null) {
      final floated = _activeFloatedPreview(nodeId);
      if (floated != null) {
        widget.workspace.floatingWindows.removeItem(
          nodeId,
          floated.id,
          notifyEviction: false,
        );
      }
    }
    _releaseDevPreviewBridge(forceClose: true);
    _devPreviewSessionNotifier?.dispose();
    _devPreviewNodeId = null;
    _devPreviewFloatingItemId = null;
    _devPreviewSessionNotifier = null;
    if (mounted) {
      _focusTerminalIfDirect();
    }
  }

  Future<TerminalDevPreviewComment?> _captureDevPreviewScreenshot() async {
    final session = _devPreviewSession;
    if (session == null || !mounted) {
      return null;
    }
    Uint8List? rawBytes;
    try {
      rawBytes = await _devPreviewBridge?.takeSnapshot();
    } catch (_) {
      rawBytes = null;
    }
    rawBytes ??= await (widget.deps.captureScreenshotOverride != null
        ? widget.deps.captureScreenshotOverride!()
        : _captureBoundaryPng());
    if (!mounted) {
      return null;
    }
    if (rawBytes == null || rawBytes.isEmpty) {
      showTunnToast(context, 'Could not capture preview screenshot');
      return null;
    }
    final result = await showTerminalImageMarkupPage(
      context: context,
      imageBytes: rawBytes,
      palette: widget.themeController.palette,
      confirmLabel: 'Add to comments',
    );
    final pngBytes = result?.pngBytes;
    if (!mounted || pngBytes == null || pngBytes.isEmpty) {
      return null;
    }
    return TerminalDevPreviewComment(
      id: 'shot-${DateTime.now().microsecondsSinceEpoch}',
      targetKind: TerminalDevPreviewCommentTargetKind.screenshot,
      selectedText: 'Annotated screenshot',
      selector: session.path,
      comment: 'Annotated viewport screenshot',
      screenshotBytes: pngBytes,
    );
  }

  Future<bool> _sendDevPreviewComments(
    List<TerminalDevPreviewComment> comments, {
    String? summary,
  }) async {
    if (_sendingDevPreviewComments) {
      return false;
    }
    final session = _devPreviewSession;
    final activeSession = widget.workspace.activeSession;
    if (session == null || activeSession == null || comments.isEmpty) {
      return false;
    }
    _sendingDevPreviewComments = true;
    try {
      final screenshotComments = comments
          .where(
            (item) =>
                item.screenshotBytes != null &&
                item.screenshotBytes!.isNotEmpty,
          )
          .toList();
      final uploadedPaths = <String, String>{};
      if (screenshotComments.isNotEmpty) {
        final uploadFiles = <SftpUploadFile>[
          for (final item in screenshotComments)
            SftpUploadFile(
              source: () => Stream<List<int>>.value(item.screenshotBytes!),
              name: _screenshotFileName(),
              size: item.screenshotBytes!.length,
            ),
        ];
        final uploader = TerminalUploadController(
          host: activeSession.host,
          repository: widget.sftpRepository,
          openSftp: activeSession.openSftp,
        );
        try {
          uploader.prepare(uploadFiles);
          await uploader.uploadAll();
          for (var i = 0; i < screenshotComments.length; i++) {
            final uploaded = uploader.items[i];
            final remotePath = uploaded.remotePath;
            if (uploaded.done && remotePath != null && remotePath.isNotEmpty) {
              uploadedPaths[screenshotComments[i].id] = remotePath;
            }
          }
          if (uploader.phase == TerminalUploadPhase.failed ||
              uploadedPaths.length != screenshotComments.length) {
            if (mounted) {
              showTunnToast(
                context,
                uploader.error ?? 'Failed to upload annotated screenshot',
              );
            }
            return false;
          }
        } finally {
          uploader.dispose();
        }
      }
      if (!mounted) {
        return false;
      }
      final prompt = session
          .copyWith(comments: comments)
          .formatAgentCommentsPrompt(
            uploadedScreenshotPaths: uploadedPaths,
            summary: summary,
          );
      _handleDevPreviewCommentsChanged(const <TerminalDevPreviewComment>[]);
      await _minimizeDevPreview();
      if (!mounted) {
        return false;
      }
      _handleComposeSend(activeSession, prompt);
      showTunnToast(
        context,
        'Sent ${comments.length} comment${comments.length == 1 ? '' : 's'} to agent',
      );
      return true;
    } finally {
      _sendingDevPreviewComments = false;
    }
  }
}

part of 'browser_page.dart';

extension _BrowserPageActions on _BrowserPageState {
  Future<void> _launchNode(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: widget.quickPorts,
    );
    if (!mounted || widget.workspace.isDisposed || port == null) {
      return;
    }
    await widget.workspace.openUrl('${node.name}.tunn:$port');
  }

  Future<void> _openNodePicker() async {
    final node = await showModalBottomSheet<RoomNode>(
      context: context,
      showDragHandle: true,
      builder: (context) => BrowserNodesSheet(nodes: _onlineNodes),
    );
    if (!mounted || node == null) {
      return;
    }
    await _launchNode(node);
  }

  Future<void> _openTabSwitcher() async {
    await showModalBottomSheet<void>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => TabSwitcherSheet(
        workspace: widget.workspace,
      ),
    );
  }

  /// Opens the shared Network sheet and updates the workspace exit state.
  Future<void> _openExitPicker() => showWorkspaceNetworkSheet(
    context,
    workspace: widget.workspace,
  );

  /// Opens the `⋮` page-actions sheet and runs whichever action was picked.
  Future<void> _openPageActions() async {
    final workspace = widget.workspace;
    final tabs = workspace.tabState;
    final pageUrl = tabs.hasPage ? tabs.url : '';
    final showStopAction = resolveBrowserSurfaceState(
      proxyStatus: workspace.status,
      hasTabs: workspace.tabs.isNotEmpty,
      addressEditing: _addressEditing,
      activeTab: workspace.activeTab,
    ).showStopAction;
    final action = await showModalBottomSheet<BrowserPageAction>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => BrowserPageActionsSheet(
        canCopyUrl: tabs.hasPage && tabs.url.isNotEmpty,
        canUsePage: tabs.hasPage,
        showStopAction: showStopAction,
        showBackToWeb:
            widget.onExitToHub != null &&
            _toolbarMode == BrowserToolbarMode.bookmark,
        pageZoom: tabs.pageZoom,
        canZoomIn: tabs.hasPage && tabs.canZoomIn,
        canZoomOut: tabs.hasPage && tabs.canZoomOut,
        standalone: tabs.activeStandalone,
        pageTitle: tabs.hasPage ? tabs.title : '',
        pageUrl: pageUrl,
        showRewriteHost: tabs.hasPage && isTunnHostUrl(pageUrl),
        canRewriteHost: tabs.hasPage && isRewriteHostSupportedUrl(pageUrl),
        rewriteHostEnabled: tabs.activeRewriteHost,
        rewriteHostTarget: rewriteHostLocalhostTarget(pageUrl),
        showFloatToTerminal: widget.onFloatToTerminal != null,
        showCommentMode: _commentsAvailable,
        commentModeEnabled: tabs.activeCommentMode,
        commentCount: workspace.activeTab?.commentCount ?? 0,
      ),
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case BrowserPageAction.reload:
        await _reloadActive();
      case BrowserPageAction.stopLoading:
        await _stopActive();
      case BrowserPageAction.toggleStandalone:
        tabs.setStandalone(!tabs.activeStandalone);
        _syncChrome();
      case BrowserPageAction.exitToHub:
        _exitToHub();
      case BrowserPageAction.floatToTerminal:
        _handleFloatToTerminal();
      case BrowserPageAction.toggleCommentMode:
        _toggleCommentModeForActiveTab();
      case BrowserPageAction.toggleRewriteHost:
        final target = rewriteHostLocalhostTarget(workspace.url);
        final enabled = workspace.toggleRewriteHostForActivePage();
        if (enabled == null) {
          return;
        }
        await tabs.reload();
        if (!mounted) {
          return;
        }
        _showSnackBar(
          enabled
              ? 'Host rewrite on · ${target ?? 'localhost'}'
              : 'Host rewrite off',
        );
      case BrowserPageAction.copyUrl:
        await Clipboard.setData(ClipboardData(text: workspace.url));
        if (!mounted) {
          return;
        }
        _showSnackBar('URL copied');
      case BrowserPageAction.findInPage:
        _openFindBar();
      case BrowserPageAction.zoomIn:
        await tabs.zoomIn();
      case BrowserPageAction.zoomOut:
        await tabs.zoomOut();
      case BrowserPageAction.resetZoom:
        await tabs.resetZoom();
      case BrowserPageAction.clearSiteData:
        await _confirmClearSiteData();
    }
  }

  void _showSnackBar(String message) {
    showTunnToast(context, message);
  }

  Future<void> _confirmClearSiteData() async {
    final confirmed = await showDialog<bool>(
      context: context,
      builder: (context) => AlertDialog(
        title: const Text('Clear site data?'),
        content: const Text(
          'Clear cookies, cache, and site storage for all sites?',
        ),
        actions: [
          TextButton(
            onPressed: () => Navigator.of(context).pop(false),
            child: const Text('Cancel'),
          ),
          FilledButton(
            onPressed: () => Navigator.of(context).pop(true),
            child: const Text('Clear'),
          ),
        ],
      ),
    );
    if (!mounted || confirmed != true) {
      return;
    }
    await widget.workspace.tabState.clearSiteData();
    if (!mounted) {
      return;
    }
    _showSnackBar('Site data cleared');
  }

  /// Reveals the inline find bar over the active page and focuses its field.
  void _openFindBar() {
    final tab = widget.workspace.activeTab;
    if (tab == null) {
      return;
    }
    _findGeneration += 1;
    _updateState(() {
      _findVisible = true;
      _findTab = tab;
      _findResult = BrowserFindResult.none;
      _findController.clear();
    });
    _syncChrome();
    _findFocus.requestFocus();
  }

  /// Runs the find bar's current query, stepping to the next or previous match.
  Future<void> _runFind({bool forward = true}) async {
    final generation = ++_findGeneration;
    final query = _findController.text;
    if (query.isEmpty) {
      await widget.workspace.tabState.clearFindInPage();
      if (!mounted ||
          !_findVisible ||
          generation != _findGeneration ||
          _findTab != widget.workspace.activeTab) {
        return;
      }
      _updateState(() => _findResult = BrowserFindResult.none);
      return;
    }
    final result = await widget.workspace.tabState.findInPage(query, forward: forward);
    if (!mounted ||
        !_findVisible ||
        generation != _findGeneration ||
        _findTab != widget.workspace.activeTab) {
      return;
    }
    _updateState(() => _findResult = result);
  }

  /// Hides the find bar, optionally clearing the highlights on the tab it was
  /// opened for.
  void _hideFindBar({bool clearHighlights = true}) {
    if (!_findVisible) {
      return;
    }
    _findGeneration += 1;
    final tab = _findTab;
    _findTab = null;
    _findResult = BrowserFindResult.none;
    _findController.clear();
    if (mounted) {
      _updateState(() => _findVisible = false);
    } else {
      _findVisible = false;
    }
    if (clearHighlights && tab != null) {
      unawaited(tab.clearFindInPage());
    }
    _syncChrome();
  }
}

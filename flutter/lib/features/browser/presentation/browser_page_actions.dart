part of 'browser_page.dart';

extension _BrowserPageActions on _BrowserPageState {
  Future<void> _launchNode(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: widget.quickPorts,
    );
    if (port == null) {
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
    if (node == null) {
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
        onNewTab: () => _exitToHub(focusAddress: true),
      ),
    );
  }

  /// Opens the Exit Node picker sheet and updates the workspace exit state.
  Future<void> _openExitPicker() async {
    final workspace = widget.workspace;
    final selection = await showBrowserExitSheet(
      context,
      nodes: workspace.nodes,
      selectedNodeName: workspace.exitNodeName,
      status: workspace.exitStatus,
      exitRoute: workspace.exitRoute,
      onExitRouteChanged: workspace.setExitRoute,
      vpnModeEnabled: workspace.vpnModeEnabled,
      vpnProfileInstalled: workspace.vpnProfileInstalled,
      vpnPermissionDenied: workspace.vpnPermissionDenied,
      vpnBusy: workspace.vpnBusy,
      onToggleVpnMode: workspace.toggleVpnMode,
      refreshListenable: workspace.proxyState,
      readSelectedNodeName: () => workspace.exitNodeName,
      readStatus: () => workspace.exitStatus,
      readExitRoute: () => workspace.exitRoute,
      readVpnModeEnabled: () => workspace.vpnModeEnabled,
      readVpnProfileInstalled: () => workspace.vpnProfileInstalled,
      readVpnPermissionDenied: () => workspace.vpnPermissionDenied,
      readVpnBusy: () => workspace.vpnBusy,
    );
    if (!mounted || selection == null) {
      return;
    }
    final error = await workspace.selectExitNode(selection.nodeName);
    if (!mounted) {
      return;
    }
    if (error != null) {
      _showSnackBar('Exit failed: $error');
      return;
    }
    final selected = workspace.exitNodeName;
    _showSnackBar(selected != null ? 'Exit: $selected' : 'Exit off');
  }

  /// Opens the `⋮` page-actions sheet and runs whichever action was picked.
  Future<void> _openPageActions() async {
    final workspace = widget.workspace;
    final pageUrl = workspace.hasPage ? workspace.url : '';
    final action = await showModalBottomSheet<BrowserPageAction>(
      context: context,
      showDragHandle: true,
      isScrollControlled: true,
      builder: (context) => BrowserPageActionsSheet(
        canCopyUrl: workspace.hasPage && workspace.url.isNotEmpty,
        canUsePage: workspace.hasPage,
        pageZoom: workspace.pageZoom,
        canZoomIn: workspace.hasPage && workspace.canZoomIn,
        canZoomOut: workspace.hasPage && workspace.canZoomOut,
        standalone: workspace.activeStandalone,
        pageTitle: workspace.hasPage ? workspace.title : '',
        pageUrl: pageUrl,
        showRewriteHost: workspace.hasPage && isTunnHostUrl(pageUrl),
        canRewriteHost: workspace.hasPage && isRewriteHostSupportedUrl(pageUrl),
        rewriteHostEnabled: workspace.activeRewriteHost,
        rewriteHostTarget: rewriteHostLocalhostTarget(pageUrl),
      ),
    );
    if (!mounted || action == null) {
      return;
    }
    switch (action) {
      case BrowserPageAction.toggleStandalone:
        workspace.setStandalone(!workspace.activeStandalone);
        _syncChrome();
      case BrowserPageAction.toggleRewriteHost:
        final target = rewriteHostLocalhostTarget(workspace.url);
        final enabled = workspace.toggleRewriteHostForActivePage();
        if (enabled == null) {
          return;
        }
        await workspace.reload();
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
        _showSnackBar('URL copied');
      case BrowserPageAction.findInPage:
        _openFindBar();
      case BrowserPageAction.zoomIn:
        await workspace.zoomIn();
      case BrowserPageAction.zoomOut:
        await workspace.zoomOut();
      case BrowserPageAction.resetZoom:
        await workspace.resetZoom();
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
    await widget.workspace.clearSiteData();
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
      await widget.workspace.clearFindInPage();
      if (!mounted ||
          !_findVisible ||
          generation != _findGeneration ||
          _findTab != widget.workspace.activeTab) {
        return;
      }
      _updateState(() => _findResult = BrowserFindResult.none);
      return;
    }
    final result = await widget.workspace.findInPage(query, forward: forward);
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

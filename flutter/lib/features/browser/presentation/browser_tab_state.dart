import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

/// Open-tab, active-tab, and session-persistence state for the room Browser,
/// plus an isolated per-node floating tab store for in-terminal browser windows.
///
/// Main Room/Inbox tabs ([tabs], [tabCount], [activeTab], persisted
/// [BrowserTabSession]) and in-terminal floating tabs ([floatingTabsForNode],
/// [floatingTabById], [scopedForFloatingNode]) are strictly isolated so TUI
/// windows never leak into Room/Inbox UI or persistence, and Room/Inbox tabs
/// never appear inside a TUI-opened `BrowserPage`.
class BrowserTabState extends ChangeNotifier {
  BrowserTabState({
    BrowserWebViewDriver Function()? createDriver,
    BrowserStorage? storage,
    Iterable<String> Function()? knownNodeNames,
    this._devPreviewViews,
  }) : _createDriver = createDriver ?? NativeBrowserController.new,
       _storage = storage,
       _knownNodeNames = knownNodeNames ?? _emptyNodeNames;

  static Iterable<String> _emptyNodeNames() => const <String>[];

  final BrowserWebViewDriver Function() _createDriver;
  final BrowserStorage? _storage;
  final Iterable<String> Function() _knownNodeNames;
  final DevPreviewViewPool? _devPreviewViews;

  /// The global keep-alive pool for pooled native WebViews, if wired.
  DevPreviewViewPool? get devPreviewViews => _devPreviewViews;

  final List<BrowserTab> _tabs = <BrowserTab>[];
  final Map<String, List<BrowserTab>> _floatingTabsByNode =
      <String, List<BrowserTab>>{};
  final Map<String, int> _floatingActiveIndexByNode = <String, int>{};
  final Map<String, Set<_FloatingBrowserTabState>> _floatingScopesByNode =
      <String, Set<_FloatingBrowserTabState>>{};
  final Map<String, VoidCallback> _floatingTabListeners =
      <String, VoidCallback>{};
  final Map<String, bool> _rewriteHostOverrides = <String, bool>{};
  final Set<String> _devPreviewDefaultRewriteOrigins = <String>{};
  int _activeIndex = 0;
  int _tabSeq = 0;

  /// The tab session last written (or read) from the storage, so an unchanged
  /// session is not rewritten on every navigation progress tick.
  BrowserTabSession? _persistedTabs;

  final ValueNotifier<double> _idleProgress = ValueNotifier<double>(0);
  final ValueNotifier<bool> _standalone = ValueNotifier<bool>(false);
  bool _disposed = false;

  /// The open Room/Inbox main browser tabs, in order.
  List<BrowserTab> get tabs => List<BrowserTab>.unmodifiable(_tabs);

  /// How many Room/Inbox main browser tabs are open.
  int get tabCount => _tabs.length;

  /// Total number of isolated TUI floating tabs alive across all nodes.
  int get floatingTabCount {
    var total = 0;
    for (final list in _floatingTabsByNode.values) {
      total += list.length;
    }
    return total;
  }

  /// Open isolated TUI floating tabs for [nodeId], in order.
  List<BrowserTab> floatingTabsForNode(String nodeId) {
    final list = _floatingTabsByNode[nodeId];
    if (list == null || list.isEmpty) {
      return const <BrowserTab>[];
    }
    return List<BrowserTab>.unmodifiable(list);
  }

  /// Active index into [floatingTabsForNode] for [nodeId], always in range.
  int floatingActiveIndexForNode(String nodeId) {
    final list = _floatingTabsByNode[nodeId];
    if (list == null || list.isEmpty) {
      return 0;
    }
    return (_floatingActiveIndexByNode[nodeId] ?? 0).clamp(0, list.length - 1);
  }

  /// Active isolated TUI floating tab for [nodeId], or null when none are open.
  BrowserTab? activeFloatingTabForNode(String nodeId) {
    final list = _floatingTabsByNode[nodeId];
    if (list == null || list.isEmpty) {
      return null;
    }
    return list[floatingActiveIndexForNode(nodeId)];
  }

  /// Returns the live isolated TUI floating tab with [id], or null if closed or
  /// unknown.
  BrowserTab? floatingTabById(String id) {
    for (final list in _floatingTabsByNode.values) {
      for (final tab in list) {
        if (tab.id == id) {
          return tab;
        }
      }
    }
    return null;
  }

  /// Creates a lightweight scoped [BrowserTabState] view over [nodeId]'s
  /// isolated TUI floating tabs. Call `dispose()` on the returned view when its
  /// route closes; disposing the view does not dispose the parent state or any
  /// floating tabs.
  BrowserTabState scopedForFloatingNode(String nodeId) =>
      _FloatingBrowserTabState(parent: this, nodeId: nodeId);

  bool get hasTabs => _tabs.isNotEmpty;

  /// The active Room/Inbox tab, or null when no Room tab is open.
  BrowserTab? get activeTab => _tabs.isEmpty ? null : _tabs[activeIndex];

  /// Returns the open Room/Inbox tab with [id], or null if no Room tab with
  /// [id] is open.
  BrowserTab? tabById(String id) {
    for (final tab in _tabs) {
      if (tab.id == id) {
        return tab;
      }
    }
    return null;
  }

  /// The index of the active tab into [tabs], always in range.
  int get activeIndex =>
      _tabs.isEmpty ? 0 : _activeIndex.clamp(0, _tabs.length - 1);

  /// Whether the active tab is in fullscreen (standalone) mode. False when no
  /// tab is open. Backs the page hiding the browser header.
  bool get activeStandalone => activeTab?.standalone ?? false;

  /// Emits `activeStandalone && hasPage`, so the page's outer `Scaffold` can
  /// rebuild only when fullscreen visibility actually changes.
  ValueListenable<bool> get standaloneListenable => _standalone;

  /// Enters or leaves the active tab's fullscreen (standalone) mode. A no-op
  /// with no tab open.
  void setStandalone(bool value) => activeTab?.setStandalone(value);

  /// Whether Comment mode is enabled on the active tab. False when no tab is
  /// open.
  bool get activeCommentMode => activeTab?.commentModeEnabled ?? false;

  /// Enables or disables Comment mode on the active tab. A no-op with no tab
  /// open.
  void setCommentMode(bool value) => activeTab?.setCommentModeEnabled(value);

  /// The active tab's URL, or `""` when no tab is open.
  String get url => activeTab?.url ?? '';

  /// The active tab's title, or `""`.
  String get title => activeTab?.title ?? '';

  bool get canGoBack => activeTab?.canGoBack ?? false;

  bool get canGoForward => activeTab?.canGoForward ?? false;

  bool get isLoading => activeTab?.isLoading ?? false;

  /// The active tab's load progress, 0..1.
  double get progress => activeTab?.progress ?? 0;

  /// The active tab's load progress on its own notifier, so a progress tick
  /// updates only the AppBar's progress strip. Falls back to a constant zero
  /// while no tab is open.
  ValueListenable<double> get progressListenable =>
      activeTab?.progressListenable ?? _idleProgress;

  /// The active tab's last load failure, or null.
  BrowserLoadError? get lastError => activeTab?.lastError;

  /// Whether the active tab has a page to show.
  bool get hasPage => activeTab?.hasPage ?? false;

  /// The active tab's native controller, when it has one.
  NativeBrowserController? get nativeController => activeTab?.nativeController;

  /// Whether the active tab's web view reports the browser chrome should
  /// collapse (the user scrolled down). False when no tab is open.
  bool get chromeCollapsed => activeTab?.chromeCollapsed ?? false;

  /// Expands the active tab's chrome again, e.g. when the page forces the bars
  /// back on a tab switch or a tap on the reveal strip.
  void expandChrome() => activeTab?.expandChrome();

  /// The active tab's page-zoom factor, or 1.0 when no tab is open. Backs the
  /// page-actions menu's `A- / 100% / A+` controls.
  double get pageZoom => activeTab?.pageZoom ?? BrowserTab.defaultPageZoom;

  /// Whether the active tab can zoom in further. False with no tab open.
  bool get canZoomIn => activeTab?.canZoomIn ?? false;

  /// Whether the active tab can zoom out further. False with no tab open.
  bool get canZoomOut => activeTab?.canZoomOut ?? false;

  /// Sets the active tab's page zoom. A no-op with no tab open.
  Future<void> setPageZoom(double zoom) =>
      activeTab?.setPageZoom(zoom) ?? Future<void>.value();

  /// Steps the active tab's zoom up. A no-op with no tab open.
  Future<void> zoomIn() => activeTab?.zoomIn() ?? Future<void>.value();

  /// Steps the active tab's zoom down. A no-op with no tab open.
  Future<void> zoomOut() => activeTab?.zoomOut() ?? Future<void>.value();

  /// Returns the active tab to 100% zoom. A no-op with no tab open.
  Future<void> resetZoom() => activeTab?.resetZoom() ?? Future<void>.value();

  /// Finds [query] in the active tab's page. A no-op returning
  /// [BrowserFindResult.none] with no tab open.
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      activeTab?.findInPage(query, forward: forward) ??
      Future<BrowserFindResult>.value(BrowserFindResult.none);

  /// Removes the active tab's find-in-page highlights.
  Future<void> clearFindInPage() =>
      activeTab?.clearFindInPage() ?? Future<void>.value();

  /// Replaces the explicit per-origin Host-rewrite overrides (e.g. after
  /// loading from persisted storage) and notifies listeners if anything
  /// changed.
  void hydrateRewriteHostOverrides(Map<String, bool> overrides) {
    if (_disposed) {
      return;
    }
    if (mapEquals(_rewriteHostOverrides, overrides)) {
      return;
    }
    _rewriteHostOverrides
      ..clear()
      ..addAll(overrides);
    notifyListeners();
    _notifyAllFloatingScopes();
  }

  /// Explicit user Host-rewrite overrides (`"<host>:<port>" -> bool`),
  /// ordered from oldest to most recently updated.
  Map<String, bool> get rewriteHostOverrides =>
      Map<String, bool>.unmodifiable(_rewriteHostOverrides);

  /// Sorted map of all known `<host>:<port>` Host-rewrite origins (explicit
  /// overrides plus active loopback dev-server defaults) to their current
  /// enabled state.
  Map<String, bool> get rewriteHostOrigins {
    final merged = <String, bool>{
      for (final key in _devPreviewDefaultRewriteOrigins) key: true,
      ..._rewriteHostOverrides,
    };
    final keys = merged.keys.toList()..sort();
    return Map<String, bool>.unmodifiable({
      for (final key in keys) key: merged[key]!,
    });
  }

  /// Sorted list of `<host>:<port>` origins that should currently rewrite
  /// `Host` to `localhost`: every explicit `true` override plus every active
  /// loopback dev-server origin without an explicit override.
  List<String> get effectiveRewriteHostOrigins {
    final enabled = <String>[
      for (final entry in _rewriteHostOverrides.entries)
        if (entry.value) entry.key,
      for (final key in _devPreviewDefaultRewriteOrigins)
        if (!_rewriteHostOverrides.containsKey(key)) key,
    ];
    enabled.sort();
    return enabled;
  }

  /// Whether "Rewrite Host to localhost" is enabled for [url]'s origin.
  /// Always `false` unless [url] is a supported `http://*.tunn` URL and either
  /// an explicit override is `true` or the origin is an active loopback
  /// dev-server origin without an explicit override.
  bool rewriteHostEnabledForUrl(String url) {
    if (!isRewriteHostSupportedUrl(url)) {
      return false;
    }
    final key = rewriteHostOriginKey(url)!;
    final override = _rewriteHostOverrides[key];
    if (override != null) {
      return override;
    }
    return _devPreviewDefaultRewriteOrigins.contains(key);
  }

  /// Registers [url]'s origin as an active loopback dev-server origin (which
  /// defaults to Host rewriting ON unless the user has saved an explicit
  /// override) and returns the effective boolean state.
  bool registerDevPreviewOrigin(String url) {
    if (!isRewriteHostSupportedUrl(url)) {
      return false;
    }
    final key = rewriteHostOriginKey(url)!;
    final override = _rewriteHostOverrides[key];
    if (override != null) {
      return override;
    }
    if (_devPreviewDefaultRewriteOrigins.add(key) && !_disposed) {
      notifyListeners();
      _notifyAllFloatingScopes();
    }
    return true;
  }

  /// Records an explicit Host-rewrite override for [url]'s origin, refreshes
  /// its recency, notifies listeners, and returns [enabled]. Returns `null`
  /// (no-op) when [url] is not a supported `http://*.tunn` URL.
  bool? setRewriteHostForUrl(String url, bool enabled) {
    if (!isRewriteHostSupportedUrl(url)) {
      return null;
    }
    final key = rewriteHostOriginKey(url)!;
    _devPreviewDefaultRewriteOrigins.remove(key);
    _rewriteHostOverrides.remove(key);
    _rewriteHostOverrides[key] = enabled;
    if (!_disposed) {
      notifyListeners();
      _notifyAllFloatingScopes();
    }
    return enabled;
  }

  /// Whether the active page currently has Host rewriting enabled.
  bool get activeRewriteHost => hasPage && rewriteHostEnabledForUrl(url);

  /// Flips the Host-rewrite flag for the active page's origin, notifies
  /// listeners, and returns the new boolean state. Returns `null` (no-op) if
  /// the active URL is not a supported `http://*.tunn` URL.
  bool? toggleRewriteHostForActivePage() {
    if (!hasPage) {
      return null;
    }
    final current = rewriteHostEnabledForUrl(url);
    return setRewriteHostForUrl(url, !current);
  }

  /// Reloads the active tab. A no-op with no tab open.
  Future<void> reload() => activeTab?.reload() ?? Future<void>.value();

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() =>
      activeTab?.clearSiteData() ?? Future<void>.value();

  /// Recreates a tab per saved URL when no Room/Inbox tabs are open yet,
  /// seeding each tab's address without loading it: a restored tab's web view
  /// is mounted lazily and loads the URL itself, so a background restore spins
  /// up no idle `WKWebView`.
  void restoreTabs(BrowserTabSession session) {
    if (_disposed) {
      return;
    }
    var changed = false;
    if (_tabs.isEmpty && session.urls.isNotEmpty) {
      _tabs.addAll(<BrowserTab>[
        for (final url in session.urls) _createTab(initialUrl: url),
      ]);
      _activeIndex = session.activeIndex.clamp(0, _tabs.length - 1);
      changed = true;
    }
    _persistedTabs = session;
    if (changed) {
      _notifyTabsChanged();
    }
  }

  /// Re-points every live Room/Inbox and floating tab at [endpoint]. A tab
  /// whose view cannot re-point keeps its old configuration (the address is
  /// applied when the tab is recreated).
  Future<void> updateProxyOnTabs(TunnSocksEndpoint endpoint) async {
    // Snapshot the tabs: a tab closed while an `updateProxy` await is suspended
    // must not make the loop throw `ConcurrentModificationError`.
    final tabs = List<BrowserTab>.of(_tabs);
    for (final tab in tabs) {
      if (_disposed) break;
      if (!_tabs.contains(tab)) continue;
      try {
        await tab.updateProxy(endpoint);
      } catch (_) {
        // The tab keeps dialing the old address; nothing else to do.
      }
    }
    final floatingTabs = <BrowserTab>[
      for (final list in _floatingTabsByNode.values) ...list,
    ];
    for (final tab in floatingTabs) {
      if (_disposed) break;
      if (floatingTabById(tab.id) != tab) continue;
      try {
        await tab.updateProxy(endpoint);
      } catch (_) {
        // The tab keeps dialing the old address; nothing else to do.
      }
    }
  }

  /// Clears the SOCKS5 proxy on every live Room/Inbox and floating tab so
  /// built-in browser traffic bypasses SOCKS when System VPN is active.
  Future<void> clearProxyOnTabs() async {
    final tabs = List<BrowserTab>.of(_tabs);
    for (final tab in tabs) {
      if (_disposed) break;
      if (!_tabs.contains(tab)) continue;
      try {
        await tab.clearProxy();
      } catch (_) {
        // Best-effort clear.
      }
    }
    final floatingTabs = <BrowserTab>[
      for (final list in _floatingTabsByNode.values) ...list,
    ];
    for (final tab in floatingTabs) {
      if (_disposed) break;
      if (floatingTabById(tab.id) != tab) continue;
      try {
        await tab.clearProxy();
      } catch (_) {
        // Best-effort clear.
      }
    }
  }

  /// Opens a new isolated TUI floating tab for [nodeId]. Never appears in
  /// [tabs], [tabCount], or persisted [BrowserTabSession] storage.
  BrowserTab openFloatingTab({
    required String nodeId,
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) {
    final list = _floatingTabsByNode.putIfAbsent(nodeId, () => <BrowserTab>[]);
    final tab = BrowserTab(
      id: 'floating-${_tabSeq++}',
      driver: _createDriver(),
      commentModeEnabled: commentModeEnabled,
      initialComments: initialComments,
    );
    void listener() => _onFloatingTabChanged(nodeId);
    _floatingTabListeners[tab.id] = listener;
    tab.addListener(listener);
    tab.onOpenNewTab = (nextUrl) => _openInNewFloatingTab(nodeId, nextUrl);
    list.add(tab);
    if (activate || list.length == 1) {
      _floatingActiveIndexByNode[nodeId] = list.length - 1;
    }
    if (url != null && url.trim().isNotEmpty) {
      unawaited(
        tab.navigate(
          normalizeBrowserUrl(url, knownNodes: _knownNodeNames()),
        ),
      );
    }
    _notifyFloatingNodeChanged(nodeId);
    return tab;
  }

  /// Makes the isolated floating tab [id] active inside [nodeId]'s scope.
  void switchFloatingTab(String nodeId, String id) {
    if (_disposed) {
      return;
    }
    final list = _floatingTabsByNode[nodeId];
    if (list == null) {
      return;
    }
    final index = list.indexWhere((tab) => tab.id == id);
    if (index == -1 || index == floatingActiveIndexForNode(nodeId)) {
      return;
    }
    _floatingActiveIndexByNode[nodeId] = index;
    _notifyFloatingNodeChanged(nodeId);
  }

  /// Moves [nodeId]'s active floating tab [delta] positions, clamped to
  /// [nodeId]'s isolated tab list.
  bool switchAdjacentFloatingTab(String nodeId, int delta) {
    final list = _floatingTabsByNode[nodeId];
    if (list == null || list.length < 2) {
      return false;
    }
    final current = floatingActiveIndexForNode(nodeId);
    final clamped = (current + delta).clamp(0, list.length - 1);
    if (clamped == current) {
      return false;
    }
    _floatingActiveIndexByNode[nodeId] = clamped;
    _notifyFloatingNodeChanged(nodeId);
    return true;
  }

  /// Closes and disposes the isolated floating tab with [id] and releases its
  /// pooled native view. An unknown id is a no-op.
  Future<void> closeFloatingTab(String id) async {
    String? ownerNodeId;
    int index = -1;
    for (final entry in _floatingTabsByNode.entries) {
      final found = entry.value.indexWhere((tab) => tab.id == id);
      if (found != -1) {
        ownerNodeId = entry.key;
        index = found;
        break;
      }
    }
    if (ownerNodeId == null || index == -1) {
      return;
    }
    final list = _floatingTabsByNode[ownerNodeId]!;
    final tab = list.removeAt(index);
    final listener = _floatingTabListeners.remove(tab.id);
    if (listener != null) {
      tab.removeListener(listener);
    }
    final currentActive = _floatingActiveIndexByNode[ownerNodeId] ?? 0;
    if (list.isEmpty) {
      _floatingTabsByNode.remove(ownerNodeId);
      _floatingActiveIndexByNode.remove(ownerNodeId);
    } else if (index < currentActive) {
      _floatingActiveIndexByNode[ownerNodeId] = currentActive - 1;
    } else if (index == currentActive) {
      _floatingActiveIndexByNode[ownerNodeId] = index < list.length
          ? index
          : list.length - 1;
    }
    _notifyFloatingNodeChanged(ownerNodeId);
    tab.dispose();
    await _devPreviewViews?.release(id);
  }

  /// Closes and disposes every floating tab on [nodeId] whose id is NOT in
  /// [keepTabIds], releasing each closed tab from the keep-alive view pool.
  Future<void> closeUnfloatedTabsForNode(
    String nodeId, {
    Set<String> keepTabIds = const <String>{},
  }) async {
    if (_disposed) {
      return;
    }
    final list = _floatingTabsByNode[nodeId];
    if (list == null || list.isEmpty) {
      return;
    }
    bool shouldClose(BrowserTab tab) => !keepTabIds.contains(tab.id);
    final removed = <BrowserTab>[
      for (final tab in list)
        if (shouldClose(tab)) tab,
    ];
    if (removed.isEmpty) {
      return;
    }
    final currentActive = activeFloatingTabForNode(nodeId);
    final preservedActiveId =
        currentActive != null && !shouldClose(currentActive)
        ? currentActive.id
        : null;
    list.removeWhere(shouldClose);
    for (final tab in removed) {
      final listener = _floatingTabListeners.remove(tab.id);
      if (listener != null) {
        tab.removeListener(listener);
      }
    }
    if (list.isEmpty) {
      _floatingTabsByNode.remove(nodeId);
      _floatingActiveIndexByNode.remove(nodeId);
    } else if (preservedActiveId != null) {
      final preservedIndex = list.indexWhere(
        (tab) => tab.id == preservedActiveId,
      );
      _floatingActiveIndexByNode[nodeId] = preservedIndex == -1
          ? 0
          : preservedIndex;
    } else {
      _floatingActiveIndexByNode[nodeId] =
          (_floatingActiveIndexByNode[nodeId] ?? 0).clamp(0, list.length - 1);
    }
    _notifyFloatingNodeChanged(nodeId);
    for (final tab in removed) {
      tab.dispose();
      await _devPreviewViews?.release(tab.id);
    }
  }

  /// Closes and disposes every floating tab on [nodeId], releasing each from
  /// the keep-alive view pool. Never affects Room/Inbox tabs or other nodes.
  Future<void> closeAllFloatingTabsForNode(String nodeId) =>
      closeUnfloatedTabsForNode(nodeId);

  /// Opens a new Room/Inbox tab. When [url] is given it is normalized (bare
  /// room node names auto-qualified) and loaded as soon as the tab's web view
  /// exists. The new tab becomes active unless [activate] is false, in which
  /// case it only stays active if it is the first tab.
  BrowserTab newTab({
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) {
    final tab = _createTab(
      commentModeEnabled: commentModeEnabled,
      initialComments: initialComments,
    );
    _tabs.add(tab);
    if (activate || _tabs.length == 1) {
      _activeIndex = _tabs.length - 1;
    }
    if (url != null && url.trim().isNotEmpty) {
      unawaited(
        tab.navigate(
          normalizeBrowserUrl(url, knownNodes: _knownNodeNames()),
        ),
      );
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
    return tab;
  }

  /// Builds a Room/Inbox tab wired to this state (its change listener, its
  /// `target="_blank"` hook), seeding [initialUrl] as the tab's address without
  /// loading it — a restored tab's web view loads its own URL when mounted.
  BrowserTab _createTab({
    String initialUrl = '',
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) {
    final tab = BrowserTab(
      id: 'tab-${_tabSeq++}',
      driver: _createDriver(),
      initialUrl: initialUrl,
      commentModeEnabled: commentModeEnabled,
      initialComments: initialComments,
    );
    tab.addListener(_onTabChanged);
    tab.onOpenNewTab = _openInNewTab;
    return tab;
  }

  /// Makes the Room/Inbox tab with [id] the active one. Unknown or
  /// already-active ids are ignored.
  void switchTab(String id) {
    if (_disposed) {
      return;
    }
    final index = _tabs.indexWhere((tab) => tab.id == id);
    if (index == -1 || index == _activeIndex) {
      return;
    }
    _activeIndex = index;
    _notifyTabsChanged();
    persistTabsIfChanged();
  }

  /// Moves the active Room/Inbox tab [delta] positions (e.g. `1` for the next
  /// tab, `-1` for the previous one), clamped to the open range. A no-op —
  /// returning `false` — when fewer than two tabs are open or the active tab is
  /// already at the requested boundary.
  bool switchAdjacentTab(int delta) {
    if (_tabs.length < 2) {
      return false;
    }
    final target = _activeIndex + delta;
    final clamped = target.clamp(0, _tabs.length - 1);
    if (clamped == _activeIndex) {
      return false;
    }
    _activeIndex = clamped;
    _notifyTabsChanged();
    persistTabsIfChanged();
    return true;
  }

  /// Closes the Room/Inbox tab with [id]. Closing the active tab falls back to
  /// the next one (or the previous, at the end); closing the last tab leaves
  /// the workspace with no tabs, prompting [BrowserPage] to exit back to the
  /// Browser Hub.
  Future<void> closeTab(String id) async {
    final index = _tabs.indexWhere((tab) => tab.id == id);
    if (index == -1) {
      return;
    }
    final tab = _tabs.removeAt(index);
    tab.removeListener(_onTabChanged);
    if (_tabs.isEmpty) {
      _activeIndex = 0;
    } else if (index < _activeIndex) {
      _activeIndex -= 1;
    } else if (index == _activeIndex) {
      _activeIndex = index < _tabs.length ? index : _tabs.length - 1;
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
    tab.dispose();
    await _devPreviewViews?.release(id);
  }

  /// Closes every Room/Inbox tab, and optionally every isolated TUI floating
  /// tab when [includeFloating] is true (used when the room is disconnected /
  /// re-enrolled so no web view keeps a stale proxy route).
  ///
  /// When [includeFloating] is false (the default for Room/Inbox "Close all"),
  /// isolated TUI floating tabs and their parked WebViews remain untouched.
  Future<void> closeAllTabs({bool includeFloating = false}) async {
    final tabs = List<BrowserTab>.of(_tabs);
    _tabs.clear();
    _activeIndex = 0;
    final floatingTabs = <BrowserTab>[];
    final affectedNodes = <String>[];
    if (includeFloating) {
      for (final entry in _floatingTabsByNode.entries) {
        affectedNodes.add(entry.key);
        floatingTabs.addAll(entry.value);
      }
      _floatingTabsByNode.clear();
      _floatingActiveIndexByNode.clear();
      for (final tab in floatingTabs) {
        final listener = _floatingTabListeners.remove(tab.id);
        if (listener != null) {
          tab.removeListener(listener);
        }
      }
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
    for (final nodeId in affectedNodes) {
      _notifyFloatingNodeChanged(nodeId);
    }
    for (final tab in tabs) {
      tab.removeListener(_onTabChanged);
      tab.dispose();
    }
    if (includeFloating) {
      for (final tab in floatingTabs) {
        tab.dispose();
      }
      await _devPreviewViews?.releaseAll();
    } else {
      for (final tab in tabs) {
        await _devPreviewViews?.release(tab.id);
      }
    }
  }

  /// Opens (and activates) a new Room/Inbox tab for a `target="_blank"`
  /// request.
  void _openInNewTab(String url) {
    if (url.trim().isEmpty) {
      return;
    }
    newTab(url: url);
  }

  /// Opens (and activates) a new isolated floating tab inside [nodeId]'s scope
  /// for a `target="_blank"` request from a TUI tab.
  void _openInNewFloatingTab(String nodeId, String url) {
    if (url.trim().isEmpty) {
      return;
    }
    openFloatingTab(nodeId: nodeId, url: url);
  }

  void _onTabChanged() {
    if (_disposed) {
      return;
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
  }

  void _onFloatingTabChanged(String nodeId) {
    if (_disposed) {
      return;
    }
    _notifyFloatingNodeChanged(nodeId);
  }

  void _registerFloatingScope(String nodeId, _FloatingBrowserTabState scope) {
    _floatingScopesByNode
        .putIfAbsent(nodeId, () => <_FloatingBrowserTabState>{})
        .add(scope);
  }

  void _unregisterFloatingScope(String nodeId, _FloatingBrowserTabState scope) {
    final scopes = _floatingScopesByNode[nodeId];
    if (scopes == null) {
      return;
    }
    scopes.remove(scope);
    if (scopes.isEmpty) {
      _floatingScopesByNode.remove(nodeId);
    }
  }

  void _notifyFloatingNodeChanged(String nodeId) {
    if (_disposed) {
      return;
    }
    final scopes = _floatingScopesByNode[nodeId];
    if (scopes == null || scopes.isEmpty) {
      return;
    }
    for (final scope in List<_FloatingBrowserTabState>.of(scopes)) {
      scope._notifyScopeChanged();
    }
  }

  void _notifyAllFloatingScopes() {
    if (_disposed) {
      return;
    }
    for (final scopes in List<Set<_FloatingBrowserTabState>>.of(
      _floatingScopesByNode.values,
    )) {
      for (final scope in List<_FloatingBrowserTabState>.of(scopes)) {
        scope._notifyScopeChanged();
      }
    }
  }

  void _syncStandalone() {
    if (_disposed) {
      return;
    }
    _standalone.value = activeStandalone && hasPage;
  }

  void _notifyTabsChanged() {
    if (_disposed) {
      return;
    }
    _syncStandalone();
    notifyListeners();
  }

  /// The Room/Inbox tabs as they are persisted: every open Room tab with a
  /// non-empty URL, in order, with [activeIndex] adjusted to the active tab's
  /// new slot.
  BrowserTabSession _tabSession() {
    final urls = <String>[];
    int? activeIndex;
    for (var i = 0; i < _tabs.length; i++) {
      final url = _tabs[i].url;
      if (url.isEmpty) {
        continue;
      }
      if (i == _activeIndex) {
        activeIndex = urls.length;
      }
      urls.add(url);
    }
    if (urls.isEmpty) {
      return BrowserTabSession.empty;
    }
    return BrowserTabSession(
      urls: urls,
      activeIndex: (activeIndex ?? 0).clamp(0, urls.length - 1),
    );
  }

  /// Persists the Room/Inbox tab session when it changed. A navigation progress
  /// tick with an unchanged URL yields the same session, so it does not rewrite
  /// the store.
  void persistTabsIfChanged() {
    final storage = _storage;
    if (storage == null) {
      return;
    }
    final session = _tabSession();
    if (session == _persistedTabs ||
        (_persistedTabs == null && session == BrowserTabSession.empty)) {
      return;
    }
    _persistedTabs = session;
    unawaited(storage.saveTabSession(session));
  }

  @override
  void dispose() {
    _disposed = true;
    for (final tab in _tabs) {
      tab.removeListener(_onTabChanged);
      tab.dispose();
    }
    _tabs.clear();
    for (final list in _floatingTabsByNode.values) {
      for (final tab in list) {
        final listener = _floatingTabListeners.remove(tab.id);
        if (listener != null) {
          tab.removeListener(listener);
        }
        tab.dispose();
      }
    }
    _floatingTabsByNode.clear();
    _floatingActiveIndexByNode.clear();
    _floatingTabListeners.clear();
    _floatingScopesByNode.clear();
    _idleProgress.dispose();
    _standalone.dispose();
    super.dispose();
  }
}

/// Scoped [BrowserTabState] view bound to a single node's isolated TUI floating
/// tabs in [parent]. Shares [devPreviewViews] and per-origin Host-rewrite state
/// with [parent], while exposing strictly [nodeId]'s floating tabs.
class _FloatingBrowserTabState extends ChangeNotifier
    implements BrowserTabState {
  _FloatingBrowserTabState({required this.parent, required this.nodeId}) {
    _standalone.value = activeStandalone && hasPage;
    parent._registerFloatingScope(nodeId, this);
  }

  final BrowserTabState parent;
  final String nodeId;

  final ValueNotifier<double> _idleProgress = ValueNotifier<double>(0);
  final ValueNotifier<bool> _standalone = ValueNotifier<bool>(false);
  bool _disposed = false;

  void _notifyScopeChanged() {
    if (_disposed) {
      return;
    }
    _standalone.value = activeStandalone && hasPage;
    notifyListeners();
  }

  @override
  DevPreviewViewPool? get devPreviewViews => parent.devPreviewViews;

  @override
  List<BrowserTab> get tabs => parent.floatingTabsForNode(nodeId);

  @override
  int get tabCount => tabs.length;

  @override
  int get floatingTabCount => parent.floatingTabCount;

  @override
  List<BrowserTab> floatingTabsForNode(String nodeId) =>
      parent.floatingTabsForNode(nodeId);

  @override
  int floatingActiveIndexForNode(String nodeId) =>
      parent.floatingActiveIndexForNode(nodeId);

  @override
  BrowserTab? activeFloatingTabForNode(String nodeId) =>
      parent.activeFloatingTabForNode(nodeId);

  @override
  BrowserTab? floatingTabById(String id) => parent.floatingTabById(id);

  @override
  BrowserTabState scopedForFloatingNode(String nodeId) =>
      parent.scopedForFloatingNode(nodeId);

  @override
  bool get hasTabs => tabs.isNotEmpty;

  @override
  BrowserTab? get activeTab => parent.activeFloatingTabForNode(nodeId);

  @override
  BrowserTab? tabById(String id) {
    for (final tab in tabs) {
      if (tab.id == id) {
        return tab;
      }
    }
    return null;
  }

  @override
  int get activeIndex => parent.floatingActiveIndexForNode(nodeId);

  @override
  bool get activeStandalone => activeTab?.standalone ?? false;

  @override
  ValueListenable<bool> get standaloneListenable => _standalone;

  @override
  void setStandalone(bool value) => activeTab?.setStandalone(value);

  @override
  bool get activeCommentMode => activeTab?.commentModeEnabled ?? false;

  @override
  void setCommentMode(bool value) => activeTab?.setCommentModeEnabled(value);

  @override
  String get url => activeTab?.url ?? '';

  @override
  String get title => activeTab?.title ?? '';

  @override
  bool get canGoBack => activeTab?.canGoBack ?? false;

  @override
  bool get canGoForward => activeTab?.canGoForward ?? false;

  @override
  bool get isLoading => activeTab?.isLoading ?? false;

  @override
  double get progress => activeTab?.progress ?? 0;

  @override
  ValueListenable<double> get progressListenable =>
      activeTab?.progressListenable ?? _idleProgress;

  @override
  BrowserLoadError? get lastError => activeTab?.lastError;

  @override
  bool get hasPage => activeTab?.hasPage ?? false;

  @override
  NativeBrowserController? get nativeController => activeTab?.nativeController;

  @override
  bool get chromeCollapsed => activeTab?.chromeCollapsed ?? false;

  @override
  void expandChrome() => activeTab?.expandChrome();

  @override
  double get pageZoom => activeTab?.pageZoom ?? BrowserTab.defaultPageZoom;

  @override
  bool get canZoomIn => activeTab?.canZoomIn ?? false;

  @override
  bool get canZoomOut => activeTab?.canZoomOut ?? false;

  @override
  Future<void> setPageZoom(double zoom) =>
      activeTab?.setPageZoom(zoom) ?? Future<void>.value();

  @override
  Future<void> zoomIn() => activeTab?.zoomIn() ?? Future<void>.value();

  @override
  Future<void> zoomOut() => activeTab?.zoomOut() ?? Future<void>.value();

  @override
  Future<void> resetZoom() => activeTab?.resetZoom() ?? Future<void>.value();

  @override
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      activeTab?.findInPage(query, forward: forward) ??
      Future<BrowserFindResult>.value(BrowserFindResult.none);

  @override
  Future<void> clearFindInPage() =>
      activeTab?.clearFindInPage() ?? Future<void>.value();

  @override
  void hydrateRewriteHostOverrides(Map<String, bool> overrides) =>
      parent.hydrateRewriteHostOverrides(overrides);

  @override
  Map<String, bool> get rewriteHostOverrides => parent.rewriteHostOverrides;

  @override
  Map<String, bool> get rewriteHostOrigins => parent.rewriteHostOrigins;

  @override
  List<String> get effectiveRewriteHostOrigins =>
      parent.effectiveRewriteHostOrigins;

  @override
  bool rewriteHostEnabledForUrl(String url) =>
      parent.rewriteHostEnabledForUrl(url);

  @override
  bool registerDevPreviewOrigin(String url) =>
      parent.registerDevPreviewOrigin(url);

  @override
  bool? setRewriteHostForUrl(String url, bool enabled) =>
      parent.setRewriteHostForUrl(url, enabled);

  @override
  bool get activeRewriteHost => hasPage && rewriteHostEnabledForUrl(url);

  @override
  bool? toggleRewriteHostForActivePage() {
    if (!hasPage) {
      return null;
    }
    final current = rewriteHostEnabledForUrl(url);
    return parent.setRewriteHostForUrl(url, !current);
  }

  @override
  Future<void> reload() => activeTab?.reload() ?? Future<void>.value();

  @override
  Future<void> clearSiteData() =>
      activeTab?.clearSiteData() ?? Future<void>.value();

  @override
  void restoreTabs(BrowserTabSession session) {}

  @override
  Future<void> updateProxyOnTabs(TunnSocksEndpoint endpoint) =>
      parent.updateProxyOnTabs(endpoint);

  @override
  Future<void> clearProxyOnTabs() => parent.clearProxyOnTabs();

  @override
  BrowserTab openFloatingTab({
    required String nodeId,
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) => parent.openFloatingTab(
    nodeId: nodeId,
    url: url,
    activate: activate,
    commentModeEnabled: commentModeEnabled,
    initialComments: initialComments,
  );

  @override
  void switchFloatingTab(String nodeId, String id) =>
      parent.switchFloatingTab(nodeId, id);

  @override
  bool switchAdjacentFloatingTab(String nodeId, int delta) =>
      parent.switchAdjacentFloatingTab(nodeId, delta);

  @override
  Future<void> closeFloatingTab(String id) => parent.closeFloatingTab(id);

  @override
  Future<void> closeUnfloatedTabsForNode(
    String nodeId, {
    Set<String> keepTabIds = const <String>{},
  }) => parent.closeUnfloatedTabsForNode(nodeId, keepTabIds: keepTabIds);

  @override
  Future<void> closeAllFloatingTabsForNode(String nodeId) =>
      parent.closeAllFloatingTabsForNode(nodeId);

  @override
  BrowserTab newTab({
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) => parent.openFloatingTab(
    nodeId: nodeId,
    url: url,
    activate: activate,
    commentModeEnabled: commentModeEnabled,
    initialComments: initialComments,
  );

  @override
  void switchTab(String id) => parent.switchFloatingTab(nodeId, id);

  @override
  bool switchAdjacentTab(int delta) =>
      parent.switchAdjacentFloatingTab(nodeId, delta);

  @override
  Future<void> closeTab(String id) async {
    if (tabById(id) == null) {
      return;
    }
    await parent.closeFloatingTab(id);
  }

  @override
  Future<void> closeAllTabs({bool includeFloating = false}) =>
      parent.closeAllFloatingTabsForNode(nodeId);

  @override
  void persistTabsIfChanged() {}

  // Private fields from BrowserTabState interface are unused on this view.
  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);

  @override
  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    parent._unregisterFloatingScope(nodeId, this);
    _idleProgress.dispose();
    _standalone.dispose();
    super.dispose();
  }
}

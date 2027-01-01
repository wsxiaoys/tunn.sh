import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_scope.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

export 'package:tunn_app/features/browser/presentation/browser_tab_scope.dart';

/// Observer notified when an isolated floating [BrowserTab] changes (navigation,
/// title, comment mode, or comment queue).
typedef FloatingBrowserTabChangedCallback =
    void Function(String nodeId, BrowserTab tab);

/// Observer notified when an isolated floating [BrowserTab] is closed.
typedef FloatingBrowserTabClosedCallback =
    void Function(String nodeId, String tabId);

/// Open-tab, active-tab, and session-persistence state for the room Browser,
/// plus an isolated per-node floating tab store for in-terminal browser windows.
///
/// Main Room/Inbox tabs ([tabs], [tabCount], [activeTab], persisted
/// [BrowserTabSession]) and in-terminal floating tabs ([floatingTabsForNode],
/// [floatingTabById], [scopedForFloatingNode]) are strictly isolated so TUI
/// windows never leak into Room/Inbox UI or persistence, and Room/Inbox tabs
/// never appear inside a TUI-opened `BrowserPage`.
class BrowserTabState extends BrowserTabScope {
  BrowserTabState({
    BrowserWebViewDriver Function()? createDriver,
    this._storage,
    Iterable<String> Function()? knownNodeNames,
    this._browserViews,
  }) : _createDriver = createDriver ?? NativeBrowserController.new,
       _knownNodeNames = knownNodeNames ?? _emptyNodeNames;

  static Iterable<String> _emptyNodeNames() => const <String>[];

  final BrowserWebViewDriver Function() _createDriver;
  final BrowserStorage? _storage;
  final Iterable<String> Function() _knownNodeNames;
  final BrowserViewPool? _browserViews;

  @override
  BrowserViewPool? get browserViews => _browserViews;

  final List<BrowserTab> _tabs = <BrowserTab>[];
  final Map<String, List<BrowserTab>> _floatingTabsByNode =
      <String, List<BrowserTab>>{};
  final Map<String, int> _floatingActiveIndexByNode = <String, int>{};
  final Map<String, Set<_FloatingBrowserTabScope>> _floatingScopesByNode =
      <String, Set<_FloatingBrowserTabScope>>{};
  final Map<String, VoidCallback> _floatingTabListeners =
      <String, VoidCallback>{};
  final List<FloatingBrowserTabChangedCallback> _floatingTabChangedListeners =
      <FloatingBrowserTabChangedCallback>[];
  final List<FloatingBrowserTabClosedCallback> _floatingTabClosedListeners =
      <FloatingBrowserTabClosedCallback>[];
  final Map<String, bool> _rewriteHostOverrides = <String, bool>{};
  final Set<String> _defaultRewriteOrigins = <String>{};
  int _activeIndex = 0;
  int _tabSeq = 0;

  /// The tab session last written (or read) from the storage, so an unchanged
  /// session is not rewritten on every navigation progress tick.
  BrowserTabSession? _persistedTabs;

  bool _disposed = false;

  /// Registers [listener] to observe updates on any isolated floating tab.
  void addFloatingTabChangedListener(
    FloatingBrowserTabChangedCallback listener,
  ) {
    if (!_floatingTabChangedListeners.contains(listener)) {
      _floatingTabChangedListeners.add(listener);
    }
  }

  /// Unregisters a previously added floating-tab change [listener].
  void removeFloatingTabChangedListener(
    FloatingBrowserTabChangedCallback listener,
  ) {
    _floatingTabChangedListeners.remove(listener);
  }

  /// Registers [listener] to observe closure of any isolated floating tab.
  void addFloatingTabClosedListener(FloatingBrowserTabClosedCallback listener) {
    if (!_floatingTabClosedListeners.contains(listener)) {
      _floatingTabClosedListeners.add(listener);
    }
  }

  /// Unregisters a previously added floating-tab closure [listener].
  void removeFloatingTabClosedListener(
    FloatingBrowserTabClosedCallback listener,
  ) {
    _floatingTabClosedListeners.remove(listener);
  }

  /// The open Room/Inbox main browser tabs, in order.
  @override
  List<BrowserTab> get tabs => List<BrowserTab>.unmodifiable(_tabs);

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

  /// Creates a lightweight scoped [BrowserTabScope] view over [nodeId]'s
  /// isolated TUI floating tabs. Call `dispose()` on the returned view when its
  /// route closes; disposing the view does not dispose the parent state or any
  /// floating tabs.
  BrowserTabScope scopedForFloatingNode(String nodeId) =>
      _FloatingBrowserTabScope(parent: this, nodeId: nodeId);

  /// The active Room/Inbox tab, or null when no Room tab is open.
  @override
  BrowserTab? get activeTab => _tabs.isEmpty ? null : _tabs[activeIndex];

  /// The index of the active tab into [tabs], always in range.
  @override
  int get activeIndex =>
      _tabs.isEmpty ? 0 : _activeIndex.clamp(0, _tabs.length - 1);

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

  @override
  Map<String, bool> get rewriteHostOverrides =>
      Map<String, bool>.unmodifiable(_rewriteHostOverrides);

  @override
  Map<String, bool> get rewriteHostOrigins {
    final merged = <String, bool>{
      for (final key in _defaultRewriteOrigins) key: true,
      ..._rewriteHostOverrides,
    };
    final keys = merged.keys.toList()..sort();
    return Map<String, bool>.unmodifiable({
      for (final key in keys) key: merged[key]!,
    });
  }

  @override
  List<String> get effectiveRewriteHostOrigins {
    final enabled = <String>[
      for (final entry in _rewriteHostOverrides.entries)
        if (entry.value) entry.key,
      for (final key in _defaultRewriteOrigins)
        if (!_rewriteHostOverrides.containsKey(key)) key,
    ];
    enabled.sort();
    return enabled;
  }

  @override
  bool rewriteHostEnabledForUrl(String url) {
    if (!isRewriteHostSupportedUrl(url)) {
      return false;
    }
    final key = rewriteHostOriginKey(url)!;
    final override = _rewriteHostOverrides[key];
    if (override != null) {
      return override;
    }
    return _defaultRewriteOrigins.contains(key);
  }

  @override
  bool registerDefaultRewriteOrigin(String url) {
    if (_disposed || !isRewriteHostSupportedUrl(url)) {
      return false;
    }
    final key = rewriteHostOriginKey(url)!;
    final override = _rewriteHostOverrides[key];
    if (override != null) {
      return override;
    }
    if (_defaultRewriteOrigins.add(key)) {
      notifyListeners();
      _notifyAllFloatingScopes();
    }
    return true;
  }

  @override
  bool? setRewriteHostForUrl(String url, bool enabled) {
    if (_disposed || !isRewriteHostSupportedUrl(url)) {
      return null;
    }
    final key = rewriteHostOriginKey(url)!;
    _defaultRewriteOrigins.remove(key);
    _rewriteHostOverrides.remove(key);
    _rewriteHostOverrides[key] = enabled;
    notifyListeners();
    _notifyAllFloatingScopes();
    return enabled;
  }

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
        for (var i = 0; i < session.urls.length; i++)
          _createTab(
            initialUrl: session.urls[i],
            bookmarkUrl: session.bookmarkUrlAt(i),
          ),
      ]);
      _activeIndex = session.activeIndex.clamp(0, _tabs.length - 1);
      changed = true;
    }
    _persistedTabs = session;
    if (changed) {
      _notifyTabsChanged();
    }
  }

  Future<void> _forEachLiveTab(
    Future<void> Function(BrowserTab tab) action,
  ) async {
    if (_disposed) {
      return;
    }
    final tabs = List<BrowserTab>.of(_tabs);
    for (final tab in tabs) {
      if (_disposed) break;
      if (!_tabs.contains(tab)) continue;
      try {
        await action(tab);
      } catch (_) {
        // Best-effort update; skip tabs that fail or are torn down mid-flight.
      }
    }
    if (_disposed) {
      return;
    }
    final floatingTabs = <BrowserTab>[
      for (final list in _floatingTabsByNode.values) ...list,
    ];
    for (final tab in floatingTabs) {
      if (_disposed) break;
      if (floatingTabById(tab.id) != tab) continue;
      try {
        await action(tab);
      } catch (_) {
        // Best-effort update; skip tabs that fail or are torn down mid-flight.
      }
    }
  }

  /// Re-points every live Room/Inbox and floating tab at [endpoint]. A tab
  /// whose view cannot re-point keeps its old configuration (the address is
  /// applied when the tab is recreated).
  Future<void> updateProxyOnTabs(TunnSocksEndpoint endpoint) =>
      _forEachLiveTab((tab) => tab.updateProxy(endpoint));

  /// Clears the SOCKS5 proxy on every live Room/Inbox and floating tab so
  /// built-in browser traffic bypasses SOCKS when System VPN is active.
  Future<void> clearProxyOnTabs() =>
      _forEachLiveTab((tab) => tab.clearProxy());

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
    void listener() => _onFloatingTabChanged(nodeId, tab);
    _floatingTabListeners[tab.id] = listener;
    tab.addListener(listener);
    tab.onOpenNewTab = (nextUrl) {
      if (_disposed || tab.isDisposed || nextUrl.trim().isEmpty) {
        return;
      }
      unawaited(
        tab.navigate(
          normalizeBrowserUrl(nextUrl, knownNodes: _knownNodeNames()),
        ),
      );
    };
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
    if (_disposed) {
      return false;
    }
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
    if (_disposed) {
      return;
    }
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
    _notifyFloatingTabClosed(ownerNodeId, tab.id);
    tab.dispose();
    await _browserViews?.release(id);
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
      _notifyFloatingTabClosed(nodeId, tab.id);
      tab.dispose();
      await _browserViews?.release(tab.id);
    }
  }

  /// Closes and disposes every floating tab on [nodeId], releasing each from
  /// the keep-alive view pool. Never affects Room/Inbox tabs or other nodes.
  Future<void> closeAllFloatingTabsForNode(String nodeId) =>
      closeUnfloatedTabsForNode(nodeId);

  /// Returns the live Room/Web tab currently bound to [bookmarkUrl]'s
  /// normalized slot key, or null when no live tab owns that slot.
  BrowserTab? findTabForBookmark(String bookmarkUrl) {
    final slotKey = normalizeBrowserSlotUrl(bookmarkUrl);
    if (slotKey.isEmpty) {
      return null;
    }
    for (final tab in _tabs) {
      if (tab.bookmarkUrl == slotKey) {
        return tab;
      }
    }
    return null;
  }

  /// Returns the first live Room/Web tab whose current normalized URL exact-
  /// matches [url], or null.
  BrowserTab? findTabByExactUrl(String url) {
    final target = normalizeBrowserSlotUrl(url);
    if (target.isEmpty) {
      return null;
    }
    for (final tab in _tabs) {
      if (normalizeBrowserSlotUrl(tab.url) == target) {
        return tab;
      }
    }
    return null;
  }

  /// Clears bookmark-slot ownership on any live tab bound to [bookmarkUrl],
  /// demoting it back to an unbound temporary tab without closing its WebView.
  bool unbindBookmarkSlot(String bookmarkUrl) {
    if (_disposed) {
      return false;
    }
    final slotKey = normalizeBrowserSlotUrl(bookmarkUrl);
    if (slotKey.isEmpty) {
      return false;
    }
    var changed = false;
    for (final tab in _tabs) {
      if (tab.bookmarkUrl == slotKey) {
        tab.setBookmarkUrl(null);
        changed = true;
      }
    }
    if (changed) {
      persistTabsIfChanged();
    }
    return changed;
  }

  /// Rebinds any live tab owned by [oldUrl]'s slot to [newUrl]'s normalized
  /// slot key.
  bool rebindBookmarkSlot(String oldUrl, String newUrl) {
    if (_disposed) {
      return false;
    }
    final oldKey = normalizeBrowserSlotUrl(oldUrl);
    final newKey = normalizeBrowserSlotUrl(newUrl);
    if (oldKey.isEmpty || newKey.isEmpty || oldKey == newKey) {
      return false;
    }
    var changed = false;
    for (final tab in _tabs) {
      if (tab.bookmarkUrl == oldKey) {
        tab.setBookmarkUrl(newKey);
        changed = true;
      }
    }
    if (changed) {
      persistTabsIfChanged();
    }
    return changed;
  }

  /// Closes every unbound temporary Room/Web tab (`bookmarkUrl == null`),
  /// leaving active bookmark slots and isolated TUI floating tabs untouched.
  Future<void> closeTemporaryTabs() async {
    if (_disposed) {
      return;
    }
    final toClose = <String>[
      for (final tab in _tabs)
        if (tab.bookmarkUrl == null) tab.id,
    ];
    for (final id in toClose) {
      if (_disposed) {
        return;
      }
      await closeTab(id);
    }
  }

  /// Closes every empty unbound Start Page tab (`!tab.hasPage && tab.bookmarkUrl == null`),
  /// keeping loaded tabs, active bookmark slots, and isolated TUI floating tabs
  /// untouched.
  Future<void> closeBlankTabs() async {
    if (_disposed) {
      return;
    }
    final toClose = <String>[
      for (final tab in _tabs)
        if (!tab.hasPage && tab.bookmarkUrl == null) tab.id,
    ];
    for (final id in toClose) {
      if (_disposed) {
        return;
      }
      await closeTab(id);
    }
  }

  @override
  BrowserTab newTab({
    String? url,
    bool activate = true,
    String? bookmarkUrl,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) {
    final tab = _createTab(
      bookmarkUrl: bookmarkUrl,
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

  BrowserTab _createTab({
    String initialUrl = '',
    String? bookmarkUrl,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) {
    final tab = BrowserTab(
      id: 'tab-${_tabSeq++}',
      driver: _createDriver(),
      initialUrl: initialUrl,
      bookmarkUrl: bookmarkUrl,
      commentModeEnabled: commentModeEnabled,
      initialComments: initialComments,
    );
    tab.addListener(_onTabChanged);
    tab.onOpenNewTab = _openInNewTab;
    return tab;
  }

  @override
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

  @override
  bool switchAdjacentTab(int delta) {
    if (_disposed || _tabs.length < 2 || delta == 0) {
      return false;
    }
    final current = activeIndex;
    final active = _tabs[current];
    if (active.bookmarkUrl == null) {
      final temporaryIndices = <int>[
        for (var i = 0; i < _tabs.length; i++)
          if (_tabs[i].bookmarkUrl == null) i,
      ];
      if (temporaryIndices.length < 2) {
        return false;
      }
      final pos = temporaryIndices.indexOf(current);
      if (pos == -1) {
        return false;
      }
      final targetPos = (pos + delta).clamp(0, temporaryIndices.length - 1);
      if (targetPos == pos) {
        return false;
      }
      _activeIndex = temporaryIndices[targetPos];
      _notifyTabsChanged();
      persistTabsIfChanged();
      return true;
    }
    final target = current + delta;
    final clamped = target.clamp(0, _tabs.length - 1);
    if (clamped == current) {
      return false;
    }
    _activeIndex = clamped;
    _notifyTabsChanged();
    persistTabsIfChanged();
    return true;
  }

  @override
  Future<void> closeTab(String id) async {
    if (_disposed) {
      return;
    }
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
    await _browserViews?.release(id);
  }

  /// Closes every Room/Inbox tab, and optionally every isolated TUI floating
  /// tab when [includeFloating] is true (used when the room is disconnected /
  /// re-enrolled so no web view keeps a stale proxy route).
  ///
  /// When [includeFloating] is false (the default for Room/Inbox "Close all"),
  /// isolated TUI floating tabs and their parked WebViews remain untouched.
  @override
  Future<void> closeAllTabs({bool includeFloating = false}) async {
    if (_disposed) {
      return;
    }
    final tabs = List<BrowserTab>.of(_tabs);
    _tabs.clear();
    _activeIndex = 0;
    final floatingTabs = <(String nodeId, BrowserTab tab)>[];
    final affectedNodes = <String>[];
    if (includeFloating) {
      for (final entry in _floatingTabsByNode.entries) {
        affectedNodes.add(entry.key);
        for (final tab in entry.value) {
          floatingTabs.add((entry.key, tab));
        }
      }
      _floatingTabsByNode.clear();
      _floatingActiveIndexByNode.clear();
      for (final (_, tab) in floatingTabs) {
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
      for (final (nodeId, tab) in floatingTabs) {
        _notifyFloatingTabClosed(nodeId, tab.id);
        tab.dispose();
      }
      await _browserViews?.releaseAll();
    } else {
      for (final tab in tabs) {
        await _browserViews?.release(tab.id);
      }
    }
  }

  void _openInNewTab(String url) {
    if (_disposed || url.trim().isEmpty) {
      return;
    }
    newTab(url: url);
  }

  void _onTabChanged() {
    if (_disposed) {
      return;
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
  }

  void _onFloatingTabChanged(String nodeId, BrowserTab tab) {
    if (_disposed) {
      return;
    }
    _notifyFloatingNodeChanged(nodeId);
    for (final listener in List<FloatingBrowserTabChangedCallback>.of(
      _floatingTabChangedListeners,
    )) {
      if (_disposed) break;
      listener(nodeId, tab);
    }
  }

  void _notifyFloatingTabClosed(String nodeId, String tabId) {
    if (_disposed) {
      return;
    }
    for (final listener in List<FloatingBrowserTabClosedCallback>.of(
      _floatingTabClosedListeners,
    )) {
      if (_disposed) break;
      listener(nodeId, tabId);
    }
  }

  void _registerFloatingScope(String nodeId, _FloatingBrowserTabScope scope) {
    _floatingScopesByNode
        .putIfAbsent(nodeId, () => <_FloatingBrowserTabScope>{})
        .add(scope);
  }

  void _unregisterFloatingScope(String nodeId, _FloatingBrowserTabScope scope) {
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
    for (final scope in List<_FloatingBrowserTabScope>.of(scopes)) {
      scope._notifyScopeChanged();
    }
  }

  void _notifyAllFloatingScopes() {
    if (_disposed) {
      return;
    }
    for (final scopes in List<Set<_FloatingBrowserTabScope>>.of(
      _floatingScopesByNode.values,
    )) {
      for (final scope in List<_FloatingBrowserTabScope>.of(scopes)) {
        scope._notifyScopeChanged();
      }
    }
  }

  void _notifyTabsChanged() {
    if (_disposed) {
      return;
    }
    syncStandaloneNotifier();
    notifyListeners();
  }

  BrowserTabSession _tabSession() {
    final urls = <String>[];
    final bookmarkUrls = <String?>[];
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
      bookmarkUrls.add(_tabs[i].bookmarkUrl);
    }
    if (urls.isEmpty) {
      return BrowserTabSession.empty;
    }
    final hasAnyBookmark = bookmarkUrls.any((slot) => slot != null);
    return BrowserTabSession(
      urls: urls,
      activeIndex: (activeIndex ?? 0).clamp(0, urls.length - 1),
      bookmarkUrls: hasAnyBookmark ? bookmarkUrls : const <String?>[],
    );
  }

  /// Persists the Room/Inbox tab session when it changed. A navigation progress
  /// tick with an unchanged URL yields the same session, so it does not rewrite
  /// the store.
  void persistTabsIfChanged() {
    if (_disposed) {
      return;
    }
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
    if (_disposed) {
      return;
    }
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
    _floatingTabChangedListeners.clear();
    _floatingTabClosedListeners.clear();
    _floatingScopesByNode.clear();
    super.dispose();
  }
}

/// Scoped [BrowserTabScope] view bound to a single node's isolated TUI floating
/// tabs in [parent]. Shares [browserViews] and per-origin Host-rewrite state
/// with [parent], while exposing strictly [nodeId]'s floating tabs.
class _FloatingBrowserTabScope extends BrowserTabScope {
  _FloatingBrowserTabScope({required this.parent, required this.nodeId}) {
    syncStandaloneNotifier();
    parent._registerFloatingScope(nodeId, this);
  }

  final BrowserTabState parent;
  final String nodeId;
  bool _disposed = false;

  void _notifyScopeChanged() {
    if (_disposed) {
      return;
    }
    syncStandaloneNotifier();
    notifyListeners();
  }

  @override
  BrowserViewPool? get browserViews => parent.browserViews;

  @override
  List<BrowserTab> get tabs => parent.floatingTabsForNode(nodeId);

  @override
  int get activeIndex => parent.floatingActiveIndexForNode(nodeId);

  @override
  BrowserTab? get activeTab => parent.activeFloatingTabForNode(nodeId);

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
  bool registerDefaultRewriteOrigin(String url) =>
      parent.registerDefaultRewriteOrigin(url);

  @override
  bool? setRewriteHostForUrl(String url, bool enabled) =>
      parent.setRewriteHostForUrl(url, enabled);

  @override
  BrowserTab newTab({
    String? url,
    bool activate = true,
    String? bookmarkUrl,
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
  Future<void> closeAllTabs() => parent.closeAllFloatingTabsForNode(nodeId);

  @override
  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    parent._unregisterFloatingScope(nodeId, this);
    super.dispose();
  }
}

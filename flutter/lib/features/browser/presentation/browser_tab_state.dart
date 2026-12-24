import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';

/// Open-tab, active-tab, and session-persistence state for the room Browser.
///
/// Separated from proxy and library state so tab list changes, tab switches,
/// and discrete navigation updates only notify listeners that depend on tabs.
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

  /// The global keep-alive pool for in-terminal Dev Preview views, if wired.
  DevPreviewViewPool? get devPreviewViews => _devPreviewViews;

  final List<BrowserTab> _tabs = <BrowserTab>[];
  final Map<String, BrowserTab> _ephemeralTabs = <String, BrowserTab>{};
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

  /// The open tabs, in order.
  List<BrowserTab> get tabs => List<BrowserTab>.unmodifiable(_tabs);

  /// How many persistent tabs are open.
  int get tabCount => _tabs.length;

  /// How many ephemeral tabs (e.g. in-terminal Dev Previews) are currently
  /// alive in this workspace. Ephemeral tabs never appear in [tabs],
  /// [tabCount], or persisted sessions.
  int get ephemeralTabCount => _ephemeralTabs.length;

  bool get hasTabs => _tabs.isNotEmpty;

  /// The tab the page is showing, or null when no tab is open.
  BrowserTab? get activeTab => _tabs.isEmpty ? null : _tabs[activeIndex];

  /// Returns the open tab with [id], or null if no tab with [id] is open.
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
  }

  /// Explicit user Host-rewrite overrides (`"<host>:<port>" -> bool`),
  /// ordered from oldest to most recently updated.
  Map<String, bool> get rewriteHostOverrides =>
      Map<String, bool>.unmodifiable(_rewriteHostOverrides);

  /// Sorted map of all known `<host>:<port>` Host-rewrite origins (explicit
  /// overrides plus active Dev Preview defaults) to their current enabled
  /// state.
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
  /// Dev Preview origin without an explicit override.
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
  /// an explicit override is `true` or the origin is an active Dev Preview
  /// origin without an explicit override.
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

  /// Registers [url]'s origin as an active Dev Preview origin (which defaults
  /// to Host rewriting ON unless the user has saved an explicit override) and
  /// returns the effective boolean state.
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

  /// Recreates a tab per saved URL when no persistent tabs are open yet,
  /// seeding each tab's address without loading it: a restored tab's web view
  /// is mounted lazily and loads the URL itself, so a background restore spins
  /// up no idle `WKWebView`.
  void restoreTabs(BrowserTabSession session) {
    if (_disposed) {
      return;
    }
    var changed = false;
    if (!_tabs.any((tab) => !tab.transient) && session.urls.isNotEmpty) {
      final hadTransientOnly = _tabs.isNotEmpty;
      final restored = <BrowserTab>[
        for (final url in session.urls) _createTab(initialUrl: url),
      ];
      _tabs.insertAll(0, restored);
      if (hadTransientOnly) {
        _activeIndex += restored.length;
      } else {
        _activeIndex = session.activeIndex.clamp(0, _tabs.length - 1);
      }
      changed = true;
    }
    _persistedTabs = session;
    if (changed) {
      _notifyTabsChanged();
    }
  }

  /// Re-points every live persistent and ephemeral tab at [endpoint]. A tab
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
    final ephemeralTabs = List<BrowserTab>.of(_ephemeralTabs.values);
    for (final tab in ephemeralTabs) {
      if (_disposed) break;
      if (_ephemeralTabs[tab.id] != tab) continue;
      try {
        await tab.updateProxy(endpoint);
      } catch (_) {
        // The tab keeps dialing the old address; nothing else to do.
      }
    }
  }

  /// Clears the SOCKS5 proxy on every live persistent and ephemeral tab so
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
    final ephemeralTabs = List<BrowserTab>.of(_ephemeralTabs.values);
    for (final tab in ephemeralTabs) {
      if (_disposed) break;
      if (_ephemeralTabs[tab.id] != tab) continue;
      try {
        await tab.clearProxy();
      } catch (_) {
        // Best-effort clear.
      }
    }
  }

  /// Opens an ephemeral tab (e.g. for an in-terminal Dev Preview) owned by this
  /// workspace so its WebView survives leaving `TerminalPage`. Ephemeral tabs
  /// are excluded from [tabs], [tabCount], and persisted sessions, and are
  /// closed explicitly via [closeEphemeralTab] (or [closeAllTabs] / [dispose]).
  BrowserTab openEphemeralTab({required String url}) {
    final trimmed = url.trim();
    final resolved = trimmed.isEmpty
        ? ''
        : normalizeBrowserUrl(trimmed, knownNodes: _knownNodeNames());
    final tab = BrowserTab(
      id: 'ephemeral-${_tabSeq++}',
      driver: _createDriver(),
      initialUrl: resolved,
    );
    _ephemeralTabs[tab.id] = tab;
    return tab;
  }

  /// Returns the live ephemeral tab with [id], or null if it has been closed
  /// or does not exist.
  BrowserTab? ephemeralTab(String id) => _ephemeralTabs[id];

  /// Closes and disposes the ephemeral tab with [id]. An unknown id is a no-op.
  Future<void> closeEphemeralTab(String id) async {
    final tab = _ephemeralTabs.remove(id);
    if (tab == null) {
      return;
    }
    tab.dispose();
    await _devPreviewViews?.release(id);
  }

  /// Opens a new tab. When [url] is given it is normalized (bare room node
  /// names auto-qualified) and loaded as soon as the tab's web view exists.
  /// The new tab becomes active unless [activate] is false, in which case it
  /// only stays active if it is the first tab. When [transient] is true the tab
  /// is excluded from session persistence and closed by [closeTransientTabs].
  BrowserTab newTab({
    String? url,
    bool activate = true,
    bool transient = false,
  }) {
    final tab = _createTab(transient: transient);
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

  /// Builds a tab wired to this state (its change listener, its
  /// `target="_blank"` hook), seeding [initialUrl] as the tab's address without
  /// loading it — a restored tab's web view loads its own URL when mounted.
  BrowserTab _createTab({String initialUrl = '', bool transient = false}) {
    final tab = BrowserTab(
      id: 'tab-${_tabSeq++}',
      driver: _createDriver(),
      initialUrl: initialUrl,
      transient: transient,
    );
    tab.addListener(_onTabChanged);
    tab.onOpenNewTab = (url) => _openInNewTab(url, transient: tab.transient);
    return tab;
  }

  /// Makes the tab with [id] the active one. Unknown or already-active ids are
  /// ignored.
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

  /// Moves the active tab [delta] positions (e.g. `1` for the next tab, `-1`
  /// for the previous one), clamped to the open range. A no-op — returning
  /// `false` — when fewer than two tabs are open or the active tab is already
  /// at the requested boundary; the return value backs the bottom-bar swipe's
  /// haptic feedback, which only fires when a switch actually happened.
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

  /// Closes the tab with [id]. Closing the active tab falls back to the next
  /// one (or the previous, at the end); closing the last tab leaves the
  /// workspace with no tabs, prompting [BrowserPage] to exit back to the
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
  }

  /// Closes and disposes every transient tab (e.g. tabs opened from terminal
  /// links) except those whose id is in [keepTabIds]. A no-op when no matching
  /// transient tabs are open.
  Future<void> closeTransientTabs({
    Set<String> keepTabIds = const <String>{},
  }) async {
    if (_disposed) {
      return;
    }
    bool shouldClose(BrowserTab tab) =>
        tab.transient && !keepTabIds.contains(tab.id);
    final removed = <BrowserTab>[
      for (final tab in _tabs)
        if (shouldClose(tab)) tab,
    ];
    if (removed.isEmpty) {
      return;
    }
    final currentActive = activeTab;
    final preservedActiveId =
        currentActive != null && !shouldClose(currentActive)
        ? currentActive.id
        : null;
    _tabs.removeWhere(shouldClose);
    for (final tab in removed) {
      tab.removeListener(_onTabChanged);
    }
    if (_tabs.isEmpty) {
      _activeIndex = 0;
    } else if (preservedActiveId != null) {
      final preservedIndex = _tabs.indexWhere(
        (tab) => tab.id == preservedActiveId,
      );
      _activeIndex = preservedIndex == -1
          ? _activeIndex.clamp(0, _tabs.length - 1)
          : preservedIndex;
    } else {
      _activeIndex = _activeIndex.clamp(0, _tabs.length - 1);
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
    for (final tab in removed) {
      tab.dispose();
    }
  }

  /// Closes every persistent tab, and optionally every ephemeral tab when
  /// [includeEphemeral] is true (used when the room is disconnected /
  /// re-enrolled so no web view keeps a stale proxy route).
  Future<void> closeAllTabs({bool includeEphemeral = false}) async {
    final tabs = List<BrowserTab>.of(_tabs);
    final ephemeralTabs = includeEphemeral
        ? List<BrowserTab>.of(_ephemeralTabs.values)
        : const <BrowserTab>[];
    _tabs.clear();
    if (includeEphemeral) {
      _ephemeralTabs.clear();
    }
    _activeIndex = 0;
    _notifyTabsChanged();
    persistTabsIfChanged();
    for (final tab in tabs) {
      tab.removeListener(_onTabChanged);
      tab.dispose();
    }
    for (final tab in ephemeralTabs) {
      tab.dispose();
    }
    if (includeEphemeral) {
      await _devPreviewViews?.releaseAll();
    }
  }

  /// Opens (and activates) a new tab for a `target="_blank"` request.
  void _openInNewTab(String url, {bool transient = false}) {
    if (url.trim().isEmpty) {
      return;
    }
    newTab(url: url, transient: transient);
  }

  void _onTabChanged() {
    if (_disposed) {
      return;
    }
    _notifyTabsChanged();
    persistTabsIfChanged();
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

  /// The tabs as they are persisted: only the non-transient tabs with a
  /// non-empty URL, in order, with [activeIndex] adjusted to the active tab's
  /// new slot (or preserving the previously persisted index while a transient
  /// tab is active).
  BrowserTabSession _tabSession() {
    final urls = <String>[];
    int? activeIndex;
    for (var i = 0; i < _tabs.length; i++) {
      final tab = _tabs[i];
      if (tab.transient) {
        continue;
      }
      final url = tab.url;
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
    final resolvedActiveIndex =
        activeIndex ??
        (activeTab?.transient == true ? (_persistedTabs?.activeIndex ?? 0) : 0);
    return BrowserTabSession(
      urls: urls,
      activeIndex: resolvedActiveIndex.clamp(0, urls.length - 1),
    );
  }

  /// Persists the tab session when it changed. A navigation progress tick with
  /// an unchanged URL yields the same session, so it does not rewrite the store.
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
    for (final tab in _ephemeralTabs.values) {
      tab.dispose();
    }
    _ephemeralTabs.clear();
    _idleProgress.dispose();
    _standalone.dispose();
    super.dispose();
  }
}

import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// One open tab in the room Browser: a web-view driver plus the address the
/// user last submitted, with a live view of the driver's navigation state.
///
/// A tab is a [ChangeNotifier] so the workspace (and the UI) can rebuild when a
/// background tab's navigation state changes; the driver stays the source of
/// truth for everything the platform reports.
class BrowserTab extends ChangeNotifier {
  BrowserTab({
    required this.id,
    required this.driver,
    String initialUrl = '',
    this.transient = false,
  }) : _address = initialUrl {
    driver.navigation.addListener(_onDriverChanged);
    driver.error.addListener(_onDriverChanged);
    _newTabSubscription = driver.openNewTab.listen(_onOpenNewTab);
    _chromeSubscription = driver.chromeCollapsed.listen(_onChromeCollapsed);
  }

  /// The discrete page-zoom factors the `A-` / `A+` controls step through, from
  /// 50% to 200%.
  static const List<double> zoomSteps = <double>[
    0.5,
    0.75,
    0.9,
    1.0,
    1.15,
    1.25,
    1.5,
    1.75,
    2.0,
  ];

  /// The smallest page zoom the tab allows.
  static const double minPageZoom = 0.5;

  /// The largest page zoom the tab allows.
  static const double maxPageZoom = 2.0;

  /// The zoom a reset returns to (the site's natural size).
  static const double defaultPageZoom = 1.0;

  /// A stable id, used as the tab's widget key (so its platform view survives
  /// switches) and by [BrowserWorkspaceController.switchTab] / [closeTab].
  final String id;

  /// The web view behind this tab.
  final BrowserWebViewDriver driver;

  /// Whether this tab is transient (e.g. opened from a terminal link): it
  /// behaves like a normal tab while [BrowserPage] is open, is never persisted
  /// to [BrowserTabSession] storage, and is closed when leaving [BrowserPage].
  final bool transient;

  StreamSubscription<String>? _newTabSubscription;
  StreamSubscription<bool>? _chromeSubscription;

  /// Called with each `target="_blank"` URL this tab's web view asked to open
  /// in a new tab. Set by the owning workspace.
  void Function(String url)? onOpenNewTab;

  /// The last URL the user submitted (or a load error we retried), or the
  /// address a restored tab was seeded with. It backs the address bar before
  /// the web view reports its first navigation.
  String _address;

  BrowserNavigationState? get _navigation => driver.navigation.value;

  /// The current page URL: the web view's reported URL once it has one, else the
  /// last address the user submitted. While the last navigation failed, the
  /// attempted URL is kept — a provisional failure leaves the web view reporting
  /// the *previous* page, and the address bar must not silently revert to it.
  String get url {
    final failure = lastError;
    if (failure != null && failure.url.isNotEmpty) {
      return failure.url;
    }
    final navigation = _navigation;
    if (navigation != null && navigation.url.isNotEmpty) {
      return navigation.url;
    }
    return _address;
  }

  /// The current page title, or `""` before it is known.
  String get title => _navigation?.title ?? '';

  bool get canGoBack => _navigation?.canGoBack ?? false;

  bool get canGoForward => _navigation?.canGoForward ?? false;

  bool get isLoading => _navigation?.isLoading ?? false;

  /// The load progress, 0..1.
  double get progress => _navigation?.progress ?? 0;

  final ValueNotifier<double> _progress = ValueNotifier<double>(0);

  /// The load progress, 0..1, on its own notifier so a navigation-progress tick
  /// updates just the AppBar's progress strip instead of every listener of the
  /// workspace. `notifyListeners()` only fires on a discrete change now.
  ValueListenable<double> get progressListenable => _progress;

  Object? _lastDiscrete;
  BrowserLoadError? _lastError;

  /// The last load failure, or null when the last navigation did not fail.
  BrowserLoadError? get lastError => driver.error.value;

  /// The current page's favicon (a `data:image/` URI), or null. Read when the
  /// page is pinned, so the bookmark carries the icon.
  String? get favicon => driver.favicon.value;

  /// Whether this tab has a page to show (a submitted URL or a navigation the
  /// web view reported), as opposed to its empty new-tab state.
  bool get hasPage =>
      _address.isNotEmpty || (_navigation?.url.isNotEmpty ?? false);

  /// The `estimatedProgress` below which a still-loading document has not
  /// painted its content yet. The page shows the subtle connecting state while
  /// a fresh load is under this mark, so a cold tab never looks frozen.
  static const double connectingProgress = 0.15;

  /// Whether this tab has ever finished loading a page (a navigation state that
  /// reported a URL with `isLoading == false`). Once true, a new load paints
  /// over the page already on screen, so the connecting state is not needed.
  bool _hasRenderedContent = false;

  /// Whether the tab is waiting on a fresh document that has not painted yet:
  /// it is loading, has no failure, has never rendered a page, and its progress
  /// is still early. The page covers the otherwise blank (black) viewport with
  /// a minimal connecting state while this is true.
  bool get isConnecting {
    if (!isLoading || lastError != null || _hasRenderedContent) {
      return false;
    }
    final navigation = _navigation;
    return navigation != null &&
        navigation.url.isNotEmpty &&
        progress < connectingProgress;
  }

  /// The native web-view controller, when the driver is a real
  /// [NativeBrowserController] (i.e. not a test fake). Null means the page
  /// should render its "browsing is unavailable" placeholder instead of a
  /// platform view.
  NativeBrowserController? get nativeController {
    final d = driver;
    return d is NativeBrowserController ? d : null;
  }

  /// Navigates this tab to an already-resolved [url]. A blank URL is a no-op.
  Future<void> navigate(String url) {
    if (url.isEmpty) {
      return Future<void>.value();
    }
    _address = url;
    notifyListeners();
    return driver.loadUrl(url);
  }

  Future<void> goBack() => driver.goBack();

  Future<void> goForward() => driver.goForward();

  Future<void> reload() => driver.reload();

  Future<void> stop() => driver.stopLoading();

  bool _chromeCollapsed = false;

  /// Whether this tab's web view reports the browser chrome should collapse
  /// (the user scrolled down in the page). Always false until the native view
  /// says otherwise; the page forces it back to false on a tab switch.
  bool get chromeCollapsed => _chromeCollapsed;

  /// Expands this tab's chrome again (used when the page forces the bars back,
  /// e.g. on a tab switch).
  void expandChrome() {
    if (!_chromeCollapsed) {
      return;
    }
    _chromeCollapsed = false;
    notifyListeners();
  }

  bool _standalone = false;

  /// Whether this tab is in fullscreen (standalone) mode: the browser header
  /// (the address bar) is hidden so the page gets the height, while the bottom
  /// toolbar stays. Set when a bookmark with `standalone: true` opens, or by
  /// the page-actions `Fullscreen` toggle. Per-tab, so one fullscreen tab does
  /// not affect the others.
  bool get standalone => _standalone;

  /// Enters or leaves this tab's fullscreen (standalone) mode. A no-op (and no
  /// notify) when [value] already matches, so a repeated toggle is cheap.
  void setStandalone(bool value) {
    if (_standalone == value) {
      return;
    }
    _standalone = value;
    notifyListeners();
  }

  double _pageZoom = defaultPageZoom;

  /// This tab's page-zoom factor (1.0 is the site's natural size). Per-tab, so
  /// zooming one tab leaves the others alone.
  double get pageZoom => _pageZoom;

  /// Whether the tab can zoom in further.
  bool get canZoomIn => _pageZoom < maxPageZoom;

  /// Whether the tab can zoom out further.
  bool get canZoomOut => _pageZoom > minPageZoom;

  /// Highlights [query] in this tab's page and reports the active match and the
  /// total. See [BrowserWebViewDriver.findInPage].
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      driver.findInPage(query, forward: forward);

  /// Removes this tab's find-in-page highlights.
  Future<void> clearFindInPage() => driver.clearFindInPage();

  /// Sets this tab's page zoom, clamping to [minPageZoom]..[maxPageZoom]. Flips
  /// the value (and notifies, so the menu reflects it at once) before the web
  /// view applies it. A no-op when the clamped zoom already matches.
  Future<void> setPageZoom(double zoom) {
    final clamped = zoom.clamp(minPageZoom, maxPageZoom);
    if (_pageZoom == clamped) {
      return Future<void>.value();
    }
    _pageZoom = clamped;
    notifyListeners();
    return driver.setPageZoom(clamped);
  }

  /// Steps this tab's zoom up to the next factor. A no-op at the maximum.
  Future<void> zoomIn() {
    for (final step in zoomSteps) {
      if (step > _pageZoom) {
        return setPageZoom(step);
      }
    }
    return Future<void>.value();
  }

  /// Steps this tab's zoom down to the previous factor. A no-op at the minimum.
  Future<void> zoomOut() {
    for (final step in zoomSteps.reversed) {
      if (step < _pageZoom) {
        return setPageZoom(step);
      }
    }
    return Future<void>.value();
  }

  /// Returns this tab to the site's natural zoom (100%).
  Future<void> resetZoom() => setPageZoom(defaultPageZoom);

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() => driver.clearSiteData();

  /// Re-points this tab's web view at [endpoint], after a foreground resume
  /// re-bound the room proxy's loopback listener on a new port. The credentials
  /// are unchanged (the engine mints them once per start).
  Future<void> updateProxy(TunnSocksEndpoint endpoint) => driver.updateProxy(
    host: endpoint.host,
    port: endpoint.port,
    user: endpoint.user,
    password: endpoint.password,
  );

  /// Clears the last load error and re-navigates to the failed URL (or the
  /// current one), so the Retry button recovers a transient failure.
  Future<void> retry() {
    final failure = lastError;
    driver.clearError();
    final target = (failure != null && failure.url.isNotEmpty)
        ? failure.url
        : url;
    if (target.isEmpty) {
      notifyListeners();
      return Future<void>.value();
    }
    _address = target;
    notifyListeners();
    return driver.loadUrl(target);
  }

  void _onDriverChanged() {
    final navigation = _navigation;
    if (navigation != null &&
        !navigation.isLoading &&
        navigation.url.isNotEmpty) {
      // The document finished: keep the connecting state off from now on.
      _hasRenderedContent = true;
    }
    // A navigation tick carries `estimatedProgress`, which changes far more
    // often than anything the page draws: publish it on its own notifier and
    // notify the listeners only when a discrete value moved, or every tick
    // rebuilds the whole page.
    _progress.value = progress;
    final error = driver.error.value;
    final discrete = navigation == null
        ? null
        : (
            navigation.url,
            navigation.title,
            navigation.canGoBack,
            navigation.canGoForward,
            navigation.isLoading,
            // Included so crossing `connectingProgress` still notifies: the body
            // swaps its connecting overlay at that threshold.
            isConnecting,
          );
    if (discrete == _lastDiscrete && error == _lastError) {
      return;
    }
    _lastDiscrete = discrete;
    _lastError = error;
    notifyListeners();
  }

  void _onOpenNewTab(String url) => onOpenNewTab?.call(url);

  void _onChromeCollapsed(bool collapsed) {
    if (_chromeCollapsed == collapsed) {
      return;
    }
    _chromeCollapsed = collapsed;
    notifyListeners();
  }

  @override
  void dispose() {
    _newTabSubscription?.cancel();
    _chromeSubscription?.cancel();
    driver.navigation.removeListener(_onDriverChanged);
    driver.error.removeListener(_onDriverChanged);
    _progress.dispose();
    nativeController?.dispose();
    super.dispose();
  }
}

/// The room-wide Browser workspace: the room's SOCKS5 proxy lifecycle, the
/// bookmarks and recent URLs, and the open tabs.
///
/// It is owned by the room shell (like `TerminalWorkspaceController`) and lives
/// past any single Browser page, so switching back to Room or Terminal keeps
/// every tab's `WKWebView` alive; it is disposed only with the shell.
///
/// The proxy starter, the per-tab driver factory, and the persistence layer are
/// all injectable, so the workspace — and the tests that drive it — run with no
/// platform view, no native engine, and no file store.
class BrowserWorkspaceController extends ChangeNotifier {
  BrowserWorkspaceController({
    required this.startProxy,
    BrowserWebViewDriver Function()? createDriver,
    BrowserStorage? storage,
  })  : _createDriver = createDriver ?? NativeBrowserController.new,
        _storage = storage,
        _maxRecent = storage?.maxRecent ?? defaultBrowserMaxRecent;

  /// Starts (or returns the already-running) room SOCKS5 proxy.
  final Future<TunnSocksEndpoint> Function() startProxy;

  final BrowserWebViewDriver Function() _createDriver;

  /// Where the bookmarks and recents are kept, or null when this workspace does
  /// not persist (a test that only drives tabs).
  final BrowserStorage? _storage;

  final int _maxRecent;
  final List<String> _recent = <String>[];
  final List<BrowserBookmark> _bookmarks = <BrowserBookmark>[];
  bool _storageLoaded = false;
  bool _disposed = false;

  /// The tab session last written (or read) from the storage, so an unchanged
  /// session is not rewritten on every navigation progress tick.
  BrowserTabSession? _persistedTabs;

  final List<BrowserTab> _tabs = <BrowserTab>[];
  final Map<String, BrowserTab> _ephemeralTabs = <String, BrowserTab>{};
  int _activeIndex = 0;
  int _tabSeq = 0;
  List<RoomNode> _nodes = const <RoomNode>[];

  BrowserProxyStatus _status = BrowserProxyStatus.idle;
  TunnSocksEndpoint? _endpoint;
  String? _proxyError;
  int _proxyGeneration = 0;

  /// Whether this workspace has been disposed.
  bool get isDisposed => _disposed;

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
  BrowserTab? get activeTab =>
      _tabs.isEmpty ? null : _tabs[activeIndex];

  /// The index of the active tab into [tabs], always in range.
  int get activeIndex =>
      _tabs.isEmpty ? 0 : _activeIndex.clamp(0, _tabs.length - 1);

  /// The room's nodes, so the address bar can auto-qualify bare node names and
  /// the Browser Hub can list them.
  List<RoomNode> get nodes => List<RoomNode>.unmodifiable(_nodes);

  /// Updates the room's nodes (the page keeps this in step with the room
  /// controller), so node refreshes reach the Browser Hub and the address bar's
  /// node auto-qualification.
  void updateNodes(List<RoomNode> nodes) {
    _nodes = List<RoomNode>.of(nodes);
    notifyListeners();
  }

  Iterable<String> get _knownNodeNames =>
      [for (final node in _nodes) node.name];

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => _status;

  /// The running proxy's loopback endpoint and credentials, or null until it is
  /// ready.
  TunnSocksEndpoint? get endpoint => _endpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => _proxyError;

  /// The message shown when the proxy could not start.
  String get unavailableMessage =>
      _proxyError ?? 'Browsing needs the embedded tunn.sh engine.';

  /// The pinned bookmarks, newest first.
  List<BrowserBookmark> get bookmarks => List<BrowserBookmark>.unmodifiable(
    _bookmarks,
  );

  /// Whether [url] is pinned, so the UI can fill or outline its star.
  bool isBookmarked(String url) =>
      url.isNotEmpty && _bookmarks.any((bookmark) => bookmark.url == url);

  /// The recent URLs, most recent first.
  List<String> get recentUrls => List<String>.unmodifiable(_recent);

  /// Reads the persisted bookmarks, recents and open tabs, once, so they
  /// survive an app restart. A no-op without a storage, or on a second call.
  Future<void> loadPersisted() async {
    final storage = _storage;
    if (storage == null || _storageLoaded) {
      return;
    }
    _storageLoaded = true;
    final bookmarks = await storage.loadBookmarks();
    final recents = await storage.loadRecents();
    final tabs = await storage.loadTabSession();
    if (_disposed) {
      return;
    }
    _bookmarks
      ..clear()
      ..addAll(bookmarks);
    _recent
      ..clear()
      ..addAll(_capacity(recents, _maxRecent));
    // Restore the saved tabs when no persistent tabs are open yet, so a tab the
    // user already opened is never overwritten by the stored session. If only
    // transient tabs exist, insert the restored tabs ahead of them without
    // clobbering the active transient tab.
    if (!_tabs.any((tab) => !tab.transient)) {
      _restoreTabs(tabs);
    }
    _persistedTabs = tabs;
    notifyListeners();
  }

  /// Recreates a tab per saved URL, seeding each tab's address without loading
  /// it: a restored tab's web view is mounted lazily and loads the URL itself,
  /// so a background restore spins up no idle `WKWebView`.
  void _restoreTabs(BrowserTabSession session) {
    if (session.urls.isEmpty) {
      return;
    }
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
  }

  /// Pins [url] (with [title] as its name, falling back to the URL, and
  /// [iconDataUrl] as its icon), or unpins it when it is already pinned. A new
  /// bookmark does not open fullscreen. The in-memory list updates first so the
  /// star flips immediately; the write follows.
  Future<void> toggleBookmark({
    required String url,
    String? title,
    String? iconDataUrl,
  }) async {
    final trimmed = url.trim();
    if (trimmed.isEmpty) {
      return;
    }
    if (isBookmarked(trimmed)) {
      await removeBookmark(trimmed);
      return;
    }
    final label = (title ?? '').trim();
    _bookmarks.insert(
      0,
      BrowserBookmark(
        url: trimmed,
        title: label.isEmpty ? trimmed : label,
        createdAt: DateTime.now(),
        iconDataUrl: iconDataUrl,
      ),
    );
    notifyListeners();
    await _persistBookmarks();
  }

  /// Unpins the bookmark for [url]. An unknown URL is a no-op.
  Future<void> removeBookmark(String url) async {
    final before = _bookmarks.length;
    _bookmarks.removeWhere((bookmark) => bookmark.url == url);
    if (_bookmarks.length == before) {
      return;
    }
    notifyListeners();
    await _persistBookmarks();
  }

  /// Edits the bookmark for [url] in place: its name becomes [title], it opens
  /// [newUrl] (normalized like the address bar), and [standalone] sets whether
  /// it opens fullscreen. The entry keeps its slot, `createdAt` and icon.
  /// [title] falls back to the new URL when blank. An unknown [url] or a blank
  /// [newUrl] is a no-op, and so is an edit that changes nothing, so the store
  /// is not rewritten needlessly. When [newUrl] is already another bookmark's
  /// URL, that duplicate is dropped so URLs stay unique.
  Future<void> updateBookmark(
    String url, {
    required String title,
    required String newUrl,
    required bool standalone,
  }) async {
    final index = _bookmarks.indexWhere((bookmark) => bookmark.url == url);
    if (index == -1) {
      return;
    }
    final resolvedUrl = normalizeBrowserUrl(newUrl, knownNodes: _knownNodeNames);
    if (resolvedUrl.isEmpty) {
      return;
    }
    final name = title.trim();
    final current = _bookmarks[index];
    final updated = current.copyWith(
      url: resolvedUrl,
      title: name.isEmpty ? resolvedUrl : name,
      standalone: standalone,
    );
    if (updated == current) {
      return;
    }
    _bookmarks[index] = updated;
    for (var i = _bookmarks.length - 1; i >= 0; i--) {
      if (i != index && _bookmarks[i].url == resolvedUrl) {
        _bookmarks.removeAt(i);
      }
    }
    notifyListeners();
    await _persistBookmarks();
  }

  /// Opens [bookmark] in the active tab (creating one when none is open, or
  /// always creating a new tab when [inNewTab] is true), applies its
  /// [BrowserBookmark.standalone] flag to that tab, and remembers the URL.
  Future<void> openBookmark(
    BrowserBookmark bookmark, {
    bool inNewTab = false,
  }) async {
    final resolved = normalizeBrowserUrl(
      bookmark.url,
      knownNodes: _knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    final tab = inNewTab ? newTab() : (activeTab ?? newTab());
    tab.setStandalone(bookmark.standalone);
    _remember(resolved);
    await tab.navigate(resolved);
    _persistTabsIfChanged();
  }

  /// Drops [url] from the recents. An unknown URL is a no-op.
  Future<void> removeRecent(String url) async {
    if (!_recent.remove(url)) {
      return;
    }
    notifyListeners();
    await _persistRecents();
  }

  /// Drops every recent URL, keeping the bookmarks.
  Future<void> clearRecents() async {
    if (_recent.isEmpty) {
      return;
    }
    _recent.clear();
    notifyListeners();
    await _persistRecents();
  }

  Future<void> _persistBookmarks() async {
    final storage = _storage;
    if (storage == null) {
      return;
    }
    await storage.saveBookmarks(List<BrowserBookmark>.of(_bookmarks));
  }

  Future<void> _persistRecents() async {
    final storage = _storage;
    if (storage == null) {
      return;
    }
    await storage.saveRecents(List<String>.of(_recent));
  }

  /// Whether the active tab is in fullscreen (standalone) mode. False when no
  /// tab is open. Backs the page hiding the browser header.
  bool get activeStandalone => activeTab?.standalone ?? false;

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

  final ValueNotifier<double> _idleProgress = ValueNotifier<double>(0);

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

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() =>
      activeTab?.clearSiteData() ?? Future<void>.value();

  /// Starts the room's SOCKS5 proxy (once) and records its endpoint. Idempotent
  /// while starting or ready: a second call is a no-op. On failure the status
  /// becomes [BrowserProxyStatus.unavailable] with [unavailableMessage] set.
  Future<void> ensureProxy() async {
    if (_status == BrowserProxyStatus.starting ||
        _status == BrowserProxyStatus.ready) {
      return;
    }
    final generation = ++_proxyGeneration;
    _status = BrowserProxyStatus.starting;
    _proxyError = null;
    notifyListeners();
    try {
      final endpoint = await startProxy();
      if (_disposed || _proxyGeneration != generation) {
        return;
      }
      _endpoint = endpoint;
      _status = BrowserProxyStatus.ready;
    } catch (error) {
      if (_disposed || _proxyGeneration != generation) {
        return;
      }
      _endpoint = null;
      _proxyError = error is AppFailure ? error.toString() : '$error';
      _status = BrowserProxyStatus.unavailable;
    }
    notifyListeners();
  }

  /// Resets cached proxy state back to [BrowserProxyStatus.idle] after the
  /// underlying SOCKS5 proxy is stopped (e.g. on lock or room disconnect), so
  /// the next [ensureProxy] starts a fresh listener instead of reusing a dead
  /// endpoint.
  void resetProxy() {
    _proxyGeneration += 1;
    if (_status == BrowserProxyStatus.idle &&
        _endpoint == null &&
        _proxyError == null) {
      return;
    }
    _status = BrowserProxyStatus.idle;
    _endpoint = null;
    _proxyError = null;
    if (!_disposed) {
      notifyListeners();
    }
  }

  /// Re-points the running proxy's endpoint after a foreground resume re-bound
  /// its loopback listener on a new port: every live tab re-configures its web
  /// view, and a tab opened later picks the new address up from [endpoint]. A
  /// tab whose view cannot re-point keeps its old configuration (the address is
  /// applied when the tab is recreated).
  Future<void> updateProxyEndpoint(TunnSocksEndpoint endpoint) async {
    if (_endpoint == endpoint) {
      return;
    }
    _endpoint = endpoint;
    notifyListeners();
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

  /// Opens an ephemeral tab (e.g. for an in-terminal Dev Preview) owned by this
  /// workspace so its WebView survives leaving `TerminalPage`. Ephemeral tabs
  /// are excluded from [tabs], [tabCount], and persisted sessions, and are
  /// closed explicitly via [closeEphemeralTab] (or [closeAllTabs] / [dispose]).
  BrowserTab openEphemeralTab({required String url}) {
    final trimmed = url.trim();
    final resolved = trimmed.isEmpty
        ? ''
        : normalizeBrowserUrl(trimmed, knownNodes: _knownNodeNames);
    final tab = BrowserTab(
      id: 'ephemeral-${_tabSeq++}',
      driver: _createDriver(),
      initialUrl: resolved,
    );
    _ephemeralTabs[tab.id] = tab;
    unawaited(ensureProxy());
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
          normalizeBrowserUrl(url, knownNodes: _knownNodeNames),
        ),
      );
    }
    notifyListeners();
    _persistTabsIfChanged();
    return tab;
  }

  /// Builds a tab wired to this workspace (its change listener, its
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
    notifyListeners();
    _persistTabsIfChanged();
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
    notifyListeners();
    _persistTabsIfChanged();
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
    notifyListeners();
    _persistTabsIfChanged();
    tab.dispose();
  }

  /// Closes and disposes every transient tab (e.g. tabs opened from terminal
  /// links). A no-op when no transient tabs are open.
  Future<void> closeTransientTabs() async {
    if (_disposed) {
      return;
    }
    final removed = <BrowserTab>[
      for (final tab in _tabs)
        if (tab.transient) tab,
    ];
    if (removed.isEmpty) {
      return;
    }
    final currentActive = activeTab;
    final preservedActiveId =
        currentActive != null && !currentActive.transient
            ? currentActive.id
            : null;
    _tabs.removeWhere((tab) => tab.transient);
    for (final tab in removed) {
      tab.removeListener(_onTabChanged);
    }
    if (_tabs.isEmpty) {
      _activeIndex = 0;
    } else if (preservedActiveId != null) {
      final preservedIndex =
          _tabs.indexWhere((tab) => tab.id == preservedActiveId);
      _activeIndex = preservedIndex == -1
          ? _activeIndex.clamp(0, _tabs.length - 1)
          : preservedIndex;
    } else {
      _activeIndex = _activeIndex.clamp(0, _tabs.length - 1);
    }
    notifyListeners();
    _persistTabsIfChanged();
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
    notifyListeners();
    _persistTabsIfChanged();
    for (final tab in tabs) {
      tab.removeListener(_onTabChanged);
      tab.dispose();
    }
    for (final tab in ephemeralTabs) {
      tab.dispose();
    }
  }

  /// Reopens a just-closed tab: inserts a fresh tab at [index] (clamped into the
  /// current range, or appended when omitted), navigates it to [url] when that
  /// is non-empty, and persists the session. The reopened tab becomes active
  /// unless [activate] is false, in which case the previously active tab keeps
  /// focus (its index shifts if the insert landed at or before it). Backs the
  /// tab switcher's `Undo` action.
  BrowserTab reopenTab({
    required String url,
    int? index,
    bool activate = true,
  }) {
    final tab = _createTab();
    final target = index == null ? _tabs.length : index.clamp(0, _tabs.length);
    _tabs.insert(target, tab);
    if (activate || _tabs.length == 1) {
      _activeIndex = target;
    } else if (target <= _activeIndex) {
      _activeIndex += 1;
    }
    if (url.trim().isNotEmpty) {
      unawaited(
        tab.navigate(normalizeBrowserUrl(url, knownNodes: _knownNodeNames)),
      );
    }
    notifyListeners();
    _persistTabsIfChanged();
    return tab;
  }

  /// Normalizes [input] (auto-qualifying a bare room node name), navigates the
  /// active tab to it — creating a tab when none is open, or always creating a
  /// new tab when [inNewTab] is true — and remembers the resolved URL. A blank
  /// input is ignored.
  Future<void> openUrl(String input, {bool inNewTab = false}) async {
    final resolved = normalizeBrowserUrl(input, knownNodes: _knownNodeNames);
    if (resolved.isEmpty) {
      return;
    }
    final tab = inNewTab ? newTab() : (activeTab ?? newTab());
    _remember(resolved);
    await tab.navigate(resolved);
    _persistTabsIfChanged();
  }

  /// Opens (and activates) a new tab for a `target="_blank"` request.
  void _openInNewTab(String url, {bool transient = false}) {
    if (url.trim().isEmpty) {
      return;
    }
    newTab(url: url, transient: transient);
  }

  void _onTabChanged() {
    notifyListeners();
    _persistTabsIfChanged();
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
  void _persistTabsIfChanged() {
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

  /// Remembers [url] as the most recent, de-duplicating and capping the list,
  /// then persists it.
  void _remember(String url) {
    _recent.remove(url);
    _recent.insert(0, url);
    if (_recent.length > _maxRecent) {
      _recent.removeRange(_maxRecent, _recent.length);
    }
    unawaited(_persistRecents());
  }

  static List<String> _capacity(List<String> urls, int max) {
    final result = <String>[];
    for (final url in urls) {
      if (!result.contains(url)) {
        result.add(url);
      }
      if (result.length == max) {
        break;
      }
    }
    return result;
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
    super.dispose();
  }
}

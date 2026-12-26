import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_coordinator.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/terminal/domain/terminal_inline_comment.dart';

export 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
export 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
export 'package:tunn_app/features/browser/presentation/browser_tab.dart';
export 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';

/// The room-wide Browser workspace: the room's SOCKS5 proxy lifecycle, the
/// bookmarks and recent URLs, and the open tabs.
///
/// It is owned by the room shell (like `TerminalWorkspaceController`) and lives
/// past any single Browser page, so switching back to Room or Terminal keeps
/// every tab's `WKWebView` alive; it is disposed only with the shell.
///
/// State is split into three independent [ChangeNotifier] sub-states by change
/// frequency — [proxyState], [tabState], and [libraryState] — so widgets can
/// subscribe narrowly without rebuilding unrelated subtrees. Coarse listeners
/// attached directly to [BrowserWorkspaceController] still receive forwarded
/// notifications from all three sub-states.
///
/// The proxy starter, the per-tab driver factory, and the persistence layer are
/// all injectable, so the workspace — and the tests that drive it — run with no
/// platform view, no native engine, and no file store.
class BrowserWorkspaceController extends ChangeNotifier {
  factory BrowserWorkspaceController({
    required Future<TunnSocksEndpoint> Function() startProxy,
    BrowserSocksProxy? socksProxy,
    SystemVpnService? systemVpn,
    SystemVpnStartConfig? Function(String exitNode)? buildVpnStartConfig,
    BrowserWebViewDriver Function()? createDriver,
    BrowserStorage? storage,
    DevPreviewViewPool? devPreviewViews,
  }) {
    final proxyState = BrowserProxyState(startProxy: startProxy);
    final libraryState = BrowserLibraryState(storage: storage);
    final tabState = BrowserTabState(
      createDriver: createDriver,
      storage: storage,
      knownNodeNames: () => libraryState.knownNodeNames,
      devPreviewViews: devPreviewViews,
    );
    final exitCoordinator = ExitNetworkCoordinator(
      proxyState: proxyState,
      tabState: tabState,
      libraryState: libraryState,
      storage: storage,
      socksProxy: socksProxy,
      systemVpn: systemVpn,
      buildVpnStartConfig: buildVpnStartConfig,
    );
    return BrowserWorkspaceController._(
      storage: storage,
      proxyState: proxyState,
      tabState: tabState,
      libraryState: libraryState,
      exitCoordinator: exitCoordinator,
    );
  }

  BrowserWorkspaceController._({
    required this._storage,
    required this.proxyState,
    required this.tabState,
    required this.libraryState,
    required this._exitCoordinator,
    bool ownsSubStates = true,
  }) : _ownsSubStates = ownsSubStates {
    proxyState.addListener(_forwardSubState);
    tabState.addListener(_forwardSubState);
    libraryState.addListener(_forwardSubState);
  }

  /// Creates a lightweight workspace view scoped strictly to [nodeId]'s
  /// isolated TUI floating tabs while sharing [proxyState], [libraryState],
  /// Host-rewrite overrides, and [devPreviewViews] with this workspace.
  /// Disposing the returned view detaches only its own listeners and never
  /// disposes the parent workspace or any tabs.
  BrowserWorkspaceController scopedForFloatingNode(String nodeId) {
    return BrowserWorkspaceController._(
      storage: _storage,
      proxyState: proxyState,
      tabState: tabState.scopedForFloatingNode(nodeId),
      libraryState: libraryState,
      exitCoordinator: _exitCoordinator,
      ownsSubStates: false,
    );
  }

  /// SOCKS5 proxy lifecycle state (`status`, `endpoint`, `proxyError`).
  final BrowserProxyState proxyState;

  /// Open-tab, active-tab, and session-persistence state.
  final BrowserTabState tabState;

  /// Bookmarks, recent URLs, and room-node state.
  final BrowserLibraryState libraryState;

  /// Where the bookmarks, recents, and tab session are persisted, or null when
  /// this workspace does not persist (a test that only drives tabs).
  final BrowserStorage? _storage;

  final ExitNetworkCoordinator _exitCoordinator;
  final bool _ownsSubStates;

  bool _storageLoaded = false;
  bool _disposed = false;

  /// Starts (or returns the already-running) room SOCKS5 proxy.
  Future<TunnSocksEndpoint> Function() get startProxy => proxyState.startProxy;

  /// Whether this workspace has been disposed.
  bool get isDisposed => _disposed;

  /// The global keep-alive pool for in-terminal Dev Preview views, if wired.
  DevPreviewViewPool? get devPreviewViews => tabState.devPreviewViews;

  /// The open tabs, in order.
  List<BrowserTab> get tabs => tabState.tabs;

  /// How many persistent tabs are open.
  int get tabCount => tabState.tabCount;

  bool get hasTabs => tabState.hasTabs;

  /// The tab the page is showing, or null when no tab is open.
  BrowserTab? get activeTab => tabState.activeTab;

  /// Returns the open tab with [id], or null if no tab with [id] is open.
  BrowserTab? tabById(String id) => tabState.tabById(id);

  /// The index of the active tab into [tabs], always in range.
  int get activeIndex => tabState.activeIndex;

  /// The room's nodes, so the address bar can auto-qualify bare node names and
  /// the Browser Hub can list them.
  List<RoomNode> get nodes => libraryState.nodes;

  /// Updates the room's nodes (the page keeps this in step with the room
  /// controller), so node refreshes reach the Browser Hub and the address bar's
  /// node auto-qualification. If the currently selected exit node was removed
  /// from the room or its pinned host key rotated/emptied, clears the exit
  /// selection cleanly to match Go's `socks.Server.UpdateNodes`.
  void updateNodes(List<RoomNode> nodes) {
    libraryState.updateNodes(nodes);
    _exitCoordinator.onNodesUpdated(nodes);
  }

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => proxyState.status;

  /// The running proxy's loopback endpoint, or null until it is ready.
  TunnSocksEndpoint? get endpoint => proxyState.endpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => proxyState.proxyError;

  /// The message shown when the proxy could not start.
  String get unavailableMessage => proxyState.unavailableMessage;

  /// The currently selected exit node name, or null when Direct (Off).
  String? get exitNodeName => proxyState.exitNodeName;

  /// The current exit-node connection status.
  BrowserExitStatus get exitStatus => proxyState.exitStatus;

  /// The active exit routing policy (`""` for all, `"bypass:<code>"`, or
  /// `"only:<code>"`).
  String get exitRoute => proxyState.exitRoute;

  /// Whether System VPN (TUN) mode is enabled.
  bool get vpnModeEnabled => proxyState.vpnModeEnabled;

  /// Current OS-level System VPN tunnel status.
  SystemVpnStatus get vpnStatus => proxyState.vpnStatus;

  /// Whether the OS VPN profile has been installed.
  bool get vpnProfileInstalled => proxyState.vpnProfileInstalled;

  /// Whether the user explicitly denied the OS VPN profile install prompt.
  bool get vpnPermissionDenied => proxyState.vpnPermissionDenied;

  /// Whether a System VPN profile installation or transition is in flight.
  bool get vpnBusy => proxyState.vpnBusy;

  /// The last System VPN startup or disconnect error, or null.
  String? get vpnLastError => proxyState.vpnLastError;

  /// Whether System VPN is actively running (including in Direct mode).
  bool get isSystemVpnActive => proxyState.isSystemVpnActive;

  /// Updates the System VPN mode flag synchronously (used by UI-only tests).
  void setVpnModeEnabled(bool enabled) =>
      _exitCoordinator.setVpnModeEnabled(enabled);

  /// Marks the OS VPN profile as installed.
  void markVpnProfileInstalled() => proxyState.markVpnProfileInstalled();

  /// Updates the VPN permission-denied flag.
  void setVpnPermissionDenied(bool denied) =>
      proxyState.setVpnPermissionDenied(denied);

  /// Toggles System VPN (TUN) mode ON or OFF, installing the OS VPN profile if
  /// needed, switching active exit routing between SOCKS and System VPN, and
  /// persisting the preference.
  ///
  /// Returns `null` on success (or user-cancelled permission denial, which sets
  /// [vpnPermissionDenied] to `true`), or an error message on failure.
  Future<String?> toggleVpnMode(bool enabled) =>
      _exitCoordinator.toggleVpnMode(enabled);

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() => _exitCoordinator.stopSystemVpn();

  /// Updates the exit routing policy, pushes it to the running SOCKS5 proxy
  /// and/or active System VPN, and persists it to storage.
  void setExitRoute(String route) => _exitCoordinator.setExitRoute(route);

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty.
  ///
  /// When a live SOCKS5 proxy is attached and running, invokes
  /// [BrowserSocksProxy.setExitAsync] off the UI isolate with a monotonic
  /// generation guard so stale out-of-order completions are ignored. Returns
  /// `null` on success, or an error message string if the proxy failed to
  /// dial the exit node (in which case exit is cleared to Off).
  Future<String?> selectExitNode(String? nodeName) =>
      _exitCoordinator.selectExitNode(nodeName);

  /// Re-applies any selected SOCKS exit node to the running proxy (e.g. after
  /// [SocksSyncCoordinator] restarts the proxy), clearing the selection to Off
  /// if applying fails.
  Future<String?> syncExitNodeToProxy({BrowserSocksProxy? socksProxy}) =>
      _exitCoordinator.syncExitNodeToProxy(socksProxy: socksProxy);

  /// Clears any selected exit node back to [BrowserExitStatus.off].
  void clearExitSelection() => _exitCoordinator.clearExitSelection();

  /// The pinned bookmarks, newest first.
  List<BrowserBookmark> get bookmarks => libraryState.bookmarks;

  /// Whether [url] is pinned, so the UI can fill or outline its star.
  bool isBookmarked(String url) => libraryState.isBookmarked(url);

  /// The recent URLs, most recent first.
  List<String> get recentUrls => libraryState.recentUrls;

  /// Reads the persisted bookmarks, recents, open tabs, and Host-rewrite
  /// overrides, once, so they survive an app restart. A no-op without a
  /// storage, or on a second call.
  Future<void> loadPersisted() async {
    final storage = _storage;
    if (storage == null || _storageLoaded) {
      return;
    }
    _storageLoaded = true;
    final bookmarks = await storage.loadBookmarks();
    final recents = await storage.loadRecents();
    final tabs = await storage.loadTabSession();
    final rewriteHosts = await storage.loadRewriteHosts();
    final exitRoute = await storage.loadExitRoute();
    final vpnModeEnabled = await storage.loadVpnModeEnabled();
    if (_disposed) {
      return;
    }
    libraryState.applyLoaded(bookmarks: bookmarks, recents: recents);
    tabState.restoreTabs(tabs);
    tabState.hydrateRewriteHostOverrides(rewriteHosts);
    _exitCoordinator.hydratePersisted(
      exitRoute: exitRoute,
      vpnModeEnabled: vpnModeEnabled,
    );
  }

  /// Pins [url] (with [title] as its name, falling back to the URL, and
  /// [iconDataUrl] as its icon), or unpins it when it is already pinned. A new
  /// bookmark does not open fullscreen. The in-memory list updates first so the
  /// star flips immediately; the write follows.
  Future<void> toggleBookmark({
    required String url,
    String? title,
    String? iconDataUrl,
  }) => libraryState.toggleBookmark(
    url: url,
    title: title,
    iconDataUrl: iconDataUrl,
  );

  /// Unpins the bookmark for [url]. An unknown URL is a no-op.
  Future<void> removeBookmark(String url) => libraryState.removeBookmark(url);

  /// Edits the bookmark for [url] in place.
  Future<void> updateBookmark(
    String url, {
    required String title,
    required String newUrl,
    required bool standalone,
  }) => libraryState.updateBookmark(
    url,
    title: title,
    newUrl: newUrl,
    standalone: standalone,
  );

  /// Opens [bookmark] in the active tab (creating one when none is open, or
  /// always creating a new tab when [inNewTab] is true), applies its
  /// [BrowserBookmark.standalone] flag to that tab, and remembers the URL.
  Future<void> openBookmark(
    BrowserBookmark bookmark, {
    bool inNewTab = false,
  }) async {
    final resolved = normalizeBrowserUrl(
      bookmark.url,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    final tab = inNewTab
        ? tabState.newTab()
        : (tabState.activeTab ?? tabState.newTab());
    tab.setStandalone(bookmark.standalone);
    libraryState.remember(resolved);
    await tab.navigate(resolved);
    tabState.persistTabsIfChanged();
  }

  /// Drops [url] from the recents. An unknown URL is a no-op.
  Future<void> removeRecent(String url) => libraryState.removeRecent(url);

  /// Drops every recent URL, keeping the bookmarks.
  Future<void> clearRecents() => libraryState.clearRecents();

  /// Whether the active tab is in fullscreen (standalone) mode. False when no
  /// tab is open. Backs the page hiding the browser header.
  bool get activeStandalone => tabState.activeStandalone;

  /// Enters or leaves the active tab's fullscreen (standalone) mode. A no-op
  /// with no tab open.
  void setStandalone(bool value) => tabState.setStandalone(value);

  /// Whether Comment mode is enabled on the active tab.
  bool get activeCommentMode => tabState.activeCommentMode;

  /// Enables or disables Comment mode on the active tab.
  void setCommentMode(bool value) => tabState.setCommentMode(value);

  /// The active tab's URL, or `""` when no tab is open.
  String get url => tabState.url;

  /// The active tab's title, or `""`.
  String get title => tabState.title;

  bool get canGoBack => tabState.canGoBack;

  bool get canGoForward => tabState.canGoForward;

  bool get isLoading => tabState.isLoading;

  /// The active tab's load progress, 0..1.
  double get progress => tabState.progress;

  /// The active tab's load progress on its own notifier, so a progress tick
  /// updates only the AppBar's progress strip. Falls back to a constant zero
  /// while no tab is open.
  ValueListenable<double> get progressListenable => tabState.progressListenable;

  /// The active tab's last load failure, or null.
  BrowserLoadError? get lastError => tabState.lastError;

  /// Whether the active tab has a page to show.
  bool get hasPage => tabState.hasPage;

  /// The active tab's native controller, when it has one.
  NativeBrowserController? get nativeController => tabState.nativeController;

  /// Whether the active tab's web view reports the browser chrome should
  /// collapse (the user scrolled down). False when no tab is open.
  bool get chromeCollapsed => tabState.chromeCollapsed;

  /// Expands the active tab's chrome again, e.g. when the page forces the bars
  /// back on a tab switch or a tap on the reveal strip.
  void expandChrome() => tabState.expandChrome();

  /// The active tab's page-zoom factor, or 1.0 when no tab is open. Backs the
  /// page-actions menu's `A- / 100% / A+` controls.
  double get pageZoom => tabState.pageZoom;

  /// Whether the active tab can zoom in further. False with no tab open.
  bool get canZoomIn => tabState.canZoomIn;

  /// Whether the active tab can zoom out further. False with no tab open.
  bool get canZoomOut => tabState.canZoomOut;

  /// Sets the active tab's page zoom. A no-op with no tab open.
  Future<void> setPageZoom(double zoom) => tabState.setPageZoom(zoom);

  /// Steps the active tab's zoom up. A no-op with no tab open.
  Future<void> zoomIn() => tabState.zoomIn();

  /// Steps the active tab's zoom down. A no-op with no tab open.
  Future<void> zoomOut() => tabState.zoomOut();

  /// Returns the active tab to 100% zoom. A no-op with no tab open.
  Future<void> resetZoom() => tabState.resetZoom();

  /// Finds [query] in the active tab's page. A no-op returning
  /// [BrowserFindResult.none] with no tab open.
  Future<BrowserFindResult> findInPage(String query, {bool forward = true}) =>
      tabState.findInPage(query, forward: forward);

  /// Removes the active tab's find-in-page highlights.
  Future<void> clearFindInPage() => tabState.clearFindInPage();

  /// Sorted list of `<host>:<port>` origins that currently rewrite `Host` to
  /// `localhost` in the SOCKS5 proxy.
  List<String> get effectiveRewriteHostOrigins =>
      tabState.effectiveRewriteHostOrigins;

  /// Sorted map of all known `<host>:<port>` Host-rewrite origins (explicit
  /// overrides plus active Dev Preview defaults) to their current enabled
  /// state.
  Map<String, bool> get rewriteHostOrigins => tabState.rewriteHostOrigins;

  /// Sets an explicit Host-rewrite override for a `<host>:<port>` [origin]
  /// (e.g. `mac-studio.tunn:3000`), syncs the running SOCKS5 proxy, and
  /// persists overrides.
  bool? setRewriteHostForOrigin(String origin, bool enabled) =>
      setRewriteHostForUrl('http://$origin', enabled);

  /// Whether "Rewrite Host to localhost" is enabled for [url]'s origin.
  /// Always `false` unless [url] is a supported `http://*.tunn` URL and either
  /// an explicit override is `true` or the origin is an active Dev Preview
  /// origin without an explicit override.
  bool rewriteHostEnabledForUrl(String url) =>
      tabState.rewriteHostEnabledForUrl(url);

  /// Registers [url] as an active loopback dev-server origin (defaulting Host
  /// rewriting to ON unless an explicit user override exists), syncs the
  /// running SOCKS5 proxy, and returns the effective Host-rewrite boolean.
  bool registerDevPreviewOrigin(String url) {
    final enabled = tabState.registerDevPreviewOrigin(url);
    _exitCoordinator.syncRewriteHostsToProxy();
    return enabled;
  }

  /// Sets an explicit Host-rewrite override for [url]'s origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns [enabled] (or
  /// `null` if [url] is not a supported `http://*.tunn` URL).
  bool? setRewriteHostForUrl(String url, bool enabled) {
    final next = tabState.setRewriteHostForUrl(url, enabled);
    if (next != null) {
      _exitCoordinator.syncRewriteHostsToProxy();
      final storage = _storage;
      if (storage != null) {
        unawaited(storage.saveRewriteHosts(tabState.rewriteHostOverrides));
      }
    }
    return next;
  }

  /// Whether the active page currently has Host rewriting enabled.
  bool get activeRewriteHost => tabState.activeRewriteHost;

  /// Flips the Host-rewrite flag for the active page's origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns the new boolean
  /// state. Returns `null` (no-op) if the active URL is not a supported
  /// `http://*.tunn` URL.
  bool? toggleRewriteHostForActivePage() {
    final next = tabState.toggleRewriteHostForActivePage();
    if (next != null) {
      _exitCoordinator.syncRewriteHostsToProxy();
      final storage = _storage;
      if (storage != null) {
        unawaited(storage.saveRewriteHosts(tabState.rewriteHostOverrides));
      }
    }
    return next;
  }

  /// Reloads the active tab. A no-op with no tab open.
  Future<void> reload() => tabState.reload();

  /// Clears every site's cookies, cache, and local storage.
  Future<void> clearSiteData() => tabState.clearSiteData();

  /// Starts the room's SOCKS5 proxy (once), records its endpoint, pushes the
  /// effective Host-rewrite origin set, and applies any selected exit node to
  /// the running proxy.
  Future<void> ensureProxy() => _exitCoordinator.ensureProxy();

  /// Resets cached proxy state back to [BrowserProxyStatus.idle].
  void resetProxy() => proxyState.resetProxy();

  /// Re-points the running proxy's endpoint after a foreground resume re-bound
  /// its loopback listener on a new port: every live tab re-configures its web
  /// view, and a tab opened later picks the new address up from [endpoint].
  Future<void> updateProxyEndpoint(TunnSocksEndpoint endpoint) async {
    if (!proxyState.updateEndpoint(endpoint)) {
      return;
    }
    // Keep the cached endpoint updated for when System VPN stops, but do not
    // re-apply a SOCKS5 proxy onto open tabs while System VPN is active.
    if (proxyState.isSystemVpnActive) {
      return;
    }
    await tabState.updateProxyOnTabs(endpoint);
  }

  /// Total number of isolated TUI floating tabs alive across all nodes.
  int get floatingTabCount => tabState.floatingTabCount;

  /// Open isolated TUI floating tabs for [nodeId], in order.
  List<BrowserTab> floatingTabsForNode(String nodeId) =>
      tabState.floatingTabsForNode(nodeId);

  /// Active isolated TUI floating tab for [nodeId], or null when none are open.
  BrowserTab? activeFloatingTabForNode(String nodeId) =>
      tabState.activeFloatingTabForNode(nodeId);

  /// Returns the live isolated TUI floating tab with [id], or null.
  BrowserTab? floatingTabById(String id) => tabState.floatingTabById(id);

  /// Opens a new isolated TUI floating tab for [nodeId].
  BrowserTab openFloatingTab({
    required String nodeId,
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) => tabState.openFloatingTab(
    nodeId: nodeId,
    url: url,
    activate: activate,
    commentModeEnabled: commentModeEnabled,
    initialComments: initialComments,
  );

  /// Activates the isolated TUI floating tab [id] inside [nodeId]'s scope.
  void switchFloatingTab(String nodeId, String id) =>
      tabState.switchFloatingTab(nodeId, id);

  /// Moves [nodeId]'s active isolated TUI floating tab by [delta].
  bool switchAdjacentFloatingTab(String nodeId, int delta) =>
      tabState.switchAdjacentFloatingTab(nodeId, delta);

  /// Closes and disposes the isolated TUI floating tab [id].
  Future<void> closeFloatingTab(String id) => tabState.closeFloatingTab(id);

  /// Closes every floating tab on [nodeId] whose id is not in [keepTabIds].
  Future<void> closeUnfloatedTabsForNode(
    String nodeId, {
    Set<String> keepTabIds = const <String>{},
  }) => tabState.closeUnfloatedTabsForNode(nodeId, keepTabIds: keepTabIds);

  /// Closes every floating tab on [nodeId].
  Future<void> closeAllFloatingTabsForNode(String nodeId) =>
      tabState.closeAllFloatingTabsForNode(nodeId);

  /// Opens a new tab in this workspace's active tab scope.
  BrowserTab newTab({
    String? url,
    bool activate = true,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) => tabState.newTab(
    url: url,
    activate: activate,
    commentModeEnabled: commentModeEnabled,
    initialComments: initialComments,
  );

  /// Makes the tab with [id] the active one.
  void switchTab(String id) => tabState.switchTab(id);

  /// Moves the active tab [delta] positions.
  bool switchAdjacentTab(int delta) => tabState.switchAdjacentTab(delta);

  /// Closes the tab with [id].
  Future<void> closeTab(String id) => tabState.closeTab(id);

  /// Closes every open tab in the main Room/Inbox scope, and optionally every
  /// isolated TUI floating tab when [includeFloating] is true.
  Future<void> closeAllTabs({bool includeFloating = false}) =>
      tabState.closeAllTabs(includeFloating: includeFloating);

  /// Normalizes [input] (auto-qualifying a bare room node name), navigates the
  /// active tab to it — creating a tab when none is open, or always creating a
  /// new tab when [inNewTab] is true — and remembers the resolved URL. A blank
  /// input is ignored.
  Future<void> openUrl(String input, {bool inNewTab = false}) async {
    final resolved = normalizeBrowserUrl(
      input,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    final tab = inNewTab
        ? tabState.newTab()
        : (tabState.activeTab ?? tabState.newTab());
    libraryState.remember(resolved);
    await tab.navigate(resolved);
    tabState.persistTabsIfChanged();
  }

  void _forwardSubState() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    if (_disposed) {
      return;
    }
    _disposed = true;
    proxyState.removeListener(_forwardSubState);
    tabState.removeListener(_forwardSubState);
    libraryState.removeListener(_forwardSubState);
    if (_ownsSubStates) {
      _exitCoordinator.dispose();
      proxyState.dispose();
      tabState.dispose();
      libraryState.dispose();
    } else {
      tabState.dispose();
    }
    super.dispose();
  }
}

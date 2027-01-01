import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/browser_view_pool.dart';
import 'package:tunn_app/core/domain/inline_comment.dart';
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
import 'package:tunn_app/features/room/presentation/room_controller.dart';

export 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
export 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
export 'package:tunn_app/features/browser/presentation/browser_tab.dart';
export 'package:tunn_app/features/browser/presentation/browser_tab_scope.dart';
export 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';

/// The room-wide Browser workspace: the room's SOCKS5 proxy & System VPN
/// lifecycle, the bookmarks and recent URLs, and the open tabs.
///
/// It is owned by the composition root (like `TerminalWorkspaceController`) and
/// lives past any single Browser page, so switching back to Room or Terminal
/// keeps every tab's `WKWebView` alive; it is disposed only with the app
/// dependencies.
///
/// State is split into three independent [ChangeNotifier] sub-states by change
/// frequency — [proxyState], [tabState], and [libraryState] — so widgets can
/// subscribe narrowly without rebuilding unrelated subtrees. Coarse listeners
/// attached directly to [BrowserWorkspaceController] still receive forwarded
/// notifications from all three sub-states.
///
/// All runtime `BrowserSocksProxy` and `SystemVpnService` mutations are owned
/// exclusively by the internal [ExitNetworkCoordinator].
class BrowserWorkspaceController extends ChangeNotifier {
  factory BrowserWorkspaceController({
    RoomController? roomController,
    String relayHostKey = '',
    BrowserSocksProxy? socksProxy,
    SystemVpnService? systemVpn,
    Future<TunnSocksEndpoint> Function()? startProxy,
    SystemVpnStartConfig? Function(String exitNode)? buildVpnStartConfig,
    BrowserWebViewDriver Function()? createDriver,
    BrowserStorage? storage,
    BrowserViewPool? browserViews,
  }) {
    final proxyState = BrowserProxyState();
    final libraryState = BrowserLibraryState(storage: storage);
    final rootTabState = BrowserTabState(
      createDriver: createDriver,
      storage: storage,
      knownNodeNames: () => libraryState.knownNodeNames,
      browserViews: browserViews,
    );
    final exitCoordinator = ExitNetworkCoordinator(
      proxyState: proxyState,
      tabState: rootTabState,
      libraryState: libraryState,
      roomController: roomController,
      relayHostKey: relayHostKey,
      storage: storage,
      socksProxy: socksProxy,
      systemVpn: systemVpn,
      startProxy: startProxy,
      buildVpnStartConfig: buildVpnStartConfig,
    );
    return BrowserWorkspaceController._(
      storage: storage,
      proxyState: proxyState,
      tabState: rootTabState,
      rootTabState: rootTabState,
      libraryState: libraryState,
      exitCoordinator: exitCoordinator,
    );
  }

  BrowserWorkspaceController._({
    required this._storage,
    required this.proxyState,
    required this.tabState,
    required this.rootTabState,
    required this.libraryState,
    required this._exitCoordinator,
    this._ownsSubStates = true,
  }) {
    proxyState.addListener(_forwardSubState);
    tabState.addListener(_forwardSubState);
    libraryState.addListener(_forwardSubState);
  }

  /// Creates a lightweight workspace view scoped strictly to [nodeId]'s
  /// isolated TUI floating tabs while sharing [proxyState], [libraryState],
  /// Host-rewrite overrides, and `browserViews` with this workspace.
  /// Disposing the returned view detaches only its own listeners and never
  /// disposes the parent workspace or any tabs.
  BrowserWorkspaceController scopedForFloatingNode(String nodeId) {
    return BrowserWorkspaceController._(
      storage: _storage,
      proxyState: proxyState,
      tabState: rootTabState.scopedForFloatingNode(nodeId),
      rootTabState: rootTabState,
      libraryState: libraryState,
      exitCoordinator: _exitCoordinator,
      ownsSubStates: false,
    );
  }

  /// SOCKS5 proxy and System VPN lifecycle state.
  final BrowserProxyState proxyState;

  /// Active tab scope (`BrowserTabState` for Room/Inbox, or a node-scoped
  /// floating view when created via [scopedForFloatingNode]).
  final BrowserTabScope tabState;

  /// Root tab state owning both Room/Inbox tabs and isolated per-node floating
  /// tabs.
  final BrowserTabState rootTabState;

  /// Bookmarks, recent URLs, and room-node state.
  final BrowserLibraryState libraryState;

  final BrowserStorage? _storage;
  final ExitNetworkCoordinator _exitCoordinator;
  final bool _ownsSubStates;

  bool _storageLoaded = false;
  bool _disposed = false;

  /// Whether this workspace has been disposed.
  bool get isDisposed => _disposed;

  /// The open tabs in the active scope, in order.
  List<BrowserTab> get tabs => tabState.tabs;

  /// How many tabs are open in the active scope.
  int get tabCount => tabState.tabCount;

  /// Whether at least one tab is open in the active scope.
  bool get hasTabs => tabState.hasTabs;

  /// The active tab in this scope, or null when no tab is open.
  BrowserTab? get activeTab => tabState.activeTab;

  /// Returns the open tab with [id] in this scope, or null if absent.
  BrowserTab? tabById(String id) => tabState.tabById(id);

  /// The index of the active tab into [tabs], always in range.
  int get activeIndex => tabState.activeIndex;

  /// The active tab's URL, or `""` when no tab is open.
  String get url => tabState.url;

  /// The active tab's title, or `""`.
  String get title => tabState.title;

  /// The room's nodes, so the address bar can auto-qualify bare node names and
  /// the Browser Hub can list them.
  List<RoomNode> get nodes => libraryState.nodes;

  /// Updates the room's nodes and reconciles exit-node pinning.
  void updateNodes(List<RoomNode> nodes) {
    libraryState.updateNodes(nodes);
    _exitCoordinator.onNodesUpdated(nodes);
  }

  /// Synchronizes room target, nodes, SOCKS5 proxy, and System VPN state with
  /// the configured `RoomController`.
  void syncRoom() => _exitCoordinator.syncRoom();

  /// Updates the room controller, SOCKS5 proxy, or relay host-key override on
  /// the underlying network coordinator.
  void updateNetworkConfig({
    RoomController? roomController,
    BrowserSocksProxy? socksProxy,
    bool updateSocksProxy = false,
    String? relayHostKey,
  }) => _exitCoordinator.updateNetworkConfig(
    roomController: roomController,
    socksProxy: socksProxy,
    updateSocksProxy: updateSocksProxy,
    relayHostKey: relayHostKey,
  );

  /// Builds the [SystemVpnStartConfig] for [exitNode] using the current room
  /// target, nodes, routing policy, and effective Host-rewrite origins.
  SystemVpnStartConfig? buildVpnStartConfig(String exitNode) =>
      _exitCoordinator.buildVpnStartConfig(exitNode);

  /// Stops the SOCKS5 proxy (if running) and resets cached proxy state so a
  /// future open starts a fresh listener cleanly.
  void stopSocksProxy() => _exitCoordinator.stopSocksProxy();

  /// Single unified teardown when leaving a room: stops the SOCKS5 proxy,
  /// stops any active System VPN, clears room nodes, and closes all tabs.
  void teardownRoom() => _exitCoordinator.teardownRoom();

  /// Triggers an off-UI-thread probe-first SOCKS5 proxy resume if running,
  /// returning `true` iff a background resume was launched. Directly updates
  /// [proxyState] and open tabs only if the loopback port rebounds while
  /// [isStillCurrent] is true.
  bool resumeSocksProxyInBackground({
    required bool Function() isStillCurrent,
  }) => _exitCoordinator.resumeSocksProxyInBackground(
    isStillCurrent: isStillCurrent,
  );

  /// Triggers an off-UI-thread hard SOCKS5 proxy reset if running, returning
  /// `true` iff a background reset was launched. Directly updates [proxyState]
  /// and open tabs if the loopback port rebinds while [isStillCurrent] is true.
  bool resetSocksProxyInBackground({required bool Function() isStillCurrent}) =>
      _exitCoordinator.resetSocksProxyInBackground(
        isStillCurrent: isStillCurrent,
      );

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => proxyState.status;

  /// The running proxy's loopback endpoint, or null until it is ready.
  TunnSocksEndpoint? get endpoint => proxyState.endpoint;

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

  /// Whether System VPN is actively running (including in Direct mode).
  bool get isSystemVpnActive => proxyState.isSystemVpnActive;

  /// Updates the System VPN mode flag synchronously (used by UI-only tests).
  void setVpnModeEnabled(bool enabled) =>
      _exitCoordinator.setVpnModeEnabled(enabled);

  /// Toggles System VPN (TUN) mode ON or OFF.
  Future<String?> toggleVpnMode(bool enabled) =>
      _exitCoordinator.toggleVpnMode(enabled);

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() => _exitCoordinator.stopSystemVpn();

  /// Updates the exit routing policy, pushes it to the running SOCKS5 proxy
  /// and/or active System VPN, and persists it to storage.
  void setExitRoute(String route) => _exitCoordinator.setExitRoute(route);

  /// Selects an exit node by [nodeName], or clears it when null/empty.
  Future<String?> selectExitNode(String? nodeName) =>
      _exitCoordinator.selectExitNode(nodeName);

  /// Re-applies any selected SOCKS exit node to the running proxy.
  Future<String?> syncExitNodeToProxy() =>
      _exitCoordinator.syncExitNodeToProxy();

  /// Clears any selected exit node back to [BrowserExitStatus.off].
  void clearExitSelection() => _exitCoordinator.clearExitSelection();

  /// Reads the persisted bookmarks, recents, open tabs, and Host-rewrite
  /// overrides once so they survive an app restart.
  Future<void> loadPersisted() async {
    final storage = _storage;
    if (_disposed || storage == null || _storageLoaded) {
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
    final prunedRecents = libraryState.applyLoaded(
      bookmarks: bookmarks,
      recents: recents,
    );
    rootTabState.restoreTabs(tabs);
    for (final tab in rootTabState.tabs) {
      final slotUrl = tab.bookmarkUrl;
      if (slotUrl != null) {
        final bookmark = libraryState.bookmarkForUrl(slotUrl);
        if (bookmark != null) {
          tab.setStandalone(bookmark.standalone);
        }
      }
    }
    rootTabState.hydrateRewriteHostOverrides(rewriteHosts);
    _exitCoordinator.hydratePersisted(
      exitRoute: exitRoute,
      vpnModeEnabled: vpnModeEnabled,
    );
    if (prunedRecents) {
      await storage.saveRecents(libraryState.recentUrls);
    }
  }

  /// Returns the live tab currently bound to [bookmark]'s slot in the root
  /// Web scope, or null when unopened or inside a floating TUI scope.
  BrowserTab? liveTabForBookmark(BrowserBookmark bookmark) {
    if (tabState case final BrowserTabState root) {
      final resolved = normalizeBrowserUrl(
        bookmark.url,
        knownNodes: libraryState.knownNodeNames,
      );
      return root.findTabForBookmark(resolved);
    }
    return null;
  }

  /// Opens [bookmark] using Bookmark Slot Ownership in the root Web scope:
  /// - When [forceUnbound] is false (default), switches to an existing live
  ///   tab bound to this bookmark's normalized slot URL even if it has navigated
  ///   to a sub-path (preserving live state without opening a duplicate). If no
  ///   live slot exists, creates a new tab bound to this bookmark's slot,
  ///   applies `standalone`, and navigates to [bookmark.url].
  /// - When [forceUnbound] is true (e.g. `Open in new tab`), opens a fresh
  ///   unbound temporary copy (`bookmarkUrl == null`).
  /// - Isolated TUI floating scopes remain unaffected (no slot binding).
  Future<void> openBookmark(
    BrowserBookmark bookmark, {
    bool inNewTab = false,
    bool forceUnbound = false,
  }) async {
    if (_disposed) {
      return;
    }
    final resolved = normalizeBrowserUrl(
      bookmark.url,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      if (!forceUnbound) {
        final slotKey = normalizeBrowserSlotUrl(resolved);
        final existing = root.findTabForBookmark(slotKey);
        if (existing != null) {
          final previous = root.activeTab;
          existing.setStandalone(bookmark.standalone);
          root.switchTab(existing.id);
          if (previous != null &&
              !previous.hasPage &&
              previous.bookmarkUrl == null &&
              previous.id != existing.id) {
            await root.closeTab(previous.id);
          }
          return;
        }
        final BrowserTab tab;
        final active = root.activeTab;
        if (!inNewTab && active != null && active.bookmarkUrl == null) {
          tab = active;
          tab.setBookmarkUrl(slotKey);
        } else {
          tab = root.newTab(bookmarkUrl: slotKey);
        }
        tab.setStandalone(bookmark.standalone);
        await tab.navigate(resolved);
        if (_disposed) {
          return;
        }
        root.persistTabsIfChanged();
        return;
      }
      final active = root.activeTab;
      final BrowserTab tab;
      if (!inNewTab &&
          active != null &&
          !active.hasPage &&
          active.bookmarkUrl == null) {
        tab = active;
      } else {
        tab = root.newTab();
      }
      tab.setStandalone(bookmark.standalone);
      await tab.navigate(resolved);
      if (_disposed) {
        return;
      }
      root.persistTabsIfChanged();
      return;
    }
    // Isolated TUI floating scope: never force fullscreen so the top AppBar
    // stays visible.
    final tab = inNewTab
        ? tabState.newTab()
        : (tabState.activeTab ?? tabState.newTab());
    await tab.navigate(resolved);
  }

  /// Resets [bookmark]'s live bound slot back to [bookmark.url], or opens the
  /// slot if not currently live.
  Future<void> resetBookmarkSlot(BrowserBookmark bookmark) async {
    if (_disposed) {
      return;
    }
    final resolved = normalizeBrowserUrl(
      bookmark.url,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      final slotKey = normalizeBrowserSlotUrl(resolved);
      final existing = root.findTabForBookmark(slotKey);
      if (existing != null) {
        final previous = root.activeTab;
        existing.setStandalone(bookmark.standalone);
        root.switchTab(existing.id);
        if (previous != null &&
            !previous.hasPage &&
            previous.bookmarkUrl == null &&
            previous.id != existing.id) {
          await root.closeTab(previous.id);
        }
        await existing.navigate(resolved);
        if (_disposed) {
          return;
        }
        root.persistTabsIfChanged();
        return;
      }
    }
    await openBookmark(bookmark, inNewTab: true);
  }

  /// Cross-entry URL opener for Address bar, `Recent`, and `Node 🌐`:
  /// - Never hijacks a bookmark slot by URL prefix.
  /// - Exact-match against any already-open tab's current URL -> switches to
  ///   that tab without opening a duplicate.
  /// - Else exact-match against an unopened Bookmark -> opens & binds that
  ///   Bookmark's slot with its `standalone` setting.
  /// - Else opens a new unbound temporary tab (`bookmarkUrl == null`).
  Future<void> openSmartUrl(String input) async {
    if (_disposed) {
      return;
    }
    final resolved = normalizeBrowserUrl(
      input,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      final active = root.activeTab;
      final activeIsBlank =
          active != null && !active.hasPage && active.bookmarkUrl == null;
      final existing = root.findTabByExactUrl(resolved);
      if (existing != null) {
        root.switchTab(existing.id);
        if (activeIsBlank && active.id != existing.id) {
          await root.closeTab(active.id);
        }
        libraryState.remember(resolved);
        return;
      }
      final bookmark = libraryState.bookmarkForUrl(resolved);
      if (bookmark != null) {
        final slotKey = normalizeBrowserSlotUrl(
          normalizeBrowserUrl(
            bookmark.url,
            knownNodes: libraryState.knownNodeNames,
          ),
        );
        if (root.findTabForBookmark(slotKey) == null) {
          final BrowserTab tab;
          if (activeIsBlank) {
            tab = active;
            tab.setBookmarkUrl(slotKey);
          } else {
            tab = root.newTab(bookmarkUrl: slotKey);
          }
          tab.setStandalone(bookmark.standalone);
          await tab.navigate(resolved);
          if (_disposed) {
            return;
          }
          root.persistTabsIfChanged();
          return;
        }
      }
      final tab = activeIsBlank ? active : root.newTab();
      libraryState.remember(resolved);
      await tab.navigate(resolved);
      if (_disposed) {
        return;
      }
      root.persistTabsIfChanged();
      return;
    }
    await openUrl(input, inNewTab: true);
  }

  /// Pins or unpins [url] and seamlessly promotes/demotes any live bound tab
  /// in place without closing its WebView.
  Future<void> toggleBookmark({
    required String url,
    String? title,
    String? iconDataUrl,
    BrowserTab? tab,
  }) async {
    if (_disposed) {
      return;
    }
    final trimmed = url.trim();
    if (trimmed.isEmpty) {
      return;
    }
    if (libraryState.isBookmarked(trimmed)) {
      await removeBookmark(trimmed);
      return;
    }
    await libraryState.toggleBookmark(
      url: trimmed,
      title: title,
      iconDataUrl: iconDataUrl,
    );
    if (_disposed) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      final targetTab = tab ?? root.activeTab;
      final slotKey = normalizeBrowserSlotUrl(trimmed);
      if (targetTab != null &&
          targetTab.bookmarkUrl == null &&
          root.tabs.contains(targetTab) &&
          root.findTabForBookmark(slotKey) == null) {
        targetTab.setBookmarkUrl(slotKey);
        root.persistTabsIfChanged();
      }
    }
  }

  /// Removes [url] from bookmarks and demotes any live bound tab back to an
  /// unbound temporary tab in place without closing its WebView.
  Future<void> removeBookmark(String url) async {
    if (_disposed) {
      return;
    }
    await libraryState.removeBookmark(url);
    if (_disposed) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      root.unbindBookmarkSlot(url);
    }
  }

  /// Edits a bookmark in place and updates any live tab bound to its old URL.
  Future<void> updateBookmark(
    String url, {
    required String title,
    required String newUrl,
    required bool standalone,
  }) async {
    if (_disposed) {
      return;
    }
    final existed = libraryState.bookmarks.any((b) => b.url == url);
    if (!existed) {
      return;
    }
    final resolvedNew = normalizeBrowserUrl(
      newUrl,
      knownNodes: libraryState.knownNodeNames,
    );
    await libraryState.updateBookmark(
      url,
      title: title,
      newUrl: newUrl,
      standalone: standalone,
    );
    if (_disposed) {
      return;
    }
    if (resolvedNew.isNotEmpty) {
      if (tabState case final BrowserTabState root) {
        root.rebindBookmarkSlot(url, resolvedNew);
        root.findTabForBookmark(resolvedNew)?.setStandalone(standalone);
      }
    }
  }

  /// Navigates the active tab back to its bound bookmark home URL. Returns
  /// `true` when navigated, or `false` if the active tab is not bound to a
  /// bookmark slot.
  Future<bool> navigateActiveBookmarkHome() async {
    if (_disposed) {
      return false;
    }
    final tab = activeTab;
    final slotKey = tab?.bookmarkUrl;
    if (tab == null || slotKey == null) {
      return false;
    }
    final rawHome = libraryState.bookmarkForUrl(slotKey)?.url ?? slotKey;
    final resolved = normalizeBrowserUrl(
      rawHome,
      knownNodes: libraryState.knownNodeNames,
    );
    if (resolved.isEmpty) {
      return false;
    }
    await tab.navigate(resolved);
    if (_disposed) {
      return true;
    }
    if (tabState case final BrowserTabState root) {
      root.persistTabsIfChanged();
    }
    return true;
  }

  /// Closes only unbound temporary tabs (`bookmarkUrl == null`), keeping active
  /// bookmark slots open.
  Future<void> closeTemporaryTabs() {
    if (tabState case final BrowserTabState root) {
      return root.closeTemporaryTabs();
    }
    return tabState.closeAllTabs();
  }

  /// Closes empty unbound Start Page tabs (`!tab.hasPage && tab.bookmarkUrl == null`)
  /// in the root Web scope.
  Future<void> closeBlankTabs() {
    if (tabState case final BrowserTabState root) {
      return root.closeBlankTabs();
    }
    return Future<void>.value();
  }

  /// Sets an explicit Host-rewrite override for a `<host>:<port>` [origin],
  /// syncs the running SOCKS5 proxy, and persists overrides.
  bool? setRewriteHostForOrigin(String origin, bool enabled) =>
      setRewriteHostForUrl('http://$origin', enabled);

  /// Registers [url] as an active loopback dev-server origin (defaulting Host
  /// rewriting to ON unless an explicit user override exists), syncs the
  /// running SOCKS5 proxy, and returns the effective Host-rewrite boolean.
  bool registerDefaultRewriteOrigin(String url) {
    if (_disposed) {
      return false;
    }
    final enabled = tabState.registerDefaultRewriteOrigin(url);
    _exitCoordinator.syncRewriteHostsToProxy();
    return enabled;
  }

  /// Sets an explicit Host-rewrite override for [url]'s origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns [enabled] (or
  /// `null` if [url] is not a supported `http://*.tunn` URL).
  bool? setRewriteHostForUrl(String url, bool enabled) {
    if (_disposed) {
      return null;
    }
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

  /// Flips the Host-rewrite flag for the active page's origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns the new boolean
  /// state.
  bool? toggleRewriteHostForActivePage() {
    if (_disposed) {
      return null;
    }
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

  /// Starts the room's SOCKS5 proxy (once), records its endpoint, pushes the
  /// effective Host-rewrite origin set, and applies any selected exit node.
  Future<void> ensureProxy() => _exitCoordinator.ensureProxy();

  /// Re-points the running proxy's endpoint after a foreground resume re-bound
  /// its loopback listener on a new port.
  Future<void> updateProxyEndpoint(TunnSocksEndpoint endpoint) =>
      _exitCoordinator.updateProxyEndpoint(endpoint);

  /// Opens a new tab in this workspace's active tab scope.
  BrowserTab newTab({
    String? url,
    bool activate = true,
    String? bookmarkUrl,
    bool commentModeEnabled = false,
    List<TerminalInlineComment> initialComments =
        const <TerminalInlineComment>[],
  }) => tabState.newTab(
    url: url,
    activate: activate,
    bookmarkUrl: bookmarkUrl,
    commentModeEnabled: commentModeEnabled,
    initialComments: initialComments,
  );

  /// Makes the tab with [id] the active one.
  void switchTab(String id) => tabState.switchTab(id);

  /// Closes the tab with [id].
  Future<void> closeTab(String id) => tabState.closeTab(id);

  /// Closes every open tab in the active scope, and optionally every isolated
  /// TUI floating tab when [includeFloating] is true.
  Future<void> closeAllTabs({bool includeFloating = false}) {
    if (includeFloating) {
      return rootTabState.closeAllTabs(includeFloating: true);
    }
    return tabState.closeAllTabs();
  }

  /// Normalizes [input], navigates the active tab to it (or opens a new tab),
  /// and remembers the resolved URL.
  Future<void> openUrl(String input, {bool inNewTab = false}) async {
    if (_disposed) {
      return;
    }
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
    if (_disposed) {
      return;
    }
    if (tabState case final BrowserTabState root) {
      root.persistTabsIfChanged();
    }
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
      rootTabState.dispose();
      libraryState.dispose();
    } else {
      tabState.dispose();
    }
    super.dispose();
  }
}

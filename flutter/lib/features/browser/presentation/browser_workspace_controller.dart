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

  /// Triggers an off-UI-thread SOCKS5 proxy reset if running, returning `true`
  /// iff a background reset was launched. Directly updates [proxyState] and
  /// open tabs if the loopback port rebinds while [isStillCurrent] is true.
  bool resetSocksProxyInBackground({
    required bool Function() isStillCurrent,
  }) => _exitCoordinator.resetSocksProxyInBackground(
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
    rootTabState.restoreTabs(tabs);
    rootTabState.hydrateRewriteHostOverrides(rewriteHosts);
    _exitCoordinator.hydratePersisted(
      exitRoute: exitRoute,
      vpnModeEnabled: vpnModeEnabled,
    );
  }

  /// Opens [bookmark] in the active tab (or a new tab when [inNewTab] is true),
  /// applies its [BrowserBookmark.standalone] flag, and remembers the URL.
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
    if (tabState case final BrowserTabState root) {
      root.persistTabsIfChanged();
    }
  }

  /// Sets an explicit Host-rewrite override for a `<host>:<port>` [origin],
  /// syncs the running SOCKS5 proxy, and persists overrides.
  bool? setRewriteHostForOrigin(String origin, bool enabled) =>
      setRewriteHostForUrl('http://$origin', enabled);

  /// Registers [url] as an active loopback dev-server origin (defaulting Host
  /// rewriting to ON unless an explicit user override exists), syncs the
  /// running SOCKS5 proxy, and returns the effective Host-rewrite boolean.
  bool registerDefaultRewriteOrigin(String url) {
    final enabled = tabState.registerDefaultRewriteOrigin(url);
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

  /// Flips the Host-rewrite flag for the active page's origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns the new boolean
  /// state.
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

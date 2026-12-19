import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/dev_preview_host.dart';
import 'package:tunn_app/core/domain/dev_preview_view_pool.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/domain/browser_storage.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_library_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab.dart';
import 'package:tunn_app/features/browser/presentation/browser_tab_state.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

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
class BrowserWorkspaceController extends ChangeNotifier
    implements DevPreviewHost {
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
    return BrowserWorkspaceController._(
      storage: storage,
      socksProxy: socksProxy,
      systemVpn: systemVpn,
      buildVpnStartConfig: buildVpnStartConfig,
      proxyState: proxyState,
      tabState: tabState,
      libraryState: libraryState,
    );
  }

  BrowserWorkspaceController._({
    required BrowserStorage? storage,
    required BrowserSocksProxy? socksProxy,
    required SystemVpnService? systemVpn,
    required SystemVpnStartConfig? Function(String exitNode)?
    buildVpnStartConfig,
    required this.proxyState,
    required this.tabState,
    required this.libraryState,
  }) : _storage = storage,
       _socksProxy = socksProxy,
       _systemVpn = systemVpn,
       _buildVpnStartConfig = buildVpnStartConfig {
    proxyState.addListener(_forwardSubState);
    tabState.addListener(_forwardSubState);
    libraryState.addListener(_forwardSubState);
    if (systemVpn != null) {
      _vpnSubscription = systemVpn.stateStream.listen(
        _handleVpnSnapshot,
        onError: (_) {},
      );
      unawaited(_hydrateVpnState());
    }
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

  /// Optional live SOCKS5 proxy handle used to push Host-rewrite origin
  /// updates directly to the embedded Go proxy.
  final BrowserSocksProxy? _socksProxy;

  /// Optional OS-level System VPN (TUN) service.
  final SystemVpnService? _systemVpn;

  /// Optional builder for [SystemVpnStartConfig] supplied by the room/proxy
  /// coordinator so this controller stays decoupled from [RoomController].
  final SystemVpnStartConfig? Function(String exitNode)? _buildVpnStartConfig;

  StreamSubscription<SystemVpnSnapshot>? _vpnSubscription;
  bool _storageLoaded = false;
  bool _exitPendingSync = false;
  bool _vpnRunning = false;
  bool _vpnConnected = false;
  bool _vpnTransitionInFlight = false;
  String? _selectedExitHostKey;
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

  /// How many ephemeral tabs (e.g. in-terminal Dev Previews) are currently
  /// alive in this workspace. Ephemeral tabs never appear in [tabs],
  /// [tabCount], or persisted sessions.
  int get ephemeralTabCount => tabState.ephemeralTabCount;

  bool get hasTabs => tabState.hasTabs;

  /// The tab the page is showing, or null when no tab is open.
  BrowserTab? get activeTab => tabState.activeTab;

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
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      final wireNodes = <Map<String, String>>[
        for (final node in nodes)
          <String, String>{'name': node.name, 'host_key': node.hostKey},
      ];
      unawaited(_systemVpn.updateNodes(wireNodes).catchError((_) {}));
    }
    final selected = proxyState.exitNodeName;
    if (selected != null) {
      final lower = selected.toLowerCase();
      RoomNode? match;
      for (final node in nodes) {
        if (node.name.toLowerCase() == lower) {
          match = node;
          break;
        }
      }
      if (match == null) {
        _exitPendingSync = false;
        _selectedExitHostKey = null;
        proxyState.clearExitSelection();
        if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
          unawaited(_stopVpnAndRestoreProxy());
        }
        return;
      }
      final pinned = _selectedExitHostKey;
      if (pinned == null) {
        _selectedExitHostKey = match.hostKey;
      } else if (pinned.isNotEmpty &&
          (match.hostKey.trim().isEmpty || match.hostKey != pinned)) {
        _exitPendingSync = false;
        _selectedExitHostKey = null;
        proxyState.clearExitSelection();
        if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
          unawaited(_stopVpnAndRestoreProxy());
        }
      }
    }
  }

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => proxyState.status;

  /// The running proxy's loopback endpoint and credentials, or null until it is
  /// ready.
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

  /// Whether the OS VPN profile has been installed.
  bool get vpnProfileInstalled => proxyState.vpnProfileInstalled;

  /// Whether the user explicitly denied the OS VPN profile install prompt.
  bool get vpnPermissionDenied => proxyState.vpnPermissionDenied;

  /// Whether a System VPN profile installation or transition is in flight.
  bool get vpnBusy => proxyState.vpnBusy;

  /// The last System VPN startup or disconnect error, or null.
  String? get vpnLastError => proxyState.vpnLastError;

  /// Whether System VPN is actively routing traffic through an exit node.
  bool get isSystemVpnActive => proxyState.isSystemVpnActive;

  /// Updates the System VPN mode flag synchronously (used by UI-only tests).
  void setVpnModeEnabled(bool enabled) {
    if (!proxyState.setVpnModeEnabled(enabled)) {
      return;
    }
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveVpnModeEnabled(enabled));
    }
  }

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
  Future<String?> toggleVpnMode(bool enabled) async {
    if (_disposed) {
      return null;
    }
    final storage = _storage;
    if (!enabled) {
      final exitGen = proxyState.exitGeneration;
      proxyState.setVpnModeEnabled(false);
      proxyState.setVpnPermissionDenied(false);
      proxyState.setVpnLastError(null);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(false));
      }
      proxyState.setVpnBusy(true);
      try {
        if (_systemVpn != null) {
          await _stopVpnAndRestoreProxy();
        } else {
          _restoreSocksProxyOnTabs();
        }
        if (_disposed ||
            proxyState.vpnModeEnabled ||
            proxyState.exitGeneration != exitGen) {
          return null;
        }
        final selected = proxyState.exitNodeName;
        if (selected != null && _socksProxy != null) {
          if (!_socksProxy.isRunning) {
            await proxyState.ensureProxy();
            if (_disposed ||
                proxyState.vpnModeEnabled ||
                proxyState.exitGeneration != exitGen) {
              return null;
            }
            _syncRewriteHostsToProxy();
            if (proxyState.exitRoute.isNotEmpty) {
              _syncExitRouteToProxy();
            }
            if (!_socksProxy.isRunning) {
              _selectedExitHostKey = null;
              proxyState.clearExitSelection();
              return proxyState.proxyError ?? 'Proxy unavailable';
            }
            _restoreSocksProxyOnTabs();
          }
          return await _syncExitNodeToProxy();
        }
        return null;
      } finally {
        if (!_disposed) {
          proxyState.setVpnBusy(false);
        }
      }
    }

    proxyState.setVpnPermissionDenied(false);
    proxyState.setVpnLastError(null);
    final vpn = _systemVpn;
    if (vpn == null) {
      proxyState.setVpnModeEnabled(true);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(true));
      }
      return null;
    }

    proxyState.setVpnBusy(true);
    try {
      if (!proxyState.vpnProfileInstalled) {
        final result = await vpn.installProfile();
        if (_disposed) {
          return null;
        }
        if (result == SystemVpnInstallResult.denied) {
          proxyState.setVpnModeEnabled(false);
          proxyState.setVpnPermissionDenied(true);
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(false));
          }
          return null;
        }
        if (result == SystemVpnInstallResult.unavailable) {
          const unavailableMsg = 'System VPN is not available on this device.';
          proxyState.setVpnModeEnabled(false);
          proxyState.setVpnLastError(unavailableMsg);
          if (storage != null) {
            unawaited(storage.saveVpnModeEnabled(false));
          }
          return unavailableMsg;
        }
        proxyState.markVpnProfileInstalled();
      }

      proxyState.setVpnModeEnabled(true);
      if (storage != null) {
        unawaited(storage.saveVpnModeEnabled(true));
      }

      final selected = proxyState.exitNodeName;
      if (selected != null) {
        final proxy = _socksProxy;
        if (proxy != null && proxy.isRunning) {
          try {
            await proxy.setExitAsync('');
          } catch (_) {
            // Best-effort clear of SOCKS exit before starting System VPN.
          }
        }
        unawaited(tabState.clearProxyOnTabs());
        return await _startOrSwitchSystemVpn(selected);
      }
      return null;
    } catch (error) {
      final errMsg = error is AppFailure
          ? (error.cause?.toString() ?? error.message)
          : '$error';
      if (!_disposed) {
        proxyState.setVpnModeEnabled(false);
        proxyState.setVpnLastError(errMsg);
      }
      return errMsg;
    } finally {
      if (!_disposed) {
        proxyState.setVpnBusy(false);
      }
    }
  }

  /// Stops any active System VPN tunnel (e.g. on room disconnect or re-enroll).
  Future<void> stopSystemVpn() async {
    _exitPendingSync = false;
    _selectedExitHostKey = null;
    proxyState.setVpnLastError(null);
    proxyState.clearExitSelection();
    if (_systemVpn != null) {
      await _stopVpnAndRestoreProxy();
    }
  }

  /// Updates the exit routing policy, pushes it to the running SOCKS5 proxy
  /// and/or active System VPN, and persists it to storage.
  void setExitRoute(String route) {
    final normalized = BrowserProxyState.normalizeExitRoute(route);
    if (!proxyState.setExitRoute(normalized)) {
      return;
    }
    _syncExitRouteToProxy();
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      unawaited(_systemVpn.setRoutePolicy(normalized).catchError((_) {}));
    }
    final storage = _storage;
    if (storage != null) {
      unawaited(storage.saveExitRoute(normalized));
    }
  }

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty.
  ///
  /// When a live SOCKS5 proxy is attached and running, invokes
  /// [BrowserSocksProxy.setExitAsync] off the UI isolate with a monotonic
  /// generation guard so stale out-of-order completions are ignored. Returns
  /// `null` on success, or an error message string if the proxy failed to
  /// dial the exit node (in which case exit is cleared to Off).
  Future<String?> selectExitNode(String? nodeName) async {
    final trimmed = nodeName?.trim();
    final nextName = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    final prevName = proxyState.exitNodeName;
    final prevStatus = proxyState.exitStatus;

    String? lookupHostKey(String? name) {
      if (name == null) {
        return null;
      }
      final lower = name.toLowerCase();
      for (final node in libraryState.nodes) {
        if (node.name.toLowerCase() == lower) {
          return node.hostKey;
        }
      }
      return null;
    }

    if (proxyState.vpnModeEnabled && _systemVpn != null) {
      if (nextName == null) {
        _exitPendingSync = false;
        _selectedExitHostKey = null;
        proxyState.setExitState(nodeName: null, status: BrowserExitStatus.off);
        await _stopVpnAndRestoreProxy();
        return null;
      }
      if (nextName == prevName &&
          prevStatus != BrowserExitStatus.off &&
          prevStatus != BrowserExitStatus.udpBlocked &&
          _vpnRunning) {
        return null;
      }
      _selectedExitHostKey = lookupHostKey(nextName);
      unawaited(tabState.clearProxyOnTabs());
      return _startOrSwitchSystemVpn(nextName);
    }

    final proxy = _socksProxy;
    if (proxy == null) {
      // No native proxy wired (e.g. UI-only tests): update local state directly.
      _selectedExitHostKey = lookupHostKey(nextName);
      proxyState.selectExitNode(nextName);
      return null;
    }

    if (nextName == prevName &&
        ((nextName == null && prevStatus == BrowserExitStatus.off) ||
            (nextName != null &&
                prevStatus != BrowserExitStatus.off &&
                prevStatus != BrowserExitStatus.udpBlocked))) {
      return null;
    }

    _selectedExitHostKey = lookupHostKey(nextName);
    final optimisticStatus = nextName == null
        ? BrowserExitStatus.off
        : BrowserExitStatus.connecting;
    final generation = proxyState.setExitState(
      nodeName: nextName,
      status: optimisticStatus,
    );

    if (!proxy.isRunning) {
      if (nextName == null) {
        _exitPendingSync = false;
        return null;
      }
      // Start the local SOCKS5 proxy on demand so selecting an exit node from
      // the Room NetworkSheet (before opening BrowserPage) actually connects
      // instead of staying stuck in connecting.
      await proxyState.ensureProxy();
      if (_disposed || proxyState.exitGeneration != generation) {
        return null;
      }
      _syncRewriteHostsToProxy();
      if (proxyState.exitRoute.isNotEmpty) {
        _syncExitRouteToProxy();
      }
      if (!proxy.isRunning) {
        final applied = proxyState.completeExitState(
          generation: generation,
          nodeName: null,
          status: BrowserExitStatus.off,
        );
        if (!applied) {
          return null;
        }
        _selectedExitHostKey = null;
        return proxyState.proxyError ?? 'Proxy unavailable';
      }
      _restoreSocksProxyOnTabs();
    }

    _exitPendingSync = false;
    try {
      final rawStatus = await proxy.setExitAsync(nextName ?? '');
      final resolved = BrowserExitStatus.fromBridgeStatus(
        rawStatus,
        hasNode: nextName != null,
      );
      proxyState.completeExitState(
        generation: generation,
        nodeName: nextName,
        status: resolved,
      );
      return null;
    } catch (error) {
      // Go clears the failed exit selection so traffic stays direct; mirror
      // that state (Off) rather than rolling back to a closed previous node or
      // stranding in connecting. If a newer selection already superseded this
      // call, ignore the stale error so no stale toast appears.
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      if (error is AppFailure) {
        return error.cause?.toString() ?? error.message;
      }
      return '$error';
    }
  }

  /// The pinned bookmarks, newest first.
  List<BrowserBookmark> get bookmarks => libraryState.bookmarks;

  /// Whether [url] is pinned, so the UI can fill or outline its star.
  bool isBookmarked(String url) => libraryState.isBookmarked(url);

  @override
  void Function(String url, {String? title})? get onBookmarkPreview =>
      (url, {title}) => unawaited(toggleBookmark(url: url, title: title));

  @override
  bool Function(String url)? get isPreviewBookmarked => isBookmarked;

  @override
  Listenable? get previewBookmarkListenable => this;

  @override
  bool Function(String url)? get resolvePreviewRewriteHost =>
      resolveDevPreviewRewriteHost;

  @override
  void Function(String url, bool enabled)? get onPreviewRewriteHostChanged =>
      setRewriteHostForUrl;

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
    proxyState.setExitRoute(exitRoute);
    proxyState.setVpnModeEnabled(vpnModeEnabled);
    _syncRewriteHostsToProxy();
    if (proxyState.exitRoute.isNotEmpty) {
      _syncExitRouteToProxy();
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

  /// Registers [url] as an active Dev Preview origin, syncs the running SOCKS5
  /// proxy, and returns the effective Host-rewrite boolean.
  bool resolveDevPreviewRewriteHost(String url) {
    final enabled = tabState.registerDevPreviewOrigin(url);
    _syncRewriteHostsToProxy();
    return enabled;
  }

  /// Sets an explicit Host-rewrite override for [url]'s origin, syncs the
  /// running SOCKS5 proxy, persists overrides, and returns [enabled] (or
  /// `null` if [url] is not a supported `http://*.tunn` URL).
  bool? setRewriteHostForUrl(String url, bool enabled) {
    final next = tabState.setRewriteHostForUrl(url, enabled);
    if (next != null) {
      _syncRewriteHostsToProxy();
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
      _syncRewriteHostsToProxy();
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
  Future<void> ensureProxy() async {
    final wasReady = proxyState.status == BrowserProxyStatus.ready;
    await proxyState.ensureProxy();
    _syncRewriteHostsToProxy();
    if (proxyState.exitRoute.isNotEmpty) {
      _syncExitRouteToProxy();
    }
    if ((!wasReady && proxyState.exitStatus != BrowserExitStatus.connecting ||
            _exitPendingSync) &&
        !proxyState.vpnModeEnabled) {
      await _syncExitNodeToProxy();
    }
  }

  Future<String?> _syncExitNodeToProxy() async {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return null;
    }
    _exitPendingSync = false;
    final selected = proxyState.exitNodeName;
    if (selected == null) {
      return null;
    }
    final generation = proxyState.setExitState(
      nodeName: selected,
      status: BrowserExitStatus.connecting,
    );
    try {
      final rawStatus = await proxy.setExitAsync(selected);
      final resolved = BrowserExitStatus.fromBridgeStatus(
        rawStatus,
        hasNode: true,
      );
      proxyState.completeExitState(
        generation: generation,
        nodeName: selected,
        status: resolved,
      );
      return null;
    } catch (error) {
      debugPrint('tunn.sh: sync exit node to proxy failed: $error');
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      if (error is AppFailure) {
        return error.cause?.toString() ?? error.message;
      }
      return '$error';
    }
  }

  void _syncRewriteHostsToProxy() {
    if (_disposed) {
      return;
    }
    final origins = tabState.effectiveRewriteHostOrigins;
    final proxy = _socksProxy;
    if (proxy != null && proxy.isRunning) {
      try {
        proxy.setRewriteHosts(origins);
      } catch (_) {
        // Best-effort sync; the next proxy start or toggle retries.
      }
    }
    if (proxyState.vpnModeEnabled && _systemVpn != null && _vpnRunning) {
      unawaited(_systemVpn.setRewriteHosts(origins).catchError((_) {}));
    }
  }

  void _syncExitRouteToProxy() {
    final proxy = _socksProxy;
    if (_disposed || proxy == null || !proxy.isRunning) {
      return;
    }
    try {
      proxy.setExitRoute(proxyState.exitRoute);
    } catch (_) {
      // Best-effort sync; the next proxy start or policy change retries.
    }
  }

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

  /// Opens an ephemeral tab (e.g. for an in-terminal Dev Preview) owned by this
  /// workspace so its WebView survives leaving `TerminalPage`.
  BrowserTab openEphemeralTab({required String url}) {
    final tab = tabState.openEphemeralTab(url: url);
    unawaited(ensureProxy());
    return tab;
  }

  /// Returns the live ephemeral tab with [id], or null if it has been closed
  /// or does not exist.
  BrowserTab? ephemeralTab(String id) => tabState.ephemeralTab(id);

  /// Closes and disposes the ephemeral tab with [id]. An unknown id is a no-op.
  Future<void> closeEphemeralTab(String id) => tabState.closeEphemeralTab(id);

  /// Opens a new tab.
  BrowserTab newTab({
    String? url,
    bool activate = true,
    bool transient = false,
  }) => tabState.newTab(url: url, activate: activate, transient: transient);

  /// Makes the tab with [id] the active one.
  void switchTab(String id) => tabState.switchTab(id);

  /// Moves the active tab [delta] positions.
  bool switchAdjacentTab(int delta) => tabState.switchAdjacentTab(delta);

  /// Closes the tab with [id].
  Future<void> closeTab(String id) => tabState.closeTab(id);

  /// Closes and disposes every transient tab.
  Future<void> closeTransientTabs() => tabState.closeTransientTabs();

  /// Closes every persistent tab, and optionally every ephemeral tab.
  Future<void> closeAllTabs({bool includeEphemeral = false}) =>
      tabState.closeAllTabs(includeEphemeral: includeEphemeral);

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

  Future<void> _hydrateVpnState() async {
    final vpn = _systemVpn;
    if (vpn == null || _disposed) {
      return;
    }
    final snapshot = await vpn.getState();
    if (_disposed) {
      return;
    }
    proxyState.setVpnProfileInstalled(snapshot.profileInstalled);
    _vpnRunning = snapshot.status.isActive;
    _vpnConnected = snapshot.status == SystemVpnStatus.connected;
    if (snapshot.status.isActive &&
        snapshot.exitNodeName != null &&
        proxyState.exitNodeName == null) {
      final resolved = snapshot.exitStatus.isNotEmpty
          ? BrowserExitStatus.fromBridgeStatus(
              snapshot.exitStatus,
              hasNode: true,
            )
          : (snapshot.status == SystemVpnStatus.connected
                ? BrowserExitStatus.directWan
                : BrowserExitStatus.connecting);
      proxyState.setExitState(
        nodeName: snapshot.exitNodeName,
        status: resolved,
      );
    }
    if (_vpnConnected &&
        (proxyState.vpnModeEnabled ||
            tabState.effectiveRewriteHostOrigins.isNotEmpty)) {
      unawaited(
        vpn
            .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
            .catchError((_) {}),
      );
    }
  }

  void _handleVpnSnapshot(SystemVpnSnapshot snapshot) {
    if (_disposed) {
      return;
    }
    if (snapshot.profileInstalled) {
      proxyState.setVpnProfileInstalled(true);
    }
    final wasRunning = _vpnRunning;
    final wasConnected = _vpnConnected;
    _vpnRunning = snapshot.status.isActive;
    _vpnConnected = snapshot.status == SystemVpnStatus.connected;

    if ((snapshot.status == SystemVpnStatus.disconnected ||
            snapshot.status == SystemVpnStatus.invalid) &&
        !_vpnTransitionInFlight) {
      final err = snapshot.lastError?.trim();
      if (err != null && err.isNotEmpty) {
        proxyState.setVpnLastError(err);
      }
      if (proxyState.vpnModeEnabled &&
          (proxyState.exitNodeName != null || wasRunning)) {
        _exitPendingSync = false;
        _selectedExitHostKey = null;
        proxyState.clearExitSelection();
        _restoreSocksProxyOnTabs();
      }
      return;
    }

    if (snapshot.status == SystemVpnStatus.connected) {
      proxyState.setVpnLastError(null);
      if (!wasConnected && proxyState.vpnModeEnabled && _systemVpn != null) {
        unawaited(
          _systemVpn
              .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
              .catchError((_) {}),
        );
      }
      if (proxyState.vpnModeEnabled && proxyState.exitNodeName != null) {
        final current = proxyState.exitNodeName!;
        if (snapshot.exitNodeName == null ||
            snapshot.exitNodeName!.toLowerCase() == current.toLowerCase()) {
          final resolved = snapshot.exitStatus.isNotEmpty
              ? BrowserExitStatus.fromBridgeStatus(
                  snapshot.exitStatus,
                  hasNode: true,
                )
              : BrowserExitStatus.directWan;
          if (proxyState.exitStatus != resolved) {
            proxyState.setExitState(nodeName: current, status: resolved);
          }
        }
      }
    }
  }

  Future<String?> _startOrSwitchSystemVpn(String nodeName) async {
    final vpn = _systemVpn!;
    proxyState.setVpnLastError(null);
    final generation = proxyState.setExitState(
      nodeName: nodeName,
      status: BrowserExitStatus.connecting,
    );
    _vpnTransitionInFlight = true;
    try {
      final startingFresh = !_vpnRunning;
      final SystemVpnSnapshot snapshot;
      if (_vpnRunning) {
        snapshot = await vpn.setExit(nodeName);
      } else {
        final config = _buildVpnStartConfig?.call(nodeName);
        if (config == null) {
          const errMsg = 'Room credentials unavailable.';
          final applied = proxyState.completeExitState(
            generation: generation,
            nodeName: null,
            status: BrowserExitStatus.off,
          );
          if (applied) {
            _selectedExitHostKey = null;
            proxyState.setVpnLastError(errMsg);
            _restoreSocksProxyOnTabs();
          }
          return errMsg;
        }
        snapshot = await vpn.start(config);
      }
      _vpnRunning = snapshot.status.isActive;
      _vpnConnected = snapshot.status == SystemVpnStatus.connected;
      if (startingFresh && _vpnConnected) {
        unawaited(
          vpn
              .setRewriteHosts(tabState.effectiveRewriteHostOrigins)
              .catchError((_) {}),
        );
      }
      final resolved = snapshot.exitStatus.isNotEmpty
          ? BrowserExitStatus.fromBridgeStatus(
              snapshot.exitStatus,
              hasNode: true,
            )
          : (snapshot.status == SystemVpnStatus.connected
                ? BrowserExitStatus.directWan
                : BrowserExitStatus.connecting);
      proxyState.completeExitState(
        generation: generation,
        nodeName: nodeName,
        status: resolved,
      );
      return null;
    } catch (error) {
      _vpnRunning = false;
      _vpnConnected = false;
      final applied = proxyState.completeExitState(
        generation: generation,
        nodeName: null,
        status: BrowserExitStatus.off,
      );
      if (!applied) {
        return null;
      }
      _selectedExitHostKey = null;
      _restoreSocksProxyOnTabs();
      final errMsg = error is AppFailure
          ? (error.cause?.toString() ?? error.message)
          : '$error';
      proxyState.setVpnLastError(errMsg);
      return errMsg;
    } finally {
      _vpnTransitionInFlight = false;
    }
  }

  Future<void> _stopVpnAndRestoreProxy() async {
    final vpn = _systemVpn;
    if (vpn != null) {
      _vpnTransitionInFlight = true;
      try {
        await vpn.stop();
      } catch (_) {
        // Best-effort stop.
      } finally {
        _vpnTransitionInFlight = false;
        _vpnRunning = false;
        _vpnConnected = false;
      }
    }
    _restoreSocksProxyOnTabs();
  }

  void _restoreSocksProxyOnTabs() {
    final endpoint = proxyState.endpoint;
    if (!_disposed && endpoint != null) {
      unawaited(tabState.updateProxyOnTabs(endpoint));
    }
  }

  @override
  void dispose() {
    _disposed = true;
    unawaited(_vpnSubscription?.cancel());
    _vpnSubscription = null;
    proxyState.removeListener(_forwardSubState);
    tabState.removeListener(_forwardSubState);
    libraryState.removeListener(_forwardSubState);
    proxyState.dispose();
    tabState.dispose();
    libraryState.dispose();
    super.dispose();
  }
}

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';

/// Connection status of the Browser's selected exit node.
enum BrowserExitStatus {
  off,
  connecting,
  direct,
  directWan,
  peerRelay,
  udpBlocked;

  /// Compact user-facing label for this exit status.
  String get label {
    switch (this) {
      case BrowserExitStatus.off:
        return 'Off';
      case BrowserExitStatus.connecting:
        return 'connecting…';
      case BrowserExitStatus.direct:
        return 'direct';
      case BrowserExitStatus.directWan:
        return 'direct-wan';
      case BrowserExitStatus.peerRelay:
        return 'peer-relay';
      case BrowserExitStatus.udpBlocked:
        return 'UDP blocked';
    }
  }

  /// Maps a Go `exit.Status` string returned by `tunn_socks_set_exit` to a
  /// [BrowserExitStatus].
  static BrowserExitStatus fromBridgeStatus(
    String raw, {
    required bool hasNode,
  }) {
    switch (raw.trim().toLowerCase()) {
      case 'direct':
        return BrowserExitStatus.direct;
      case 'direct-wan':
        return BrowserExitStatus.directWan;
      case 'peer-relay':
        return BrowserExitStatus.peerRelay;
      case 'udp blocked':
        return BrowserExitStatus.udpBlocked;
      case 'idle':
      case '':
        return hasNode ? BrowserExitStatus.connecting : BrowserExitStatus.off;
      default:
        return hasNode ? BrowserExitStatus.directWan : BrowserExitStatus.off;
    }
  }
}

/// Lifecycle state of the room's SOCKS5 proxy shared by browser tabs.
///
/// Separated from tab and library state so proxy status transitions only notify
/// listeners that care about proxy readiness or endpoints.
class BrowserProxyState extends ChangeNotifier {
  BrowserProxyState({required this.startProxy});

  /// Starts (or returns the already-running) room SOCKS5 proxy.
  final Future<TunnSocksEndpoint> Function() startProxy;

  BrowserProxyStatus _status = BrowserProxyStatus.idle;
  TunnSocksEndpoint? _endpoint;
  String? _proxyError;
  String? _exitNodeName;
  BrowserExitStatus _exitStatus = BrowserExitStatus.off;
  String _exitRoute = '';
  bool _vpnModeEnabled = false;
  SystemVpnStatus _vpnStatus = SystemVpnStatus.disconnected;
  bool _vpnProfileInstalled = false;
  bool _vpnPermissionDenied = false;
  bool _vpnBusy = false;
  String? _vpnLastError;
  int _proxyGeneration = 0;
  int _exitGeneration = 0;
  Future<void>? _ensureProxyFuture;
  bool _disposed = false;

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => _status;

  /// The running proxy's loopback endpoint, or null until it is ready.
  TunnSocksEndpoint? get endpoint => _endpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => _proxyError;

  /// The currently selected exit node name, or null when Direct (Off).
  String? get exitNodeName => _exitNodeName;

  /// The current exit-node connection status.
  BrowserExitStatus get exitStatus => _exitStatus;

  /// The canonical exit routing policy string (`""` for all, `"bypass:<code>"`,
  /// or `"only:<code>"`).
  String get exitRoute => _exitRoute;

  /// Whether System VPN (TUN) mode is enabled.
  bool get vpnModeEnabled => _vpnModeEnabled;

  /// Current OS-level System VPN tunnel status.
  SystemVpnStatus get vpnStatus => _vpnStatus;

  /// Whether the OS VPN profile is currently installed.
  bool get vpnProfileInstalled => _vpnProfileInstalled;

  /// Whether the user explicitly denied the OS VPN profile install prompt.
  bool get vpnPermissionDenied => _vpnPermissionDenied;

  /// Whether a System VPN profile installation or transition is in flight.
  bool get vpnBusy => _vpnBusy;

  /// The last System VPN startup or disconnect error, or null.
  String? get vpnLastError => _vpnLastError;

  /// Whether System VPN mode is actively running (so the built-in browser
  /// should bypass its loopback SOCKS5 proxy), including in Direct mode.
  bool get isSystemVpnActive => _vpnModeEnabled && _vpnStatus.isActive;

  /// Updates the System VPN mode flag and notifies listeners if it changed.
  /// Enabling clears any prior permission-denied state.
  bool setVpnModeEnabled(bool enabled) {
    final nextDenied = enabled ? false : _vpnPermissionDenied;
    if (_vpnModeEnabled == enabled && _vpnPermissionDenied == nextDenied) {
      return false;
    }
    _vpnModeEnabled = enabled;
    _vpnPermissionDenied = nextDenied;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Updates the OS-level System VPN tunnel status and notifies listeners if it
  /// changed.
  bool setVpnStatus(SystemVpnStatus status) {
    if (_vpnStatus == status) {
      return false;
    }
    _vpnStatus = status;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Updates whether the OS VPN profile is installed and clears any prior
  /// permission-denied state when installed.
  bool setVpnProfileInstalled(bool installed) {
    final nextDenied = installed ? false : _vpnPermissionDenied;
    if (_vpnProfileInstalled == installed &&
        _vpnPermissionDenied == nextDenied) {
      return false;
    }
    _vpnProfileInstalled = installed;
    _vpnPermissionDenied = nextDenied;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Marks the OS VPN profile as installed and clears any prior
  /// permission-denied state.
  bool markVpnProfileInstalled() => setVpnProfileInstalled(true);

  /// Updates the VPN permission-denied flag and notifies listeners if it
  /// changed.
  bool setVpnPermissionDenied(bool denied) {
    if (_vpnPermissionDenied == denied) {
      return false;
    }
    _vpnPermissionDenied = denied;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Updates whether a VPN profile install or start transition is in flight.
  bool setVpnBusy(bool busy) {
    if (_vpnBusy == busy) {
      return false;
    }
    _vpnBusy = busy;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Updates the last System VPN startup/disconnect error and notifies
  /// listeners if it changed. Normalizes empty/whitespace strings to `null`.
  bool setVpnLastError(String? error) {
    final trimmed = error?.trim();
    final normalized = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    if (_vpnLastError == normalized) {
      return false;
    }
    _vpnLastError = normalized;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Normalizes a raw exit route string (`""` or `"all"` -> `""`).
  static String normalizeExitRoute(String raw) {
    final trimmed = raw.trim();
    if (trimmed.isEmpty || trimmed.toLowerCase() == 'all') {
      return '';
    }
    return trimmed;
  }

  /// Updates the cached exit routing policy and notifies listeners if it
  /// changed. Returns `true` iff the policy actually changed.
  bool setExitRoute(String route) {
    final normalized = normalizeExitRoute(route);
    if (_exitRoute == normalized) {
      return false;
    }
    _exitRoute = normalized;
    if (!_disposed) {
      notifyListeners();
    }
    return true;
  }

  /// Current monotonic exit-selection generation (used by callers to ignore
  /// stale out-of-order `setExitAsync` completions).
  int get exitGeneration => _exitGeneration;

  /// Advances the exit-selection generation and updates the cached exit node
  /// name and status, notifying listeners if either changed.
  int setExitState({
    required String? nodeName,
    required BrowserExitStatus status,
  }) {
    final generation = ++_exitGeneration;
    if (_exitNodeName == nodeName && _exitStatus == status) {
      return generation;
    }
    _exitNodeName = nodeName;
    _exitStatus = status;
    if (!_disposed) {
      notifyListeners();
    }
    return generation;
  }

  /// Applies a completion for [generation], ignoring it if a newer exit
  /// selection has superseded it or if the state has been disposed.
  bool completeExitState({
    required int generation,
    required String? nodeName,
    required BrowserExitStatus status,
  }) {
    if (_disposed || _exitGeneration != generation) {
      return false;
    }
    if (_exitNodeName == nodeName && _exitStatus == status) {
      return true;
    }
    _exitNodeName = nodeName;
    _exitStatus = status;
    notifyListeners();
    return true;
  }

  /// Clears any selected exit node back to [BrowserExitStatus.off].
  void clearExitSelection() {
    setExitState(nodeName: null, status: BrowserExitStatus.off);
  }

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty (local-only helper for tests without a proxy).
  void selectExitNode(String? nodeName) {
    final trimmed = nodeName?.trim();
    final nextName = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    final nextStatus = nextName == null
        ? BrowserExitStatus.off
        : BrowserExitStatus.directWan;
    setExitState(nodeName: nextName, status: nextStatus);
  }

  /// The message shown when the proxy could not start.
  String get unavailableMessage =>
      _proxyError ?? 'Browsing needs the embedded tunn.sh engine.';

  /// Starts the room's SOCKS5 proxy (once) and records its endpoint. Idempotent
  /// while starting or ready: a second call is a no-op. On failure the status
  /// becomes [BrowserProxyStatus.unavailable] with [unavailableMessage] set.
  Future<void> ensureProxy() {
    if (_disposed || _status == BrowserProxyStatus.ready) {
      return Future<void>.value();
    }
    if (_status == BrowserProxyStatus.starting && _ensureProxyFuture != null) {
      return _ensureProxyFuture!;
    }
    final generation = ++_proxyGeneration;
    _status = BrowserProxyStatus.starting;
    _proxyError = null;
    notifyListeners();
    final future = () async {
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
      } finally {
        if (_proxyGeneration == generation) {
          _ensureProxyFuture = null;
        }
      }
      if (!_disposed && _proxyGeneration == generation) {
        notifyListeners();
      }
    }();
    if (_status == BrowserProxyStatus.starting &&
        _proxyGeneration == generation) {
      _ensureProxyFuture = future;
    }
    return future;
  }

  /// Resets cached proxy state back to [BrowserProxyStatus.idle] after the
  /// underlying SOCKS5 proxy is stopped (e.g. on lock or room disconnect), so
  /// the next [ensureProxy] starts a fresh listener instead of reusing a dead
  /// endpoint.
  void resetProxy() {
    _proxyGeneration += 1;
    _ensureProxyFuture = null;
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

  /// Updates the cached proxy [endpoint] if it changed and notifies listeners.
  /// Returns `true` iff the endpoint actually changed.
  bool updateEndpoint(TunnSocksEndpoint endpoint) {
    if (_disposed || _endpoint == endpoint) {
      return false;
    }
    _endpoint = endpoint;
    notifyListeners();
    return true;
  }

  @override
  void dispose() {
    _disposed = true;
    super.dispose();
  }
}

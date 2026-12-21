import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/exit_network_state.dart'
    as net_state;
import 'package:tunn_app/features/browser/presentation/exit_network_state.dart';

export 'package:tunn_app/features/browser/presentation/exit_network_state.dart';

/// Lifecycle state of the room's SOCKS5 proxy and System VPN shared by browser
/// tabs and the Network sheet.
///
/// Backed by immutable [NetworkIntent] (desired state) and [NetworkObserved]
/// (runtime state), with UI-facing getters derived cleanly from both plus
/// active transition flags. Separated from tab and library state so network
/// transitions only notify listeners that care about proxy/VPN/exit state.
class BrowserProxyState extends ChangeNotifier {
  BrowserProxyState({required this.startProxy});

  /// Starts (or returns the already-running) room SOCKS5 proxy.
  final Future<TunnSocksEndpoint> Function() startProxy;

  NetworkIntent _intent = NetworkIntent.initial;
  NetworkObserved _observed = NetworkObserved.initial;
  bool _vpnBusy = false;
  bool _vpnStarting = false;
  bool _hasSystemVpn = false;
  bool _hasSocksProxy = false;
  int _proxyGeneration = 0;
  Future<void>? _ensureProxyFuture;
  bool _disposed = false;

  /// Current desired network state (user actions / hydration / teardown).
  NetworkIntent get intent => _intent;

  /// Current runtime state observed from native VPN & SOCKS5 services.
  NetworkObserved get observed => _observed;

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => _observed.socksStatus;

  /// The running proxy's loopback endpoint, or null until it is ready.
  TunnSocksEndpoint? get endpoint => _observed.socksEndpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => _observed.socksError;

  /// The currently selected exit node name, or null when Direct (Off).
  String? get exitNodeName => _intent.exitNode;

  /// The current exit-node connection status, derived from [intent] and
  /// [observed].
  BrowserExitStatus get exitStatus {
    final desired = _intent.exitNode;
    if (desired == null) {
      return BrowserExitStatus.off;
    }
    if (_intent.vpnEnabled && _hasSystemVpn) {
      if (_observed.isVpnRunning &&
          sameExitNode(desired, _observed.vpnActiveExit)) {
        return _observed.vpnExitStatus;
      }
      return BrowserExitStatus.connecting;
    }
    if (_hasSocksProxy) {
      if (sameExitNode(desired, _observed.socksActiveExit)) {
        return _observed.socksExitStatus;
      }
      return BrowserExitStatus.connecting;
    }
    return BrowserExitStatus.directWan;
  }

  /// The canonical exit routing policy string (`""` for all, `"bypass:<code>"`,
  /// or `"only:<code>"`).
  String get exitRoute => _intent.exitRoute;

  /// Whether System VPN (TUN) mode is enabled.
  bool get vpnModeEnabled => _intent.vpnEnabled;

  /// Current OS-level System VPN tunnel status.
  SystemVpnStatus get vpnStatus =>
      _vpnStarting ? SystemVpnStatus.connecting : _observed.vpnStatus;

  /// Whether the OS VPN profile is currently installed.
  bool get vpnProfileInstalled => _observed.vpnProfileInstalled;

  /// Whether the user explicitly denied the OS VPN profile install prompt.
  bool get vpnPermissionDenied => _observed.vpnPermissionDenied;

  /// Whether a System VPN profile installation or transition is in flight.
  bool get vpnBusy => _vpnBusy;

  /// The last System VPN startup or disconnect error, or null.
  String? get vpnLastError => _observed.vpnLastError;

  /// Whether System VPN mode is actively running (so the built-in browser
  /// should bypass its loopback SOCKS5 proxy), including in Direct mode.
  bool get isSystemVpnActive => vpnModeEnabled && vpnStatus.isActive;

  /// Configures whether native System VPN and/or SOCKS5 services are wired so
  /// derived UI getters reflect headless vs. live-service mode accurately.
  void configureCapabilities({
    required bool hasSystemVpn,
    required bool hasSocksProxy,
  }) {
    _hasSystemVpn = hasSystemVpn;
    _hasSocksProxy = hasSocksProxy;
  }

  /// Atomically updates [intent], [observed], and/or transition flags,
  /// notifying listeners iff any public UI-facing getter changed.
  bool updateState({
    NetworkIntent? intent,
    NetworkObserved? observed,
    bool? vpnBusy,
    bool? vpnStarting,
  }) {
    final before = _uiSnapshot();
    if (intent != null) {
      _intent = intent;
    }
    if (observed != null) {
      _observed = observed;
    }
    if (vpnBusy != null) {
      _vpnBusy = vpnBusy;
    }
    if (vpnStarting != null) {
      _vpnStarting = vpnStarting;
    }
    final changed = before != _uiSnapshot();
    if (changed && !_disposed) {
      notifyListeners();
    }
    return changed;
  }

  Object _uiSnapshot() => (
    status,
    endpoint,
    proxyError,
    exitNodeName,
    exitStatus,
    exitRoute,
    vpnModeEnabled,
    vpnStatus,
    vpnProfileInstalled,
    vpnPermissionDenied,
    vpnBusy,
    vpnLastError,
  );

  /// Updates the System VPN mode flag and notifies listeners if it changed.
  /// Enabling clears any prior permission-denied state.
  bool setVpnModeEnabled(bool enabled) {
    return updateState(
      intent: _intent.copyWith(vpnEnabled: enabled),
      observed: enabled
          ? _observed.copyWith(vpnPermissionDenied: false)
          : _observed,
    );
  }

  /// Updates the OS-level System VPN tunnel status and notifies listeners if it
  /// changed.
  bool setVpnStatus(SystemVpnStatus status) {
    return updateState(observed: _observed.copyWith(vpnStatus: status));
  }

  /// Updates whether the OS VPN profile is installed and clears any prior
  /// permission-denied state when installed.
  bool setVpnProfileInstalled(bool installed) {
    return updateState(
      observed: _observed.copyWith(
        vpnProfileInstalled: installed,
        vpnPermissionDenied: installed ? false : _observed.vpnPermissionDenied,
      ),
    );
  }

  /// Marks the OS VPN profile as installed and clears any prior
  /// permission-denied state.
  bool markVpnProfileInstalled() => setVpnProfileInstalled(true);

  /// Updates the VPN permission-denied flag and notifies listeners if it
  /// changed.
  bool setVpnPermissionDenied(bool denied) {
    return updateState(
      observed: _observed.copyWith(vpnPermissionDenied: denied),
    );
  }

  /// Updates whether a VPN profile install or start transition is in flight.
  bool setVpnBusy(bool busy) {
    return updateState(vpnBusy: busy);
  }

  /// Updates the last System VPN startup/disconnect error and notifies
  /// listeners if it changed. Normalizes empty/whitespace strings to `null`.
  bool setVpnLastError(String? error) {
    final trimmed = error?.trim();
    final normalized = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    return updateState(observed: _observed.copyWith(vpnLastError: normalized));
  }

  /// Normalizes a raw exit route string (`""` or `"all"` -> `""`).
  static String normalizeExitRoute(String raw) =>
      net_state.normalizeExitRoute(raw);

  /// Updates the cached exit routing policy and notifies listeners if it
  /// changed. Returns `true` iff the policy actually changed.
  bool setExitRoute(String route) {
    final normalized = normalizeExitRoute(route);
    return updateState(intent: _intent.copyWith(exitRoute: normalized));
  }

  /// Clears any selected exit node back to [BrowserExitStatus.off].
  void clearExitSelection() {
    updateState(
      intent: _intent.copyWith(exitNode: null, selectedExitHostKey: null),
    );
  }

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty (local-only helper for tests without a proxy).
  void selectExitNode(String? nodeName) {
    final nextName = normalizeExitNode(nodeName);
    updateState(
      intent: _intent.copyWith(
        exitNode: nextName,
        selectedExitHostKey: nextName == null
            ? null
            : _intent.selectedExitHostKey,
      ),
    );
  }

  /// The message shown when the proxy could not start.
  String get unavailableMessage =>
      _observed.socksError ?? 'Browsing needs the embedded tunn.sh engine.';

  /// Starts the room's SOCKS5 proxy (once) and records its endpoint. Idempotent
  /// while starting or ready: a second call is a no-op. On failure the status
  /// becomes [BrowserProxyStatus.unavailable] with [unavailableMessage] set.
  Future<void> ensureProxy() {
    if (_disposed || status == BrowserProxyStatus.ready) {
      return Future<void>.value();
    }
    if (status == BrowserProxyStatus.starting && _ensureProxyFuture != null) {
      return _ensureProxyFuture!;
    }
    final generation = ++_proxyGeneration;
    updateState(
      observed: _observed.copyWith(
        socksStatus: BrowserProxyStatus.starting,
        socksError: null,
      ),
    );
    final future = () async {
      try {
        final endpoint = await startProxy();
        if (_disposed || _proxyGeneration != generation) {
          return;
        }
        updateState(
          observed: _observed.copyWith(
            socksEndpoint: endpoint,
            socksStatus: BrowserProxyStatus.ready,
            socksError: null,
          ),
        );
      } catch (error) {
        if (_disposed || _proxyGeneration != generation) {
          return;
        }
        updateState(
          observed: _observed.copyWith(
            socksEndpoint: null,
            socksError: error is AppFailure ? error.toString() : '$error',
            socksStatus: BrowserProxyStatus.unavailable,
          ),
        );
      } finally {
        if (_proxyGeneration == generation) {
          _ensureProxyFuture = null;
        }
      }
    }();
    if (status == BrowserProxyStatus.starting &&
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
    updateState(
      observed: _observed.copyWith(
        socksStatus: BrowserProxyStatus.idle,
        socksEndpoint: null,
        socksError: null,
        socksActiveExit: null,
        socksExitStatus: BrowserExitStatus.off,
      ),
    );
  }

  /// Updates the cached proxy [endpoint] if it changed and notifies listeners.
  /// Returns `true` iff the endpoint actually changed.
  bool updateEndpoint(TunnSocksEndpoint endpoint) {
    if (_disposed || _observed.socksEndpoint == endpoint) {
      return false;
    }
    return updateState(observed: _observed.copyWith(socksEndpoint: endpoint));
  }

  @override
  void dispose() {
    _disposed = true;
    super.dispose();
  }
}

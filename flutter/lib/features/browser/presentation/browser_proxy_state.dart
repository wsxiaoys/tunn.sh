import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';

/// Connection status of the Browser's selected exit node.
enum BrowserExitStatus {
  off,
  connecting,
  direct,
  directWan,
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
      case BrowserExitStatus.udpBlocked:
        return 'UDP blocked';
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
  int _proxyGeneration = 0;
  bool _disposed = false;

  /// The startup state of the proxy the tabs route through.
  BrowserProxyStatus get status => _status;

  /// The running proxy's loopback endpoint and credentials, or null until it is
  /// ready.
  TunnSocksEndpoint? get endpoint => _endpoint;

  /// The proxy's startup error, or null.
  String? get proxyError => _proxyError;

  /// The currently selected exit node name, or null when Direct (Off).
  String? get exitNodeName => _exitNodeName;

  /// The current exit-node connection status.
  BrowserExitStatus get exitStatus => _exitStatus;

  /// Selects an exit node by [nodeName], or clears the exit node when
  /// [nodeName] is null or empty.
  void selectExitNode(String? nodeName) {
    final trimmed = nodeName?.trim();
    final nextName = (trimmed == null || trimmed.isEmpty) ? null : trimmed;
    final nextStatus = nextName == null
        ? BrowserExitStatus.off
        : BrowserExitStatus.directWan;
    if (_exitNodeName == nextName && _exitStatus == nextStatus) {
      return;
    }
    _exitNodeName = nextName;
    _exitStatus = nextStatus;
    if (!_disposed) {
      notifyListeners();
    }
  }

  /// The message shown when the proxy could not start.
  String get unavailableMessage =>
      _proxyError ?? 'Browsing needs the embedded tunn.sh engine.';

  /// Starts the room's SOCKS5 proxy (once) and records its endpoint. Idempotent
  /// while starting or ready: a second call is a no-op. On failure the status
  /// becomes [BrowserProxyStatus.unavailable] with [unavailableMessage] set.
  Future<void> ensureProxy() async {
    if (_disposed ||
        _status == BrowserProxyStatus.starting ||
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

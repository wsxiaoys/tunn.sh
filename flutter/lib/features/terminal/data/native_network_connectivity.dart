import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/platform/network_bridge.g.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

/// Native OS network path monitor backed by `NWPathMonitor` on iOS/macOS and
/// `ConnectivityManager.registerDefaultNetworkCallback` on Android via Pigeon's
/// `TunnNetworkEventApi`.
///
/// Native platforms stream raw [BridgeNetworkPathSnapshot] values; this class
/// canonicalizes them via [canonicalNetworkPathSnapshot] (single source of
/// truth across all three platforms) and filters benign refreshes and rapid
/// oscillations via [NetworkPathChangeFilter]. Gracefully stays silent when
/// the native channel is not registered (e.g. unit tests or unsupported
/// platforms).
///
/// On Android 11+, where SELinux blocks Go's `net.Interfaces()`, also listens
/// to Pigeon's `networkInterfacesEvents` and forwards each JSON-encoded
/// snapshot to `tunn_netiface_set` in the embedded Go library.
class NativeNetworkConnectivity implements NetworkConnectivity {
  NativeNetworkConnectivity({
    Stream<BridgeNetworkPathSnapshot> Function()? pathStreamFactory,
    Stream<BridgeNetworkInterfacesSnapshot> Function()? interfacesStreamFactory,
    NetworkPathChangeFilter? filter,
    void Function(String interfacesJson)? onInterfacesChanged,
    bool? supportsInterfaceSync,
  }) : _pathStreamFactory = pathStreamFactory ?? networkPathEvents,
       _interfacesStreamFactory =
           interfacesStreamFactory ?? networkInterfacesEvents,
       _filter = filter ?? NetworkPathChangeFilter(),
       _onInterfacesChanged = onInterfacesChanged ?? _defaultPushInterfaces,
       _supportsInterfaceSync =
           supportsInterfaceSync ??
           (interfacesStreamFactory != null ||
               defaultTargetPlatform == TargetPlatform.android);

  final Stream<BridgeNetworkPathSnapshot> Function() _pathStreamFactory;
  final Stream<BridgeNetworkInterfacesSnapshot> Function()
  _interfacesStreamFactory;
  final NetworkPathChangeFilter _filter;
  final void Function(String interfacesJson) _onInterfacesChanged;
  final bool _supportsInterfaceSync;
  StreamController<void>? _controller;
  StreamSubscription<BridgeNetworkPathSnapshot>? _nativeSubscription;
  StreamSubscription<BridgeNetworkInterfacesSnapshot>? _interfacesSubscription;
  bool _hasBaseline = false;
  String? _lastCanonical;
  bool _disposed = false;

  static void _defaultPushInterfaces(String interfacesJson) {
    TunnDialLibrary.tryLoad()?.setNetworkInterfaces(interfacesJson);
  }

  /// Encodes a typed [BridgeNetworkInterfacesSnapshot] into the JSON array
  /// schema expected by Go's `tunn_netiface_set`.
  static String encodeInterfacesSnapshot(
    BridgeNetworkInterfacesSnapshot snapshot,
  ) {
    return jsonEncode(<Map<String, Object>>[
      for (final iface in snapshot.interfaces)
        <String, Object>{
          'name': iface.name,
          'addrs': iface.addrs,
          'is_default': iface.isDefault,
          'is_up': iface.isUp,
          'is_loopback': iface.isLoopback,
          'is_point_to_point': iface.isPointToPoint,
        },
    ]);
  }

  /// Begins listening to `networkInterfacesEvents` immediately (independent of
  /// [onNetworkChanged] listeners) so Go's `internal/x/netiface` has the platform
  /// interface snapshot before the first dial starts and keeps it fresh across
  /// listener attach/detach cycles until [dispose]. Idempotent.
  void startInterfaceSync() {
    if (!_supportsInterfaceSync || _disposed || _interfacesSubscription != null) {
      return;
    }
    _interfacesSubscription = _interfacesStreamFactory()
        .handleError(
          (Object _) {},
          test: (dynamic error) => error is MissingPluginException,
        )
        .listen(
          (BridgeNetworkInterfacesSnapshot snapshot) {
            _onInterfacesChanged(encodeInterfacesSnapshot(snapshot));
          },
          onError: (Object _) {},
        );
  }

  /// Stops both the path-change stream and the platform interface sync stream.
  Future<void> dispose() async {
    _disposed = true;
    final ifSub = _interfacesSubscription;
    _interfacesSubscription = null;
    await _stopNativeStream();
    await ifSub?.cancel();
  }

  @override
  Stream<void> get onNetworkChanged => _ensureController().stream;

  StreamController<void> _ensureController() {
    return _controller ??= StreamController<void>.broadcast(
      sync: true,
      onListen: _startNativeStream,
      onCancel: _stopNativeStream,
    );
  }

  void _startNativeStream() {
    _hasBaseline = false;
    _lastCanonical = null;
    _filter.reset();
    _nativeSubscription = _pathStreamFactory()
        .handleError(
          (Object _) {},
          test: (dynamic error) => error is MissingPluginException,
        )
        .listen(
          _handleSnapshot,
          onError: (Object error, StackTrace stackTrace) {
            _controller?.addError(error, stackTrace);
          },
        );
  }

  void _handleSnapshot(BridgeNetworkPathSnapshot snapshot) {
    final ifSnapshot = snapshot.interfacesSnapshot;
    if (ifSnapshot != null) {
      _onInterfacesChanged(encodeInterfacesSnapshot(ifSnapshot));
    }

    final canonical = canonicalNetworkPathSnapshot(
      status: _statusToken(snapshot.status),
      networkHandle: snapshot.networkHandle,
      primaryInterface: snapshot.primaryInterface,
      interfaces: snapshot.interfaces,
      gateways: snapshot.gateways,
      linkAddresses: snapshot.linkAddresses,
      routes: snapshot.routes,
      capabilities: snapshot.capabilities,
      isExpensive: snapshot.isExpensive,
      isConstrained: snapshot.isConstrained,
    );

    if (!_hasBaseline) {
      _hasBaseline = true;
      _lastCanonical = canonical;
      _filter.seedBaseline(canonical);
      return;
    }

    if (canonical == 'unsatisfied' || canonical == 'lost') {
      _lastCanonical = canonical;
      _filter.isActionable(canonical);
      return;
    }

    if (canonical != _lastCanonical) {
      if (_filter.isActionable(canonical)) {
        _lastCanonical = canonical;
        _controller?.add(null);
      }
    }
  }

  static String _statusToken(BridgeNetworkPathStatus status) {
    switch (status) {
      case BridgeNetworkPathStatus.satisfied:
        return 'satisfied';
      case BridgeNetworkPathStatus.unsatisfied:
        return 'unsatisfied';
      case BridgeNetworkPathStatus.lost:
        return 'lost';
    }
  }

  Future<void> _stopNativeStream() async {
    final sub = _nativeSubscription;
    _nativeSubscription = null;
    _hasBaseline = false;
    _lastCanonical = null;
    _filter.reset();
    await sub?.cancel();
  }
}

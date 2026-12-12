import 'dart:async';

import 'package:flutter/services.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

/// Native OS network path monitor backed by `NWPathMonitor` on iOS/macOS and
/// `ConnectivityManager.registerDefaultNetworkCallback` on Android via the
/// `sh.tunn/network_path` event channel.
///
/// Emits whenever the OS reports an actionable path fingerprint change
/// (including same-type roams such as Wi-Fi AP/gateway changes, cellular IP
/// handoffs, and VPN tunnel toggles), filtering benign refreshes (reordered
/// interfaces, duplicate entries, IPv6 link-local/multicast/unspecified churn)
/// via [NetworkPathChangeFilter]. Gracefully stays silent when the native
/// channel is not registered (e.g. unit tests or unsupported platforms).
///
/// On Android 11+, where SELinux blocks Go's `net.Interfaces()`, also listens
/// to `sh.tunn/network_interfaces` and forwards each `LinkProperties` JSON
/// snapshot to `tunn_netiface_set` in the embedded Go library.
class NativeNetworkConnectivity implements NetworkConnectivity {
  NativeNetworkConnectivity({
    EventChannel? channel,
    EventChannel? interfacesChannel,
    NetworkPathChangeFilter? filter,
    void Function(String interfacesJson)? onInterfacesChanged,
  }) : _channel = channel ?? const EventChannel(channelName),
       _interfacesChannel =
           interfacesChannel ?? const EventChannel(interfacesChannelName),
       _filter = filter ?? NetworkPathChangeFilter(),
       _onInterfacesChanged = onInterfacesChanged ?? _defaultPushInterfaces;

  static const String channelName = 'sh.tunn/network_path';
  static const String interfacesChannelName = 'sh.tunn/network_interfaces';

  final EventChannel _channel;
  final EventChannel _interfacesChannel;
  final NetworkPathChangeFilter _filter;
  final void Function(String interfacesJson) _onInterfacesChanged;
  StreamController<void>? _controller;
  StreamSubscription<dynamic>? _nativeSubscription;
  StreamSubscription<dynamic>? _interfacesSubscription;
  bool _disposed = false;

  static void _defaultPushInterfaces(String interfacesJson) {
    TunnDialLibrary.tryLoad()?.setNetworkInterfaces(interfacesJson);
  }

  /// Begins listening to `sh.tunn/network_interfaces` immediately (independent
  /// of [onNetworkChanged] listeners) so Go's `internal/netiface` has the
  /// platform interface snapshot before the first dial starts and keeps it
  /// fresh across listener attach/detach cycles until [dispose]. Idempotent.
  void startInterfaceSync() {
    if (_disposed || _interfacesSubscription != null) return;
    _interfacesSubscription = _interfacesChannel
        .receiveBroadcastStream()
        .handleError(
          (Object _) {},
          test: (dynamic error) => error is MissingPluginException,
        )
        .listen(
          (Object? event) {
            if (event is String) {
              _onInterfacesChanged(event);
            }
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
    _filter.reset();
    _nativeSubscription = _channel
        .receiveBroadcastStream()
        .handleError(
          (Object _) {},
          test: (dynamic error) => error is MissingPluginException,
        )
        .listen(
          (Object? event) {
            final raw = event is String ? event : (event?.toString() ?? '');
            if (_filter.isActionable(raw)) {
              _controller?.add(null);
            }
          },
          onError: (Object error, StackTrace stackTrace) {
            _controller?.addError(error, stackTrace);
          },
        );
  }

  Future<void> _stopNativeStream() async {
    final sub = _nativeSubscription;
    _nativeSubscription = null;
    _filter.reset();
    await sub?.cancel();
  }
}

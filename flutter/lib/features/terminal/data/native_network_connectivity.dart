import 'dart:async';

import 'package:flutter/services.dart';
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
class NativeNetworkConnectivity implements NetworkConnectivity {
  NativeNetworkConnectivity({
    EventChannel? channel,
    NetworkPathChangeFilter? filter,
  }) : _channel = channel ?? const EventChannel(channelName),
       _filter = filter ?? NetworkPathChangeFilter();

  static const String channelName = 'sh.tunn/network_path';

  final EventChannel _channel;
  final NetworkPathChangeFilter _filter;
  StreamController<void>? _controller;
  StreamSubscription<dynamic>? _nativeSubscription;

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

import 'package:flutter/services.dart';
import 'package:tunn_app/features/terminal/domain/network_connectivity.dart';

/// Native OS network path monitor backed by `NWPathMonitor` on iOS/macOS and
/// `ConnectivityManager.registerDefaultNetworkCallback` on Android via the
/// `sh.tunn/network_path` event channel.
///
/// Emits whenever the OS reports a changed satisfied path fingerprint (including
/// same-type roams such as Wi-Fi AP/gateway changes, cellular IP handoffs, and
/// VPN tunnel toggles). Gracefully stays silent when the native channel is not
/// registered (e.g. unit tests or unsupported platforms).
class NativeNetworkConnectivity implements NetworkConnectivity {
  NativeNetworkConnectivity({EventChannel? channel})
    : _channel = channel ?? const EventChannel(channelName);

  static const String channelName = 'sh.tunn/network_path';

  final EventChannel _channel;
  Stream<void>? _stream;

  @override
  Stream<void> get onNetworkChanged => _stream ??= _channel
      .receiveBroadcastStream()
      .handleError(
        (Object _) {},
        test: (dynamic error) => error is MissingPluginException,
      )
      .map<void>((_) {});
}

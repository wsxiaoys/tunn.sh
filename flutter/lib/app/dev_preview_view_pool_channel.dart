import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/browser_bridge.g.dart';

/// App-layer wrapper around the default (unsuffixed) Pigeon pool channels
/// ([TunnBrowserViewPoolHostApi] and [TunnBrowserViewPoolFlutterApi]).
///
/// Addresses parked native Dev Preview views by their stable `tabId`, across
/// every platform view.
class DevPreviewViewPoolChannel {
  DevPreviewViewPoolChannel({
    BinaryMessenger? binaryMessenger,
    this._onViewDead,
  }) : _binaryMessenger = binaryMessenger,
       _hostApi = TunnBrowserViewPoolHostApi(binaryMessenger: binaryMessenger) {
    _flutterApiHandler = _DevPreviewViewPoolFlutterApiHandler(this);
    TunnBrowserViewPoolFlutterApi.setUp(
      _flutterApiHandler,
      binaryMessenger: _binaryMessenger,
    );
  }

  final BinaryMessenger? _binaryMessenger;
  final TunnBrowserViewPoolHostApi _hostApi;
  final void Function(String tabId)? _onViewDead;
  late final _DevPreviewViewPoolFlutterApiHandler _flutterApiHandler;
  bool _disposed = false;

  /// Asks the native pool to destroy the parked view for [tabId].
  ///
  /// Gracefully degrades on platforms/tests where the native pool channel is
  /// not registered.
  Future<void> releaseView(String tabId) async {
    if (_disposed) return;
    try {
      await _hostApi.releaseView(tabId);
    } on MissingPluginException {
      // Native pool not registered (e.g. desktop/test environment).
    } on PlatformException {
      // Native channel unavailable or not yet implemented.
    }
  }

  /// Asks the native pool to destroy every parked view.
  ///
  /// Gracefully degrades on platforms/tests where the native pool channel is
  /// not registered.
  Future<void> releaseAllViews() async {
    if (_disposed) return;
    try {
      await _hostApi.releaseAllViews();
    } on MissingPluginException {
      // Native pool not registered (e.g. desktop/test environment).
    } on PlatformException {
      // Native channel unavailable or not yet implemented.
    }
  }

  void _handleViewDead(String tabId) {
    if (_disposed || tabId.isEmpty) return;
    _onViewDead?.call(tabId);
  }

  /// Tears down the native -> Dart [TunnBrowserViewPoolFlutterApi] handler.
  void dispose() {
    if (_disposed) return;
    _disposed = true;
    TunnBrowserViewPoolFlutterApi.setUp(
      null,
      binaryMessenger: _binaryMessenger,
    );
  }
}

class _DevPreviewViewPoolFlutterApiHandler
    implements TunnBrowserViewPoolFlutterApi {
  _DevPreviewViewPoolFlutterApiHandler(this._channel);

  final DevPreviewViewPoolChannel _channel;

  @override
  void onViewDead(String tabId) => _channel._handleViewDead(tabId);
}

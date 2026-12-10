import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';

typedef _ProxyBootstrapState = ({TunnSocksEndpoint? endpoint, bool failed});

/// App-layer [TerminalDevPreviewWebViewBridge] backed by [NativeBrowserView],
/// [NativeBrowserController], and the room's [BrowserSocksProxy].
class TerminalDevPreviewNativeBridge
    implements TerminalDevPreviewWebViewBridge {
  TerminalDevPreviewNativeBridge({
    required String initialUrl,
    required ValueChanged<String>? onUrlChanged,
    BrowserSocksProxy? socksProxy,
    Future<TunnSocksEndpoint> Function()? ensureProxy,
    ValueListenable<TunnSocksEndpoint?>? endpointListenable,
    NativeBrowserController? controller,
    bool? isIOS,
    bool? isAndroid,
  }) : _currentUrl = initialUrl,
       _onUrlChanged = onUrlChanged,
       _socksProxy = socksProxy,
       _ensureProxy = ensureProxy,
       _endpointListenable = endpointListenable,
       _controller = controller ?? NativeBrowserController(),
       _ownsController = controller == null,
       _isIOS = isIOS,
       _isAndroid = isAndroid,
       _proxyState = ValueNotifier<_ProxyBootstrapState>((
         endpoint: endpointListenable?.value ?? socksProxy?.endpoint,
         failed: false,
       )) {
    _controller.navigation.addListener(_handleNavigationChanged);
    _endpointListenable?.addListener(_handleEndpointListenableChanged);
    if (_proxyState.value.endpoint == null && _ensureProxy != null) {
      unawaited(_bootstrapProxy());
    }
  }

  static const Key proxyErrorKey = Key('terminal_dev_preview_proxy_error');

  String _currentUrl;
  final ValueChanged<String>? _onUrlChanged;
  final BrowserSocksProxy? _socksProxy;
  final Future<TunnSocksEndpoint> Function()? _ensureProxy;
  final ValueListenable<TunnSocksEndpoint?>? _endpointListenable;
  final NativeBrowserController _controller;
  final bool _ownsController;
  final bool? _isIOS;
  final bool? _isAndroid;
  final ValueNotifier<_ProxyBootstrapState> _proxyState;

  String? _lastReportedUrl;
  String? _pendingUrl;
  bool _disposed = false;

  /// Exposes the underlying controller for diagnostics and tests.
  NativeBrowserController get controller => _controller;

  Future<void> _bootstrapProxy() async {
    final ensure = _ensureProxy;
    if (ensure == null || _disposed) return;
    try {
      final endpoint = await ensure();
      if (_disposed) return;
      _proxyState.value = (endpoint: endpoint, failed: false);
      if (_controller.viewId != null) {
        await _controller.updateProxy(
          host: endpoint.host,
          port: endpoint.port,
          user: endpoint.user,
          password: endpoint.password,
        );
        final queued = _pendingUrl;
        if (queued != null && queued.isNotEmpty) {
          _pendingUrl = null;
          await _controller.loadUrl(queued);
        }
      }
    } catch (_) {
      if (_disposed) return;
      final fallback = _endpointListenable?.value ?? _socksProxy?.endpoint;
      _proxyState.value = (endpoint: fallback, failed: fallback == null);
    }
  }

  void _handleEndpointListenableChanged() {
    if (_disposed) return;
    final endpoint = _endpointListenable?.value;
    if (endpoint == null) return;
    _proxyState.value = (endpoint: endpoint, failed: false);
    if (_controller.viewId != null) {
      unawaited(
        _controller.updateProxy(
          host: endpoint.host,
          port: endpoint.port,
          user: endpoint.user,
          password: endpoint.password,
        ),
      );
    }
  }

  void _handleNavigationChanged() {
    if (_disposed) return;
    final url = _controller.navigation.value?.url;
    if (url == null || url.isEmpty || url == _lastReportedUrl) {
      return;
    }
    _currentUrl = url;
    _lastReportedUrl = url;
    _onUrlChanged?.call(url);
  }

  @override
  Widget buildView(BuildContext context) {
    if (_ensureProxy == null && _endpointListenable == null) {
      final endpoint = _socksProxy?.endpoint;
      return _buildNativeView(endpoint);
    }
    return ValueListenableBuilder<_ProxyBootstrapState>(
      valueListenable: _proxyState,
      builder: (context, state, _) {
        final effective =
            state.endpoint ??
            _endpointListenable?.value ??
            _socksProxy?.endpoint;
        if (effective == null && !state.failed && _ensureProxy != null) {
          return const Center(
            child: SizedBox(
              width: 20,
              height: 20,
              child: CircularProgressIndicator(strokeWidth: 2),
            ),
          );
        }
        if (effective == null && state.failed) {
          return const Center(
            key: proxyErrorKey,
            child: Padding(
              padding: EdgeInsets.all(24),
              child: Text(
                'Dev Preview proxy unavailable',
                textAlign: TextAlign.center,
              ),
            ),
          );
        }
        return _buildNativeView(effective);
      },
    );
  }

  Widget _buildNativeView(TunnSocksEndpoint? endpoint) {
    final initialUrl = _pendingUrl ?? _currentUrl;
    return NativeBrowserView(
      controller: _controller,
      proxyHost: endpoint?.host ?? '',
      proxyPort: endpoint?.port ?? 0,
      proxyUser: endpoint?.user ?? '',
      proxyPass: endpoint?.password ?? '',
      initialUrl: initialUrl.isEmpty ? null : initialUrl,
      isIOS: _isIOS,
      isAndroid: _isAndroid,
    );
  }

  @override
  Future<void> loadUrl(String url) async {
    if (_disposed) return;
    _currentUrl = url;
    _pendingUrl = url;
    if (_controller.viewId == null) {
      return;
    }
    _pendingUrl = null;
    await _controller.loadUrl(url);
  }

  @override
  Future<void> reload() async {
    if (_disposed) return;
    await _controller.reload();
  }

  @override
  Future<Uint8List?> takeSnapshot() async {
    if (_disposed) return null;
    return _controller.takeSnapshot();
  }

  @override
  Future<TerminalDevPreviewSelection?> readTextSelection() async {
    if (_disposed) return null;
    final raw = await _controller.evaluateJavaScript(devPreviewReadSelectionJs);
    return parseDevPreviewSelectionJson(
      raw,
      defaultKind: TerminalDevPreviewCommentTargetKind.text,
    );
  }

  @override
  Future<void> setElementPickerEnabled(bool enabled) async {
    if (_disposed) return;
    await _controller.evaluateJavaScript(
      enabled
          ? devPreviewEnableElementPickerJs
          : devPreviewDisableElementPickerJs,
    );
  }

  @override
  Future<TerminalDevPreviewSelection?> consumePickedElement() async {
    if (_disposed) return null;
    final raw = await _controller.evaluateJavaScript(
      devPreviewConsumePickedElementJs,
    );
    return parseDevPreviewSelectionJson(
      raw,
      defaultKind: TerminalDevPreviewCommentTargetKind.element,
    );
  }

  @override
  Future<void> dispose() async {
    if (_disposed) return;
    _disposed = true;
    _controller.navigation.removeListener(_handleNavigationChanged);
    _endpointListenable?.removeListener(_handleEndpointListenableChanged);
    _proxyState.dispose();
    if (_ownsController) {
      _controller.dispose();
    }
  }
}

/// Convenience helper for `AppShell` to build a [TerminalDevPreviewBridgeFactory]
/// bound to the room's [BrowserSocksProxy].
TerminalDevPreviewBridgeFactory createTerminalDevPreviewNativeBridgeFactory({
  BrowserSocksProxy? socksProxy,
  Future<TunnSocksEndpoint> Function()? ensureProxy,
  ValueListenable<TunnSocksEndpoint?>? endpointListenable,
}) {
  return ({
    required String initialUrl,
    required ValueChanged<String>? onUrlChanged,
  }) => TerminalDevPreviewNativeBridge(
    initialUrl: initialUrl,
    onUrlChanged: onUrlChanged,
    socksProxy: socksProxy,
    ensureProxy: ensureProxy,
    endpointListenable: endpointListenable,
  );
}

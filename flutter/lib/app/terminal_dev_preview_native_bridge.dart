import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:tunn_app/features/browser/domain/browser_socks_proxy.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/native_browser_view.dart';
import 'package:tunn_app/features/terminal/domain/terminal_dev_preview_model.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_dev_preview_bridge.dart';

typedef _ProxyBootstrapState = ({TunnSocksEndpoint? endpoint, bool failed});

/// App-layer [TerminalDevPreviewWebViewBridge] backed by [NativeBrowserView],
/// [BrowserWorkspaceController] (ephemeral [BrowserTab]s), and the room's
/// [BrowserSocksProxy].
class TerminalDevPreviewNativeBridge
    implements TerminalDevPreviewWebViewBridge {
  TerminalDevPreviewNativeBridge({
    required String initialUrl,
    required ValueChanged<String>? onUrlChanged,
    BrowserWorkspaceController? workspace,
    BrowserTab? tab,
    BrowserSocksProxy? socksProxy,
    Future<TunnSocksEndpoint> Function()? ensureProxy,
    ValueListenable<TunnSocksEndpoint?>? endpointListenable,
    NativeBrowserController? controller,
    bool? isIOS,
    bool? isAndroid,
  }) : _currentUrl = initialUrl,
       _onUrlChanged = onUrlChanged,
       _workspace = workspace,
       _tab = tab,
       _socksProxy = socksProxy,
       _ensureProxy = ensureProxy,
       _endpointListenable = endpointListenable,
       _driver = tab?.driver ?? controller ?? NativeBrowserController(),
       _ownsController = tab == null && controller == null,
       _isIOS = isIOS,
       _isAndroid = isAndroid,
       _proxyState = ValueNotifier<_ProxyBootstrapState>((
         endpoint:
             endpointListenable?.value ??
             workspace?.endpoint ??
             socksProxy?.endpoint,
         failed: false,
       )) {
    _driver.navigation.addListener(_handleNavigationChanged);
    _endpointListenable?.addListener(_handleEndpointListenableChanged);
    if (_proxyState.value.endpoint == null && _ensureProxy != null) {
      unawaited(_bootstrapProxy());
    }
  }

  static const Key proxyErrorKey = Key('terminal_dev_preview_proxy_error');

  String _currentUrl;
  final ValueChanged<String>? _onUrlChanged;
  final BrowserWorkspaceController? _workspace;
  final BrowserTab? _tab;
  final BrowserSocksProxy? _socksProxy;
  final Future<TunnSocksEndpoint> Function()? _ensureProxy;
  final ValueListenable<TunnSocksEndpoint?>? _endpointListenable;
  final BrowserWebViewDriver _driver;
  final bool _ownsController;
  final bool? _isIOS;
  final bool? _isAndroid;
  final ValueNotifier<_ProxyBootstrapState> _proxyState;

  String? _lastReportedUrl;
  String? _pendingUrl;
  bool _disposed = false;
  bool _controllerDisposed = false;

  @override
  String? get tabId => _tab?.id;

  /// Exposes the underlying [NativeBrowserController] for diagnostics and tests.
  NativeBrowserController get controller => _driver as NativeBrowserController;

  NativeBrowserController? get _nativeController =>
      _driver is NativeBrowserController ? _driver : null;

  Future<void> _bootstrapProxy() async {
    final ensure = _ensureProxy;
    if (ensure == null || _disposed) return;
    try {
      final endpoint = await ensure();
      if (_disposed) return;
      _proxyState.value = (endpoint: endpoint, failed: false);
      final native = _nativeController;
      if (native == null || native.viewId != null) {
        await _driver.updateProxy(
          host: endpoint.host,
          port: endpoint.port,
          user: endpoint.user,
          password: endpoint.password,
        );
        final queued = _pendingUrl;
        if (queued != null && queued.isNotEmpty) {
          _pendingUrl = null;
          if (_tab != null) {
            await _tab.navigate(queued);
          } else {
            await _driver.loadUrl(queued);
          }
        }
      }
    } catch (_) {
      if (_disposed) return;
      final fallback =
          _endpointListenable?.value ??
          _workspace?.endpoint ??
          _socksProxy?.endpoint;
      _proxyState.value = (endpoint: fallback, failed: fallback == null);
    }
  }

  void _handleEndpointListenableChanged() {
    if (_disposed) return;
    final endpoint = _endpointListenable?.value;
    if (endpoint == null) return;
    _proxyState.value = (endpoint: endpoint, failed: false);
    final native = _nativeController;
    if (native == null || native.viewId != null) {
      unawaited(
        _driver.updateProxy(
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
    final url = _driver.navigation.value?.url;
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
      final endpoint = _workspace?.endpoint ?? _socksProxy?.endpoint;
      return _buildNativeView(endpoint);
    }
    return ValueListenableBuilder<_ProxyBootstrapState>(
      valueListenable: _proxyState,
      builder: (context, state, _) {
        final effective =
            state.endpoint ??
            _endpointListenable?.value ??
            _workspace?.endpoint ??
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
    final native = _nativeController;
    if (native == null) {
      return SizedBox.shrink(
        key: ValueKey('dev-preview-driver-${_tab?.id ?? 'standalone'}'),
      );
    }
    final initialUrl = _pendingUrl ?? _currentUrl;
    return NativeBrowserView(
      key: _tab == null ? null : ValueKey('dev-preview-tab-${_tab.id}'),
      controller: native,
      proxyHost: endpoint?.host ?? '',
      proxyPort: endpoint?.port ?? 0,
      proxyUser: endpoint?.user ?? '',
      proxyPass: endpoint?.password ?? '',
      initialUrl: initialUrl.isEmpty ? null : initialUrl,
      tabId: _tab?.id,
      isIOS: _isIOS,
      isAndroid: _isAndroid,
    );
  }

  @override
  Future<void> loadUrl(String url) async {
    if (_disposed) return;
    _currentUrl = url;
    _pendingUrl = url;
    final native = _nativeController;
    if (native != null && native.viewId == null) {
      return;
    }
    _pendingUrl = null;
    if (_tab != null) {
      await _tab.navigate(url);
    } else {
      await _driver.loadUrl(url);
    }
  }

  @override
  Future<void> reload() async {
    if (_disposed) return;
    await _driver.reload();
  }

  @override
  Future<Uint8List?> takeSnapshot() async {
    if (_disposed) return null;
    return _driver.takeSnapshot();
  }

  @override
  Future<TerminalDevPreviewSelection?> readTextSelection() async {
    if (_disposed) return null;
    final raw = await _driver.evaluateJavaScript(devPreviewReadSelectionJs);
    return parseDevPreviewSelectionJson(
      raw,
      defaultKind: TerminalDevPreviewCommentTargetKind.text,
    );
  }

  @override
  Future<void> setElementPickerEnabled(bool enabled) async {
    if (_disposed) return;
    await _driver.evaluateJavaScript(
      enabled
          ? devPreviewEnableElementPickerJs
          : devPreviewDisableElementPickerJs,
    );
  }

  @override
  Future<TerminalDevPreviewSelection?> consumePickedElement() async {
    if (_disposed) return null;
    final raw = await _driver.evaluateJavaScript(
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
    _driver.navigation.removeListener(_handleNavigationChanged);
    _endpointListenable?.removeListener(_handleEndpointListenableChanged);
    _proxyState.dispose();
  }

  @override
  Future<void> close() async {
    await dispose();
    if (_ownsController && !_controllerDisposed) {
      _controllerDisposed = true;
      _nativeController?.dispose();
    }
    final workspace = _workspace;
    final tab = _tab;
    if (workspace != null && tab != null) {
      await workspace.closeEphemeralTab(tab.id);
    }
  }
}

/// Convenience helper for `AppShell` to build a [TerminalDevPreviewBridgeFactory]
/// bound to [BrowserWorkspaceController] (ephemeral tabs) and the room's
/// [BrowserSocksProxy].
TerminalDevPreviewBridgeFactory createTerminalDevPreviewNativeBridgeFactory({
  BrowserWorkspaceController? workspace,
  BrowserSocksProxy? socksProxy,
  Future<TunnSocksEndpoint> Function()? ensureProxy,
  ValueListenable<TunnSocksEndpoint?>? endpointListenable,
}) {
  return ({
    required String initialUrl,
    required ValueChanged<String>? onUrlChanged,
    String? tabId,
  }) {
    if (workspace != null) {
      final existing = tabId == null ? null : workspace.ephemeralTab(tabId);
      final tab = existing ?? workspace.openEphemeralTab(url: initialUrl);
      final effectiveUrl = (existing != null && existing.url.isNotEmpty)
          ? existing.url
          : initialUrl;
      return TerminalDevPreviewNativeBridge(
        initialUrl: effectiveUrl,
        onUrlChanged: onUrlChanged,
        workspace: workspace,
        tab: tab,
        socksProxy: socksProxy,
        ensureProxy: ensureProxy,
        endpointListenable: endpointListenable,
      );
    }
    return TerminalDevPreviewNativeBridge(
      initialUrl: initialUrl,
      onUrlChanged: onUrlChanged,
      socksProxy: socksProxy,
      ensureProxy: ensureProxy,
      endpointListenable: endpointListenable,
    );
  };
}

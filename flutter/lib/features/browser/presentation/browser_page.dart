import 'dart:async';

import 'package:conduit/core/presentation/tunn_brand.dart';
import 'package:conduit/core/theme/app_palette.dart';
import 'package:conduit/features/browser/data/tunn_socks_proxy.dart';
import 'package:conduit/features/browser/presentation/browser_controller.dart';
import 'package:conduit/features/browser/presentation/native_browser_view.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:flutter/material.dart';

/// The ports offered as one-tap chips when launching a node's dev server.
const List<int> defaultBrowserPorts = <int>[3000, 5173, 8000, 8080];

/// The standalone Browser: a back-to-room button, an editable address bar with
/// submit-on-Enter, a thin progress line, back/forward/reload controls, a
/// room-node `.tunn` quick launcher, an empty home state with online nodes and
/// recent URLs, an error overlay with Retry, and the native `WKWebView` routed
/// through the room's SOCKS5 proxy.
class BrowserPage extends StatefulWidget {
  const BrowserPage({
    required this.controller,
    required this.nodes,
    required this.palette,
    this.initialUrl,
    this.presetNode,
    this.quickPorts = defaultBrowserPorts,
    super.key,
  });

  /// The page's state and behavior: URL, navigation state, recents, and the
  /// proxy lifecycle.
  final BrowserController controller;

  /// The room's nodes, for the home state and the node quick launcher. Only the
  /// online nodes are offered.
  final List<RoomNode> nodes;

  /// The active palette, so the backdrop matches the rest of the app.
  final AppPalette palette;

  /// A URL to open as soon as the page appears, or null for the empty home
  /// state.
  final String? initialUrl;

  /// A node whose port picker opens on first paint, or null. Used by the
  /// per-node Browser action; ignored when [initialUrl] is set.
  final RoomNode? presetNode;

  /// The one-tap ports offered in the node launcher.
  final List<int> quickPorts;

  @override
  State<BrowserPage> createState() => _BrowserPageState();
}

class _BrowserPageState extends State<BrowserPage> {
  final TextEditingController _addressController = TextEditingController();
  final FocusNode _addressFocus = FocusNode();

  /// The status we last rebuilt for. Navigation events must not rebuild the
  /// platform view (which would recreate the native web view), so only a
  /// status change — which swaps the body between spinner / placeholder /
  /// web view — triggers a setState here.
  late BrowserProxyStatus _status = widget.controller.status;

  /// The memoized web view widget, so a body rebuild reuses the same element
  /// (and its live platform view) instead of recreating it.
  Widget? _webView;

  @override
  void initState() {
    super.initState();
    widget.controller.addListener(_onControllerChanged);
    WidgetsBinding.instance.addPostFrameCallback((_) => _openInitialTarget());
  }

  @override
  void dispose() {
    widget.controller.removeListener(_onControllerChanged);
    _addressController.dispose();
    _addressFocus.dispose();
    super.dispose();
  }

  void _onControllerChanged() {
    // Keep the address bar in step with the web view, unless the user is
    // editing it right now.
    if (!_addressFocus.hasFocus) {
      final url = widget.controller.url;
      if (url.isNotEmpty && _addressController.text != url) {
        _addressController.text = url;
      }
    }
    if (widget.controller.status != _status) {
      _status = widget.controller.status;
      if (mounted) {
        setState(() {});
      }
    }
  }

  void _openInitialTarget() {
    if (!mounted) {
      return;
    }
    final initial = widget.initialUrl;
    if (initial != null && initial.trim().isNotEmpty) {
      _addressController.text = normalizeBrowserUrl(initial);
      unawaited(widget.controller.load(initial));
      return;
    }
    final preset = widget.presetNode;
    if (preset != null) {
      unawaited(_launchNode(preset));
    }
  }

  List<RoomNode> get _onlineNodes =>
      [for (final node in widget.nodes) if (node.online) node];

  void _submit(String value) {
    final url = normalizeBrowserUrl(value);
    if (url.isEmpty) {
      return;
    }
    _addressController.text = url;
    _addressFocus.unfocus();
    unawaited(widget.controller.load(url));
  }

  Future<void> _launchNode(RoomNode node) async {
    final port = await showBrowserPortSheet(
      context,
      node: node,
      ports: widget.quickPorts,
    );
    if (port == null) {
      return;
    }
    await widget.controller.load('${node.name}.tunn:$port');
  }

  Future<void> _openNodePicker() async {
    final node = await showModalBottomSheet<RoomNode>(
      context: context,
      showDragHandle: true,
      builder: (context) => _NodesSheet(nodes: _onlineNodes),
    );
    if (node == null) {
      return;
    }
    await _launchNode(node);
  }

  @override
  Widget build(BuildContext context) {
    final controller = widget.controller;
    return Scaffold(
      appBar: AppBar(
        leading: IconButton(
          tooltip: 'Room',
          icon: const Icon(Icons.arrow_back_rounded),
          onPressed: () => Navigator.of(context).maybePop(),
        ),
        titleSpacing: 0,
        title: _AddressBar(
          controller: _addressController,
          focusNode: _addressFocus,
          onSubmitted: _submit,
        ),
        actions: [
          ListenableBuilder(
            listenable: controller,
            builder: (context, _) => IconButton(
              tooltip: controller.isLoading ? 'Stop loading' : 'Reload page',
              icon: Icon(
                controller.isLoading
                    ? Icons.close_rounded
                    : Icons.refresh_rounded,
              ),
              onPressed: !controller.hasPage
                  ? null
                  : () => unawaited(
                      controller.isLoading ? controller.stop() : controller.reload(),
                    ),
            ),
          ),
        ],
        bottom: PreferredSize(
          preferredSize: const Size.fromHeight(2),
          child: ListenableBuilder(
            listenable: controller,
            builder: (context, _) => SizedBox(
              height: 2,
              child: controller.isLoading
                  ? LinearProgressIndicator(
                      minHeight: 2,
                      value: controller.progress > 0 && controller.progress < 1
                          ? controller.progress
                          : null,
                    )
                  : null,
            ),
          ),
        ),
      ),
      body: TunnBackdrop(
        palette: widget.palette,
        child: SafeArea(
          child: ListenableBuilder(
            listenable: controller,
            builder: (context, _) => _buildBody(context),
          ),
        ),
      ),
      bottomNavigationBar: ListenableBuilder(
        listenable: controller,
        builder: (context, _) => _toolbar(context),
      ),
    );
  }

  Widget _buildBody(BuildContext context) {
    final controller = widget.controller;
    switch (controller.status) {
      case BrowserProxyStatus.idle:
      case BrowserProxyStatus.starting:
        return const Center(child: CircularProgressIndicator());
      case BrowserProxyStatus.unavailable:
        return _UnavailableState(
          message: controller.unavailableMessage,
          onRetry: () => unawaited(controller.ensureProxy()),
        );
      case BrowserProxyStatus.ready:
        if (!controller.hasPage) {
          return _home(context);
        }
        return _page(context);
    }
  }

  Widget _home(BuildContext context) {
    final theme = Theme.of(context);
    final nodes = _onlineNodes;
    final recents = widget.controller.recentUrls;
    return ListView(
      padding: const EdgeInsets.fromLTRB(18, 16, 18, 32),
      children: [
        const TunnSectionLabel('Nodes'),
        const SizedBox(height: 10),
        if (nodes.isEmpty)
          Text(
            'No nodes are online in this room yet.',
            style: theme.textTheme.bodyMedium?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          )
        else
          for (final node in nodes) ...[
            _NodeLaunchTile(
              node: node,
              onTap: () => unawaited(_launchNode(node)),
            ),
            const SizedBox(height: 8),
          ],
        const SizedBox(height: 20),
        const TunnSectionLabel('Recent'),
        const SizedBox(height: 10),
        if (recents.isEmpty)
          Text(
            'Nothing yet — type an address above or pick a node.',
            style: theme.textTheme.bodyMedium?.copyWith(
              color: theme.colorScheme.onSurfaceVariant,
            ),
          )
        else
          for (final url in recents)
            _RecentTile(url: url, onTap: () => unawaited(widget.controller.load(url))),
      ],
    );
  }

  Widget _page(BuildContext context) {
    final endpoint = widget.controller.endpoint;
    final error = widget.controller.lastError;
    final children = <Widget>[];
    if (endpoint != null) {
      children.add(Positioned.fill(child: _buildWebView(endpoint)));
    }
    if (error != null) {
      children.add(
        Positioned(
          key: const ValueKey('browser-error'),
          left: 0,
          right: 0,
          top: 0,
          child: _ErrorBanner(
            error: error,
            hint: browserLoadErrorHint(error, widget.nodes),
            onRetry: () => unawaited(widget.controller.retry()),
          ),
        ),
      );
    }
    return Stack(children: children);
  }

  Widget _buildWebView(TunnSocksEndpoint endpoint) {
    final native = widget.controller.nativeController;
    if (native == null) {
      return const _UnsupportedBrowserBody();
    }
    return _webView ??= NativeBrowserView(
      key: const ValueKey('browser-webview'),
      controller: native,
      proxyHost: endpoint.host,
      proxyPort: endpoint.port,
      proxyUser: endpoint.user,
      proxyPass: endpoint.password,
      initialUrl: widget.controller.url.isEmpty ? null : widget.controller.url,
    );
  }

  Widget _toolbar(BuildContext context) {
    final controller = widget.controller;
    return BottomAppBar(
      height: 56,
      padding: EdgeInsets.zero,
      child: Row(
        children: [
          const SizedBox(width: 4),
          IconButton(
            tooltip: 'Back',
            icon: const Icon(Icons.arrow_back_ios_new_rounded),
            onPressed:
                controller.canGoBack ? () => unawaited(controller.goBack()) : null,
          ),
          IconButton(
            tooltip: 'Forward',
            icon: const Icon(Icons.arrow_forward_ios_rounded),
            onPressed: controller.canGoForward
                ? () => unawaited(controller.goForward())
                : null,
          ),
          IconButton(
            tooltip: 'Reload',
            icon: const Icon(Icons.refresh_rounded),
            onPressed:
                controller.hasPage ? () => unawaited(controller.reload()) : null,
          ),
          const Spacer(),
          TextButton.icon(
            onPressed: () => unawaited(_openNodePicker()),
            icon: const Icon(Icons.public_rounded),
            label: const Text('Nodes'),
          ),
          const SizedBox(width: 8),
        ],
      ),
    );
  }
}

/// The editable address bar. It shows a clear button while it has text and
/// submits on Enter.
class _AddressBar extends StatelessWidget {
  const _AddressBar({
    required this.controller,
    required this.focusNode,
    required this.onSubmitted,
  });

  final TextEditingController controller;
  final FocusNode focusNode;
  final ValueChanged<String> onSubmitted;

  @override
  Widget build(BuildContext context) {
    return Padding(
      padding: const EdgeInsets.symmetric(vertical: 6),
      child: TextField(
        controller: controller,
        focusNode: focusNode,
        keyboardType: TextInputType.url,
        textInputAction: TextInputAction.go,
        autocorrect: false,
        enableSuggestions: false,
        onSubmitted: onSubmitted,
        decoration: InputDecoration(
          isDense: true,
          hintText: 'laptop.tunn:8080',
          prefixIcon: const Icon(Icons.language_rounded, size: 18),
          prefixIconConstraints: const BoxConstraints(minWidth: 38),
          border: OutlineInputBorder(
            borderRadius: BorderRadius.circular(10),
          ),
          suffixIcon: ValueListenableBuilder<TextEditingValue>(
            valueListenable: controller,
            builder: (context, value, _) => value.text.isEmpty
                ? const SizedBox.shrink()
                : IconButton(
                    tooltip: 'Clear',
                    icon: const Icon(Icons.close_rounded, size: 18),
                    onPressed: () {
                      controller.clear();
                      focusNode.requestFocus();
                    },
                  ),
          ),
          suffixIconConstraints: const BoxConstraints(minWidth: 38),
        ),
      ),
    );
  }
}

/// One online node in the home state: tapping it opens the port picker.
class _NodeLaunchTile extends StatelessWidget {
  const _NodeLaunchTile({required this.node, required this.onTap});

  final RoomNode node;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: ListTile(
        onTap: onTap,
        leading: const Icon(Icons.computer_rounded),
        title: Text(
          node.name,
          style: theme.textTheme.titleMedium?.copyWith(
            fontWeight: FontWeight.w700,
          ),
        ),
        subtitle: Text(
          node.platform.isEmpty ? 'online' : node.platform,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
        ),
        trailing: const Icon(Icons.public_rounded),
      ),
    );
  }
}

/// One recent URL in the home state.
class _RecentTile extends StatelessWidget {
  const _RecentTile({required this.url, required this.onTap});

  final String url;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Card(
      elevation: 0,
      color: theme.colorScheme.surfaceContainerHighest,
      child: ListTile(
        onTap: onTap,
        leading: const Icon(Icons.history_rounded),
        title: Text(
          url,
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: theme.textTheme.bodyMedium?.copyWith(fontFamily: 'monospace'),
        ),
      ),
    );
  }
}

/// The node list shown by the toolbar's Nodes button.
class _NodesSheet extends StatelessWidget {
  const _NodesSheet({required this.nodes});

  final List<RoomNode> nodes;

  @override
  Widget build(BuildContext context) {
    return SafeArea(
      child: Column(
        mainAxisSize: MainAxisSize.min,
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          const Padding(
            padding: EdgeInsets.fromLTRB(18, 4, 18, 10),
            child: TunnSectionLabel('Open a node'),
          ),
          if (nodes.isEmpty)
            const Padding(
              padding: EdgeInsets.fromLTRB(18, 0, 18, 24),
              child: Text('No nodes are online in this room yet.'),
            )
          else
            for (final node in nodes)
              ListTile(
                leading: const Icon(Icons.computer_rounded),
                title: Text(node.name),
                subtitle: Text(node.platform.isEmpty ? 'online' : node.platform),
                onTap: () => Navigator.of(context).pop(node),
              ),
          const SizedBox(height: 8),
        ],
      ),
    );
  }
}

/// The port picker for one node: quick chips plus a custom port field. Pops the
/// chosen port, or null when dismissed.
class BrowserPortSheet extends StatefulWidget {
  const BrowserPortSheet({
    required this.node,
    required this.ports,
    super.key,
  });

  final RoomNode node;
  final List<int> ports;

  @override
  State<BrowserPortSheet> createState() => _BrowserPortSheetState();
}

class _BrowserPortSheetState extends State<BrowserPortSheet> {
  final TextEditingController _portController = TextEditingController();

  @override
  void dispose() {
    _portController.dispose();
    super.dispose();
  }

  void _submitCustom() {
    final port = int.tryParse(_portController.text.trim());
    if (port == null || port <= 0 || port > 65535) {
      return;
    }
    Navigator.of(context).pop(port);
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return SafeArea(
      child: Padding(
        padding: const EdgeInsets.fromLTRB(18, 4, 18, 18),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Text(
              widget.node.name,
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: 2),
            Text(
              'Pick a port to open http://${widget.node.name}.tunn:<port>',
              style: theme.textTheme.bodySmall?.copyWith(
                color: theme.colorScheme.onSurfaceVariant,
              ),
            ),
            const SizedBox(height: 14),
            Wrap(
              spacing: 8,
              runSpacing: 8,
              children: [
                for (final port in widget.ports)
                  ActionChip(
                    label: Text('$port'),
                    onPressed: () => Navigator.of(context).pop(port),
                  ),
              ],
            ),
            const SizedBox(height: 14),
            Row(
              children: [
                Expanded(
                  child: TextField(
                    controller: _portController,
                    keyboardType: TextInputType.number,
                    textInputAction: TextInputAction.go,
                    onSubmitted: (_) => _submitCustom(),
                    decoration: const InputDecoration(
                      isDense: true,
                      labelText: 'Custom port',
                      border: OutlineInputBorder(),
                    ),
                  ),
                ),
                const SizedBox(width: 10),
                FilledButton(
                  onPressed: _submitCustom,
                  child: const Text('Open'),
                ),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

/// Shows the port picker for [node] and resolves with the chosen port, or null.
Future<int?> showBrowserPortSheet(
  BuildContext context, {
  required RoomNode node,
  required List<int> ports,
}) {
  return showModalBottomSheet<int>(
    context: context,
    isScrollControlled: true,
    showDragHandle: true,
    // Flutter's modal bottom sheet does not apply viewInsets on its own, so
    // pad by the keyboard height to keep the custom-port field above it.
    builder: (context) => Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: BrowserPortSheet(node: node, ports: ports),
    ),
  );
}

/// The load-failure overlay: the message, an optional hint, and Retry.
class _ErrorBanner extends StatelessWidget {
  const _ErrorBanner({
    required this.error,
    required this.hint,
    required this.onRetry,
  });

  final BrowserLoadError error;
  final String? hint;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final danger = theme.colorScheme.error;
    return Material(
      color: theme.colorScheme.errorContainer,
      child: Padding(
        padding: const EdgeInsets.fromLTRB(14, 10, 8, 10),
        child: Row(
          crossAxisAlignment: CrossAxisAlignment.start,
          children: [
            Icon(Icons.error_outline_rounded, color: danger),
            const SizedBox(width: 10),
            Expanded(
              child: Column(
                crossAxisAlignment: CrossAxisAlignment.start,
                children: [
                  Text(
                    'Could not load ${error.url}',
                    style: theme.textTheme.bodyMedium?.copyWith(
                      fontWeight: FontWeight.w700,
                    ),
                  ),
                  const SizedBox(height: 2),
                  Text(error.message, style: theme.textTheme.bodySmall),
                  if (hint != null) ...[
                    const SizedBox(height: 4),
                    Text(
                      hint!,
                      style: theme.textTheme.bodySmall?.copyWith(color: danger),
                    ),
                  ],
                ],
              ),
            ),
            TextButton(onPressed: onRetry, child: const Text('Retry')),
          ],
        ),
      ),
    );
  }
}

/// The proxy could not start (native engine missing or a bridge error).
class _UnavailableState extends StatelessWidget {
  const _UnavailableState({required this.message, required this.onRetry});

  final String message;
  final VoidCallback onRetry;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              Icons.public_off_rounded,
              size: 40,
              color: theme.colorScheme.error,
            ),
            const SizedBox(height: 12),
            const Text(
              'Browsing is unavailable',
              style: TextStyle(fontWeight: FontWeight.w700),
            ),
            const SizedBox(height: 6),
            Text(message, textAlign: TextAlign.center),
            const SizedBox(height: 16),
            FilledButton(onPressed: onRetry, child: const Text('Retry')),
          ],
        ),
      ),
    );
  }
}

/// Rendered where no native platform view is available (a test, or a build
/// without the iOS/macOS `WKWebView` factory).
class _UnsupportedBrowserBody extends StatelessWidget {
  const _UnsupportedBrowserBody();

  @override
  Widget build(BuildContext context) {
    return const Center(
      child: Text(
        'Browsing is available on iOS and macOS.',
        textAlign: TextAlign.center,
      ),
    );
  }
}

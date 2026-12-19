import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Outcome returned by [showNetworkSheet] (and `showBrowserExitSheet`).
///
/// Distinguishes explicitly picking "Direct (Off)" ([BrowserExitSelection.direct])
/// from dismissing the sheet without making a change (`null` return).
class BrowserExitSelection {
  const BrowserExitSelection.direct() : nodeName = null;
  const BrowserExitSelection.node(String this.nodeName);

  /// Selected exit node name, or `null` when Direct (Off) was chosen.
  final String? nodeName;

  @override
  bool operator ==(Object other) =>
      other is BrowserExitSelection && other.nodeName == nodeName;

  @override
  int get hashCode => nodeName.hashCode;

  @override
  String toString() => nodeName == null
      ? 'BrowserExitSelection.direct()'
      : 'BrowserExitSelection.node($nodeName)';
}

/// Concise live summary of the current Exit / System VPN state for the Room
/// settings menu subtitle (e.g. `Direct`, `tokyo-vps`, `VPN · tokyo-vps`, or
/// `System VPN`).
String formatNetworkSummary({
  required String? exitNodeName,
  required bool vpnModeEnabled,
}) {
  final node = exitNodeName?.trim();
  final hasNode = node != null && node.isNotEmpty;
  if (vpnModeEnabled) {
    return hasNode ? 'VPN · $node' : 'System VPN';
  }
  return hasNode ? node : 'Direct';
}

/// Opens the shared app-level [NetworkSheet] modal bottom sheet on the root
/// navigator so all entry points (Room settings menu, Browser address bar pill,
/// BrowserHubSheet URL bar pill) present consistently over the bottom tab bar
/// without switching tabs.
///
/// Returns a [BrowserExitSelection] when the user taps an exit option, or
/// `null` when the sheet is dismissed without changing the exit node.
Future<BrowserExitSelection?> showNetworkSheet(
  BuildContext context, {
  required List<RoomNode> nodes,
  required String? selectedNodeName,
  required BrowserExitStatus status,
  Future<String?> Function(String? nodeName)? onSelectExitNode,
  String exitRoute = '',
  ValueChanged<String>? onExitRouteChanged,
  bool vpnModeEnabled = false,
  bool vpnProfileInstalled = false,
  bool vpnPermissionDenied = false,
  bool vpnBusy = false,
  String? vpnError,
  Future<String?> Function(bool enabled)? onToggleVpnMode,
  ValueChanged<bool>? onVpnModeChanged,
  Map<String, bool> rewriteHostOrigins = const <String, bool>{},
  void Function(String origin, bool enabled)? onToggleRewriteHostOrigin,
  Listenable? refreshListenable,
  List<RoomNode> Function()? readNodes,
  String? Function()? readSelectedNodeName,
  BrowserExitStatus Function()? readStatus,
  String Function()? readExitRoute,
  bool Function()? readVpnModeEnabled,
  bool Function()? readVpnProfileInstalled,
  bool Function()? readVpnPermissionDenied,
  bool Function()? readVpnBusy,
  String? Function()? readVpnError,
  Map<String, bool> Function()? readRewriteHostOrigins,
}) {
  Widget buildSheet() => NetworkSheet(
    nodes: readNodes != null ? readNodes() : nodes,
    selectedNodeName: readSelectedNodeName != null
        ? readSelectedNodeName()
        : selectedNodeName,
    status: readStatus != null ? readStatus() : status,
    onSelectExitNode: onSelectExitNode,
    exitRoute: readExitRoute != null ? readExitRoute() : exitRoute,
    onExitRouteChanged: onExitRouteChanged,
    vpnModeEnabled: readVpnModeEnabled != null
        ? readVpnModeEnabled()
        : vpnModeEnabled,
    vpnProfileInstalled: readVpnProfileInstalled != null
        ? readVpnProfileInstalled()
        : vpnProfileInstalled,
    vpnPermissionDenied: readVpnPermissionDenied != null
        ? readVpnPermissionDenied()
        : vpnPermissionDenied,
    vpnBusy: readVpnBusy != null ? readVpnBusy() : vpnBusy,
    vpnError: readVpnError != null ? readVpnError() : vpnError,
    onToggleVpnMode: onToggleVpnMode,
    onVpnModeChanged: onVpnModeChanged,
    rewriteHostOrigins: readRewriteHostOrigins != null
        ? readRewriteHostOrigins()
        : rewriteHostOrigins,
    onToggleRewriteHostOrigin: onToggleRewriteHostOrigin,
  );
  return showModalBottomSheet<BrowserExitSelection>(
    context: context,
    useRootNavigator: true,
    showDragHandle: true,
    isScrollControlled: true,
    useSafeArea: true,
    builder: (context) => refreshListenable != null
        ? ListenableBuilder(
            listenable: refreshListenable,
            builder: (context, _) => buildSheet(),
          )
        : buildSheet(),
  );
}

/// Opens the shared [NetworkSheet] wired to [workspace]. Exit node selection
/// runs in-place so the user sees live connecting / active / error feedback
/// without the sheet closing prematurely.
Future<void> showWorkspaceNetworkSheet(
  BuildContext context, {
  required BrowserWorkspaceController workspace,
}) async {
  await showNetworkSheet(
    context,
    nodes: workspace.nodes,
    selectedNodeName: workspace.exitNodeName,
    status: workspace.exitStatus,
    onSelectExitNode: workspace.selectExitNode,
    exitRoute: workspace.exitRoute,
    onExitRouteChanged: workspace.setExitRoute,
    vpnModeEnabled: workspace.vpnModeEnabled,
    vpnProfileInstalled: workspace.vpnProfileInstalled,
    vpnPermissionDenied: workspace.vpnPermissionDenied,
    vpnBusy: workspace.vpnBusy,
    vpnError: workspace.vpnLastError,
    onToggleVpnMode: workspace.toggleVpnMode,
    rewriteHostOrigins: workspace.rewriteHostOrigins,
    onToggleRewriteHostOrigin: workspace.setRewriteHostForOrigin,
    refreshListenable: workspace,
    readNodes: () => workspace.nodes,
    readSelectedNodeName: () => workspace.exitNodeName,
    readStatus: () => workspace.exitStatus,
    readExitRoute: () => workspace.exitRoute,
    readVpnModeEnabled: () => workspace.vpnModeEnabled,
    readVpnProfileInstalled: () => workspace.vpnProfileInstalled,
    readVpnPermissionDenied: () => workspace.vpnPermissionDenied,
    readVpnBusy: () => workspace.vpnBusy,
    readVpnError: () => workspace.vpnLastError,
    readRewriteHostOrigins: () => workspace.rewriteHostOrigins,
  );
}

enum _ExitRouteMode { all, bypass, only }

/// Shared app-wide Network bottom sheet for choosing an exit node, toggling
/// System VPN (TUN) mode, managing saved Host-rewrite origins (in-sheet
/// sub-view), and configuring hidden split-routing rules (behind 5-tap unlock).
class NetworkSheet extends StatefulWidget {
  const NetworkSheet({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    this.onSelectExitNode,
    this.exitRoute = '',
    this.onExitRouteChanged,
    this.vpnModeEnabled = false,
    this.vpnProfileInstalled = false,
    this.vpnPermissionDenied = false,
    this.vpnBusy = false,
    this.vpnError,
    this.onToggleVpnMode,
    this.onVpnModeChanged,
    this.rewriteHostOrigins = const <String, bool>{},
    this.onToggleRewriteHostOrigin,
    super.key,
  });

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;

  /// Optional in-place exit selection handler. When provided, tapping an exit
  /// node or Direct (Off) invokes this callback without dismissing the sheet so
  /// live connecting / connected / error states remain visible in-place.
  final Future<String?> Function(String? nodeName)? onSelectExitNode;
  final String exitRoute;
  final ValueChanged<String>? onExitRouteChanged;
  final bool vpnModeEnabled;
  final bool vpnProfileInstalled;
  final bool vpnPermissionDenied;
  final bool vpnBusy;
  final String? vpnError;
  final Future<String?> Function(bool enabled)? onToggleVpnMode;
  final ValueChanged<bool>? onVpnModeChanged;

  /// Saved `<node>.tunn:<port>` Host-rewrite origins and their current enabled
  /// states. When non-empty and [onToggleRewriteHostOrigin] is provided, a
  /// compact `Host rewrite` row is shown that transitions in-sheet to the
  /// origin toggles without pushing another modal sheet.
  final Map<String, bool> rewriteHostOrigins;
  final void Function(String origin, bool enabled)? onToggleRewriteHostOrigin;

  static bool isEligible(RoomNode node) =>
      node.online && node.relay && node.nat.toLowerCase() != 'symmetric';

  @override
  State<NetworkSheet> createState() => _NetworkSheetState();
}

class _NetworkSheetState extends State<NetworkSheet> {
  static const int _unlockTapCount = 5;
  static const Duration _unlockTapWindow = Duration(milliseconds: 1500);

  late bool _routingUnlocked;
  late _ExitRouteMode _routeMode;
  late bool _vpnModeEnabled;
  late bool _vpnProfileInstalled;
  late bool _vpnPermissionDenied;
  late Map<String, bool> _rewriteHostOrigins;
  bool _showingRewriteHosts = false;
  bool _togglingVpn = false;
  bool _togglingVpnTarget = false;
  String? _vpnError;
  bool _selectingExit = false;
  String? _pendingExitNodeName;
  String? _failedExitNodeName;
  String? _exitError;
  late final TextEditingController _codeController;
  final List<DateTime> _headerTaps = <DateTime>[];

  @override
  void initState() {
    super.initState();
    final parsed = _parseExitRoute(widget.exitRoute);
    _routeMode = parsed.mode;
    _vpnModeEnabled = widget.vpnModeEnabled;
    _vpnProfileInstalled = widget.vpnProfileInstalled;
    _vpnPermissionDenied = widget.vpnPermissionDenied;
    final initialError = widget.vpnError?.trim();
    _vpnError = (initialError == null || initialError.isEmpty)
        ? null
        : initialError;
    _rewriteHostOrigins = Map<String, bool>.of(widget.rewriteHostOrigins);
    _routingUnlocked = widget.exitRoute.trim().isNotEmpty;
    _codeController = TextEditingController(text: parsed.code);
  }

  @override
  void didUpdateWidget(covariant NetworkSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.vpnModeEnabled != widget.vpnModeEnabled) {
      _vpnModeEnabled = widget.vpnModeEnabled;
    }
    if (oldWidget.vpnProfileInstalled != widget.vpnProfileInstalled) {
      _vpnProfileInstalled = widget.vpnProfileInstalled;
    }
    if (oldWidget.vpnPermissionDenied != widget.vpnPermissionDenied) {
      _vpnPermissionDenied = widget.vpnPermissionDenied;
    }
    if (oldWidget.vpnError != widget.vpnError) {
      final nextError = widget.vpnError?.trim();
      _vpnError = (nextError == null || nextError.isEmpty) ? null : nextError;
    }
    if (oldWidget.selectedNodeName != widget.selectedNodeName &&
        widget.selectedNodeName != null) {
      _failedExitNodeName = null;
      _exitError = null;
    }
    if (!mapEquals(oldWidget.rewriteHostOrigins, widget.rewriteHostOrigins)) {
      _rewriteHostOrigins = Map<String, bool>.of(widget.rewriteHostOrigins);
      if (_rewriteHostOrigins.isEmpty && _showingRewriteHosts) {
        _showingRewriteHosts = false;
      }
    }
  }

  @override
  void dispose() {
    _codeController.dispose();
    super.dispose();
  }

  static ({_ExitRouteMode mode, String code}) _parseExitRoute(String raw) {
    final trimmed = raw.trim();
    final lower = trimmed.toLowerCase();
    if (lower.startsWith('bypass:')) {
      final code = _parseValidCode(trimmed.substring('bypass:'.length));
      return (mode: _ExitRouteMode.bypass, code: code ?? '');
    }
    if (lower.startsWith('only:')) {
      final code = _parseValidCode(trimmed.substring('only:'.length));
      return (mode: _ExitRouteMode.only, code: code ?? '');
    }
    return (mode: _ExitRouteMode.all, code: '');
  }

  static String? _parseValidCode(String raw) {
    final trimmed = raw.trim();
    if (trimmed.isEmpty) {
      return null;
    }
    final int? parsed;
    if (trimmed.startsWith('0x') || trimmed.startsWith('0X')) {
      parsed = int.tryParse(trimmed.substring(2), radix: 16);
    } else {
      parsed = int.tryParse(trimmed, radix: 10);
    }
    if (parsed == null || parsed < 1 || parsed > 65535) {
      return null;
    }
    return parsed.toString();
  }

  void _handleHeaderTap() {
    if (_routingUnlocked) {
      return;
    }
    final now = DateTime.now();
    _headerTaps.removeWhere((t) => now.difference(t) > _unlockTapWindow);
    _headerTaps.add(now);
    if (_headerTaps.length >= _unlockTapCount) {
      _headerTaps.clear();
      unawaited(HapticFeedback.lightImpact());
      setState(() => _routingUnlocked = true);
    }
  }

  void _selectRouteMode(_ExitRouteMode mode) {
    if (_routeMode == mode) {
      return;
    }
    setState(() {
      _routeMode = mode;
    });
    _emitRoute();
  }

  void _handleCodeChanged(String value) {
    if (_routeMode == _ExitRouteMode.all) {
      return;
    }
    final valid = _parseValidCode(value);
    if (valid != null) {
      _emitRoute();
    }
  }

  void _emitRoute() {
    final onChanged = widget.onExitRouteChanged;
    if (onChanged == null) {
      return;
    }
    if (_routeMode == _ExitRouteMode.all) {
      onChanged('');
      return;
    }
    final valid = _parseValidCode(_codeController.text);
    if (valid == null) {
      return;
    }
    final prefix = _routeMode == _ExitRouteMode.bypass ? 'bypass' : 'only';
    onChanged('$prefix:$valid');
  }

  void _handleToggleRewriteOrigin(String origin, bool enabled) {
    setState(() {
      _rewriteHostOrigins[origin] = enabled;
    });
    widget.onToggleRewriteHostOrigin?.call(origin, enabled);
  }

  bool get _isVpnBusy => _togglingVpn || widget.vpnBusy;

  bool get _isNetworkBusy => _isVpnBusy || _selectingExit;

  Future<void> _handleExitTap(BuildContext context, String? nodeName) async {
    final onSelect = widget.onSelectExitNode;
    if (onSelect == null) {
      Navigator.of(context).pop(
        nodeName == null
            ? const BrowserExitSelection.direct()
            : BrowserExitSelection.node(nodeName),
      );
      return;
    }
    if (_isNetworkBusy) {
      return;
    }
    setState(() {
      _selectingExit = true;
      _pendingExitNodeName = nodeName;
      _failedExitNodeName = null;
      _exitError = null;
    });
    try {
      final error = await onSelect(nodeName);
      if (!mounted) {
        return;
      }
      final trimmed = error?.trim();
      setState(() {
        if (trimmed != null && trimmed.isNotEmpty) {
          _failedExitNodeName = nodeName;
          _exitError = trimmed;
        }
      });
    } finally {
      if (mounted) {
        setState(() {
          _selectingExit = false;
          _pendingExitNodeName = null;
        });
      }
    }
  }

  Future<void> _handleVpnToggle(bool nextValue) async {
    if (_isNetworkBusy) {
      return;
    }
    final onToggle = widget.onToggleVpnMode;
    if (onToggle != null) {
      setState(() {
        _togglingVpn = true;
        _togglingVpnTarget = nextValue;
        _vpnError = null;
        _failedExitNodeName = null;
        _exitError = null;
      });
      try {
        final error = await onToggle(nextValue);
        if (!mounted) {
          return;
        }
        setState(() {
          _vpnError = (error != null && error.trim().isNotEmpty) ? error : null;
        });
      } finally {
        if (mounted) {
          setState(() => _togglingVpn = false);
        }
      }
      return;
    }

    setState(() {
      _vpnModeEnabled = nextValue;
      _vpnError = null;
      if (nextValue) {
        _vpnPermissionDenied = false;
      }
    });
    widget.onVpnModeChanged?.call(nextValue);
  }

  String _vpnSubtitle({required bool directSelected}) {
    if (_isVpnBusy) {
      if (_togglingVpn && !_togglingVpnTarget) {
        return 'Disconnecting…';
      }
      return !_vpnProfileInstalled
          ? 'Installing VPN profile…'
          : 'Connecting…';
    }
    if (_vpnError != null) {
      return _vpnError!;
    }
    if (!_vpnModeEnabled) {
      if (_vpnPermissionDenied) {
        return 'Permission denied';
      }
      if (!_vpnProfileInstalled) {
        return 'Route all device traffic · Installs VPN profile';
      }
      return 'Route all device traffic instead of in-app browser';
    }
    if (directSelected) {
      return 'Profile ready · Select a node to connect';
    }
    if (widget.status == BrowserExitStatus.connecting) {
      return 'Connecting…';
    }
    return 'Active · All device traffic';
  }

  static String _ineligibleReason(RoomNode node) {
    if (!node.online) {
      return 'Offline';
    }
    if (node.nat.toLowerCase() == 'symmetric') {
      return 'Symmetric NAT';
    }
    return 'Exit unavailable';
  }

  static String _selectedSubtitle(BrowserExitStatus status) {
    switch (status) {
      case BrowserExitStatus.connecting:
        return 'Connecting…';
      case BrowserExitStatus.direct:
        return 'Active · Direct';
      case BrowserExitStatus.directWan:
        return 'Active · Direct WAN';
      case BrowserExitStatus.udpBlocked:
        return 'UDP blocked';
      case BrowserExitStatus.off:
        return 'Active';
    }
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final accent = scheme.primary;
    final rowTitle = theme.textTheme.bodyLarge?.copyWith(
      fontSize: 15,
      fontWeight: FontWeight.w500,
    );

    return Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: AnimatedSwitcher(
        duration: const Duration(milliseconds: 180),
        switchInCurve: Curves.easeOutCubic,
        switchOutCurve: Curves.easeInCubic,
        child: _showingRewriteHosts
            ? _buildRewriteHostsView(
                theme: theme,
                scheme: scheme,
                rowTitle: rowTitle,
              )
            : _buildMainView(
                context,
                theme: theme,
                scheme: scheme,
                accent: accent,
                rowTitle: rowTitle,
              ),
      ),
    );
  }

  Widget _buildMainView(
    BuildContext context, {
    required ThemeData theme,
    required ColorScheme scheme,
    required Color accent,
    required TextStyle? rowTitle,
  }) {
    final directSelected =
        widget.selectedNodeName == null || widget.selectedNodeName!.isEmpty;

    final eligible = <RoomNode>[];
    final ineligible = <RoomNode>[];
    for (final node in widget.nodes) {
      if (NetworkSheet.isEligible(node)) {
        eligible.add(node);
      } else {
        ineligible.add(node);
      }
    }

    final showHostRewrite =
        _rewriteHostOrigins.isNotEmpty &&
        widget.onToggleRewriteHostOrigin != null;

    return BrowserSheetBody(
      key: const ValueKey('browser-exit-sheet'),
      scrollable: true,
      children: [
        GestureDetector(
          key: const ValueKey('exit-sheet-header'),
          behavior: HitTestBehavior.opaque,
          onTap: _handleHeaderTap,
          child: BrowserSheetHeader(
            leading: TunnIconWell.icon(Icons.outbound_rounded),
            title: 'Exit node',
            subtitle: _vpnModeEnabled
                ? 'Route device traffic through a room node'
                : 'Route public sites through a room node',
          ),
        ),
        _buildDirectRow(
          context,
          directSelected: directSelected,
          rowTitle: rowTitle,
          accent: accent,
          theme: theme,
          scheme: scheme,
        ),
        const BrowserSheetDivider(),
        const Padding(
          padding: EdgeInsets.fromLTRB(
            TunnSpace.lg,
            TunnSpace.xs,
            TunnSpace.lg,
            TunnSpace.xs,
          ),
          child: TunnSectionLabel('Room nodes'),
        ),
        if (widget.nodes.isEmpty)
          Padding(
            padding: const EdgeInsets.fromLTRB(
              TunnSpace.lg,
              TunnSpace.sm,
              TunnSpace.lg,
              TunnSpace.md,
            ),
            child: Text(
              'No nodes in this room yet',
              style: theme.textTheme.bodyMedium?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
          )
        else ...[
          for (final node in eligible)
            _buildEligibleRow(
              context,
              node: node,
              selected: widget.selectedNodeName == node.name,
              rowTitle: rowTitle,
              accent: accent,
              theme: theme,
              scheme: scheme,
            ),
          for (final node in ineligible)
            _buildIneligibleRow(
              node: node,
              selected: widget.selectedNodeName == node.name,
              rowTitle: rowTitle,
              theme: theme,
              scheme: scheme,
            ),
        ],
        const BrowserSheetDivider(),
        _buildVpnModeRow(
          theme: theme,
          scheme: scheme,
          rowTitle: rowTitle,
          directSelected: directSelected,
        ),
        if (showHostRewrite) ...[
          const BrowserSheetDivider(),
          _buildHostRewriteRow(
            theme: theme,
            scheme: scheme,
            rowTitle: rowTitle,
          ),
        ],
        if (_routingUnlocked) ...[
          const BrowserSheetDivider(),
          _buildRoutingSection(theme, scheme),
        ],
      ],
    );
  }

  Widget _buildHostRewriteRow({
    required ThemeData theme,
    required ColorScheme scheme,
    required TextStyle? rowTitle,
  }) {
    final count = _rewriteHostOrigins.length;
    final subtitle = count == 1 ? '1 origin' : '$count origins';
    return ListTile(
      key: const ValueKey('network-host-rewrite-row'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      leading: TunnIconWell.icon(Icons.swap_horiz_rounded),
      title: Text(
        'Host rewrite',
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: rowTitle,
      ),
      subtitle: Text(
        subtitle,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: scheme.onSurfaceVariant,
        ),
      ),
      trailing: Icon(
        Icons.chevron_right_rounded,
        color: scheme.onSurfaceVariant,
      ),
      onTap: () => setState(() => _showingRewriteHosts = true),
    );
  }

  Widget _buildRewriteHostsView({
    required ThemeData theme,
    required ColorScheme scheme,
    required TextStyle? rowTitle,
  }) {
    final origins = _rewriteHostOrigins.keys.toList()..sort();
    return BrowserSheetBody(
      key: const ValueKey('network-host-rewrite-view'),
      scrollable: true,
      children: [
        Padding(
          padding: const EdgeInsets.fromLTRB(
            TunnSpace.sm,
            0,
            TunnSpace.lg,
            TunnSpace.xs,
          ),
          child: Align(
            alignment: Alignment.centerLeft,
            child: TextButton.icon(
              key: const ValueKey('network-host-rewrite-back'),
              onPressed: () => setState(() => _showingRewriteHosts = false),
              icon: const Icon(Icons.chevron_left_rounded, size: 20),
              label: const Text('Network'),
              style: TextButton.styleFrom(
                foregroundColor: scheme.primary,
                padding: const EdgeInsets.symmetric(
                  horizontal: TunnSpace.sm,
                  vertical: TunnSpace.xs,
                ),
                visualDensity: VisualDensity.compact,
                tapTargetSize: MaterialTapTargetSize.shrinkWrap,
              ),
            ),
          ),
        ),
        BrowserSheetHeader(
          leading: TunnIconWell.icon(Icons.swap_horiz_rounded),
          title: 'Host rewrite',
          subtitle: 'Rewrite HTTP Host header to localhost',
        ),
        for (final origin in origins)
          _buildRewriteOriginRow(
            origin: origin,
            enabled: _rewriteHostOrigins[origin] ?? false,
            theme: theme,
            scheme: scheme,
            rowTitle: rowTitle,
          ),
      ],
    );
  }

  Widget _buildRewriteOriginRow({
    required String origin,
    required bool enabled,
    required ThemeData theme,
    required ColorScheme scheme,
    required TextStyle? rowTitle,
  }) {
    final target = rewriteHostLocalhostTarget('http://$origin') ?? 'localhost';
    return ListTile(
      key: ValueKey('network-rewrite-origin-$origin'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      leading: TunnIconWell.icon(Icons.language_rounded),
      title: Text(
        origin,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: enabled
            ? rowTitle?.copyWith(
                color: scheme.onSurface,
                fontWeight: FontWeight.w600,
              )
            : rowTitle,
      ),
      subtitle: Text(
        enabled ? 'Rewrites to $target' : 'Original Host header',
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: scheme.onSurfaceVariant,
        ),
      ),
      trailing: Switch.adaptive(
        key: ValueKey('network-rewrite-switch-$origin'),
        value: enabled,
        onChanged: (next) => _handleToggleRewriteOrigin(origin, next),
      ),
      onTap: () => _handleToggleRewriteOrigin(origin, !enabled),
    );
  }

  Widget _buildVpnModeRow({
    required ThemeData theme,
    required ColorScheme scheme,
    required TextStyle? rowTitle,
    required bool directSelected,
  }) {
    final subtitleColor =
        !_isVpnBusy &&
            (_vpnError != null || (!_vpnModeEnabled && _vpnPermissionDenied))
        ? scheme.error
        : scheme.onSurfaceVariant;
    final busy = _isVpnBusy;
    return ListTile(
      key: const ValueKey('exit-vpn-mode-row'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      leading: TunnIconWell.icon(Icons.vpn_lock_rounded),
      title: Text(
        'System VPN',
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: _vpnModeEnabled
            ? rowTitle?.copyWith(
                color: scheme.onSurface,
                fontWeight: FontWeight.w600,
              )
            : rowTitle,
      ),
      subtitle: Text(
        _vpnSubtitle(directSelected: directSelected),
        maxLines: 2,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: busy
          ? SizedBox.square(
              key: const ValueKey('exit-vpn-mode-loading'),
              dimension: 20,
              child: CircularProgressIndicator(
                strokeWidth: 2,
                color: scheme.primary.withValues(alpha: 0.85),
              ),
            )
          : Switch.adaptive(
              key: const ValueKey('exit-vpn-mode-switch'),
              value: _vpnModeEnabled,
              onChanged: _isNetworkBusy
                  ? null
                  : (value) => unawaited(_handleVpnToggle(value)),
            ),
      onTap: _isNetworkBusy
          ? null
          : () => unawaited(_handleVpnToggle(!_vpnModeEnabled)),
    );
  }

  Widget _buildRoutingSection(ThemeData theme, ColorScheme scheme) {
    return Padding(
      key: const ValueKey('exit-route-section'),
      padding: const EdgeInsets.fromLTRB(
        TunnSpace.lg,
        TunnSpace.xs,
        TunnSpace.lg,
        TunnSpace.md,
      ),
      child: Column(
        crossAxisAlignment: CrossAxisAlignment.stretch,
        children: [
          const TunnSectionLabel('Routing'),
          const SizedBox(height: TunnSpace.sm),
          SegmentedButton<_ExitRouteMode>(
            showSelectedIcon: false,
            segments: const <ButtonSegment<_ExitRouteMode>>[
              ButtonSegment<_ExitRouteMode>(
                value: _ExitRouteMode.all,
                label: Text('All', key: ValueKey('exit-route-mode-all')),
              ),
              ButtonSegment<_ExitRouteMode>(
                value: _ExitRouteMode.bypass,
                label: Text('Bypass', key: ValueKey('exit-route-mode-bypass')),
              ),
              ButtonSegment<_ExitRouteMode>(
                value: _ExitRouteMode.only,
                label: Text('Only', key: ValueKey('exit-route-mode-only')),
              ),
            ],
            selected: <_ExitRouteMode>{_routeMode},
            onSelectionChanged: (selection) {
              if (selection.isNotEmpty) {
                _selectRouteMode(selection.first);
              }
            },
          ),
          if (_routeMode != _ExitRouteMode.all) ...[
            const SizedBox(height: TunnSpace.md),
            TextField(
              key: const ValueKey('exit-route-code-input'),
              controller: _codeController,
              keyboardType: TextInputType.number,
              inputFormatters: <TextInputFormatter>[
                FilteringTextInputFormatter.digitsOnly,
                LengthLimitingTextInputFormatter(5),
              ],
              onChanged: _handleCodeChanged,
              style: theme.textTheme.bodyMedium,
              decoration: InputDecoration(
                isDense: true,
                filled: true,
                fillColor: scheme.surfaceContainerHighest,
                labelText: 'Region code',
                contentPadding: const EdgeInsets.symmetric(
                  horizontal: TunnSpace.md,
                  vertical: 10,
                ),
                border: OutlineInputBorder(
                  borderRadius: BorderRadius.circular(TunnRadius.control),
                  borderSide: BorderSide.none,
                ),
              ),
            ),
          ],
        ],
      ),
    );
  }

  Widget _buildDirectRow(
    BuildContext context, {
    required bool directSelected,
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final isPending = _selectingExit && _pendingExitNodeName == null;
    final hasError =
        !isPending && _failedExitNodeName == null && _exitError != null;
    final subtitleText = isPending
        ? 'Disconnecting…'
        : hasError
            ? _exitError!
            : "Use this device's network";
    final subtitleColor = hasError ? scheme.error : scheme.onSurfaceVariant;
    Widget? trailing;
    if (isPending) {
      trailing = SizedBox.square(
        key: const ValueKey('exit-option-direct-loading'),
        dimension: 18,
        child: CircularProgressIndicator(
          strokeWidth: 2,
          color: accent.withValues(alpha: 0.85),
        ),
      );
    } else if (hasError) {
      trailing = Icon(
        Icons.error_outline_rounded,
        color: scheme.error,
        size: 20,
      );
    } else if (directSelected) {
      trailing = Icon(
        Icons.check_rounded,
        color: accent.withValues(alpha: 0.85),
      );
    }
    return ListTile(
      key: const ValueKey('exit-option-direct'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(
        horizontal: TunnSpace.lg,
      ),
      horizontalTitleGap: TunnSpace.md,
      selected: directSelected,
      leading: TunnIconWell.icon(Icons.public_rounded),
      title: Text(
        'Direct (Off)',
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: directSelected
            ? rowTitle?.copyWith(
                color: scheme.onSurface,
                fontWeight: FontWeight.w600,
              )
            : rowTitle,
      ),
      subtitle: Text(
        subtitleText,
        maxLines: hasError ? 2 : 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: subtitleColor,
        ),
      ),
      trailing: trailing,
      onTap: _isNetworkBusy
          ? null
          : () => unawaited(_handleExitTap(context, null)),
    );
  }

  Widget _buildEligibleRow(
    BuildContext context, {
    required RoomNode node,
    required bool selected,
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final isPending = _selectingExit && _pendingExitNodeName == node.name;
    final isConnecting =
        isPending || (selected && widget.status == BrowserExitStatus.connecting);
    final hasError =
        !isConnecting && _failedExitNodeName == node.name && _exitError != null;
    final isUdpBlocked =
        !isConnecting && selected && widget.status == BrowserExitStatus.udpBlocked;

    final String subtitleText;
    if (isConnecting) {
      subtitleText = 'Connecting…';
    } else if (hasError) {
      subtitleText = _exitError!;
    } else if (selected) {
      subtitleText = _selectedSubtitle(widget.status);
    } else {
      subtitleText = 'Online';
    }

    final subtitleColor =
        (hasError || isUdpBlocked) ? scheme.error : scheme.onSurfaceVariant;

    Widget? trailing;
    if (isConnecting) {
      trailing = SizedBox.square(
        key: ValueKey('exit-option-${node.name}-loading'),
        dimension: 18,
        child: CircularProgressIndicator(
          strokeWidth: 2,
          color: accent.withValues(alpha: 0.85),
        ),
      );
    } else if (hasError || isUdpBlocked) {
      trailing = Icon(
        Icons.error_outline_rounded,
        color: scheme.error,
        size: 20,
      );
    } else if (selected) {
      trailing = Icon(
        Icons.check_rounded,
        color: accent.withValues(alpha: 0.85),
      );
    }

    return ListTile(
      key: ValueKey('exit-option-${node.name}'),
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      selected: selected,
      leading: TunnIconWell.icon(Icons.outbound_rounded),
      title: Text(
        node.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: selected
            ? rowTitle?.copyWith(
                color: scheme.onSurface,
                fontWeight: FontWeight.w600,
              )
            : rowTitle,
      ),
      subtitle: Text(
        subtitleText,
        maxLines: hasError ? 2 : 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: trailing,
      onTap: _isNetworkBusy
          ? null
          : () => unawaited(_handleExitTap(context, node.name)),
    );
  }

  Widget _buildIneligibleRow({
    required RoomNode node,
    required bool selected,
    required TextStyle? rowTitle,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    return ListTile(
      key: ValueKey('exit-option-${node.name}'),
      enabled: false,
      minTileHeight: tunnRowMinHeight,
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
      horizontalTitleGap: TunnSpace.md,
      leading: Opacity(
        opacity: 0.45,
        child: TunnIconWell.icon(Icons.computer_rounded),
      ),
      title: Text(
        node.name,
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: rowTitle?.copyWith(
          color: scheme.onSurface.withValues(alpha: 0.45),
        ),
      ),
      subtitle: Text(
        _ineligibleReason(node),
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(
          color: scheme.onSurfaceVariant.withValues(alpha: 0.6),
        ),
      ),
      trailing: selected
          ? Icon(
              Icons.check_rounded,
              color: scheme.onSurfaceVariant.withValues(alpha: 0.6),
            )
          : null,
    );
  }
}

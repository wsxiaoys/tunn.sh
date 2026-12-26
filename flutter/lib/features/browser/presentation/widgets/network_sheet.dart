import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';
import 'package:tunn_app/features/browser/presentation/browser_controller.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_workspace_controller.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

part 'network_sheet_sections.dart';

/// Outcome returned by [showNetworkSheet].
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

/// Immutable snapshot of network state rendered by [NetworkSheet].
@immutable
class NetworkSheetStateData {
  const NetworkSheetStateData({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    this.exitRoute = '',
    this.vpnModeEnabled = false,
    this.vpnStatus = SystemVpnStatus.disconnected,
    this.vpnProfileInstalled = false,
    this.vpnPermissionDenied = false,
    this.vpnBusy = false,
    this.vpnError,
    this.rewriteHostOrigins = const <String, bool>{},
  });

  factory NetworkSheetStateData.fromWorkspace(
    BrowserWorkspaceController workspace,
  ) => NetworkSheetStateData(
    nodes: workspace.nodes,
    selectedNodeName: workspace.exitNodeName,
    status: workspace.exitStatus,
    exitRoute: workspace.exitRoute,
    vpnModeEnabled: workspace.vpnModeEnabled,
    vpnStatus: workspace.vpnStatus,
    vpnProfileInstalled: workspace.proxyState.vpnProfileInstalled,
    vpnPermissionDenied: workspace.proxyState.vpnPermissionDenied,
    vpnBusy: workspace.proxyState.vpnBusy,
    vpnError: workspace.proxyState.vpnLastError,
    rewriteHostOrigins: workspace.tabState.rewriteHostOrigins,
  );

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;
  final String exitRoute;
  final bool vpnModeEnabled;
  final SystemVpnStatus vpnStatus;
  final bool vpnProfileInstalled;
  final bool vpnPermissionDenied;
  final bool vpnBusy;
  final String? vpnError;

  /// Saved `<node>.tunn:<port>` Host-rewrite origins and their current enabled
  /// states. When non-empty and [NetworkSheetCallbacks.onToggleRewriteHostOrigin]
  /// is provided, a compact `Host rewrite` row is shown that transitions
  /// in-sheet to the origin toggles without pushing another modal sheet.
  final Map<String, bool> rewriteHostOrigins;
}

/// User-action callbacks handled by [NetworkSheet].
@immutable
class NetworkSheetCallbacks {
  const NetworkSheetCallbacks({
    this.onSelectExitNode,
    this.onExitRouteChanged,
    this.onToggleVpnMode,
    this.onVpnModeChanged,
    this.onToggleRewriteHostOrigin,
    this.onOpenDiagnostics,
  });

  factory NetworkSheetCallbacks.fromWorkspace(
    BrowserWorkspaceController workspace, {
    VoidCallback? onOpenDiagnostics,
  }) => NetworkSheetCallbacks(
    onSelectExitNode: workspace.selectExitNode,
    onExitRouteChanged: workspace.setExitRoute,
    onToggleVpnMode: workspace.toggleVpnMode,
    onToggleRewriteHostOrigin: workspace.setRewriteHostForOrigin,
    onOpenDiagnostics: onOpenDiagnostics,
  );

  /// Optional in-place exit selection handler. When provided, tapping an exit
  /// node or Direct (Off) invokes this callback without dismissing the sheet so
  /// live connecting / connected / error states remain visible in-place.
  final Future<String?> Function(String? nodeName)? onSelectExitNode;
  final ValueChanged<String>? onExitRouteChanged;
  final Future<String?> Function(bool enabled)? onToggleVpnMode;
  final ValueChanged<bool>? onVpnModeChanged;
  final void Function(String origin, bool enabled)? onToggleRewriteHostOrigin;

  /// Optional callback to open the global Network diagnostics page. When
  /// provided, [NetworkSheet] shows a `Network diagnostics` row that dismisses
  /// the sheet and calls this callback.
  final VoidCallback? onOpenDiagnostics;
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
  required NetworkSheetStateData state,
  NetworkSheetCallbacks callbacks = const NetworkSheetCallbacks(),
  Listenable? refreshListenable,
  NetworkSheetStateData Function()? readState,
}) {
  Widget buildSheet() => NetworkSheet(
    state: readState != null ? readState() : state,
    callbacks: callbacks,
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
  VoidCallback? onOpenDiagnostics,
}) async {
  await showNetworkSheet(
    context,
    state: NetworkSheetStateData.fromWorkspace(workspace),
    callbacks: NetworkSheetCallbacks.fromWorkspace(
      workspace,
      onOpenDiagnostics: onOpenDiagnostics,
    ),
    refreshListenable: workspace,
    readState: () => NetworkSheetStateData.fromWorkspace(workspace),
  );
}

enum _ExitRouteMode { all, bypass, only }

enum _NetworkSheetView { main, exitNode, hostRewrite }

/// Shared app-wide Network bottom sheet for choosing an exit node, toggling
/// System VPN (TUN) mode, managing saved Host-rewrite origins (in-sheet
/// sub-view), and configuring hidden split-routing rules (behind 5-tap unlock).
class NetworkSheet extends StatefulWidget {
  const NetworkSheet({
    required this.state,
    this.callbacks = const NetworkSheetCallbacks(),
    super.key,
  });

  final NetworkSheetStateData state;
  final NetworkSheetCallbacks callbacks;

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
  _NetworkSheetView _view = _NetworkSheetView.main;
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
    final state = widget.state;
    final parsed = _parseExitRoute(state.exitRoute);
    _routeMode = parsed.mode;
    _vpnModeEnabled = state.vpnModeEnabled;
    _vpnProfileInstalled = state.vpnProfileInstalled;
    _vpnPermissionDenied = state.vpnPermissionDenied;
    final initialError = state.vpnError?.trim();
    _vpnError = (initialError == null || initialError.isEmpty)
        ? null
        : initialError;
    _rewriteHostOrigins = Map<String, bool>.of(state.rewriteHostOrigins);
    _routingUnlocked = state.exitRoute.trim().isNotEmpty;
    _codeController = TextEditingController(text: parsed.code);
  }

  @override
  void didUpdateWidget(covariant NetworkSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    final oldState = oldWidget.state;
    final state = widget.state;

    if (oldState.exitRoute != state.exitRoute) {
      final parsed = _parseExitRoute(state.exitRoute);
      _routeMode = parsed.mode;
      if (state.exitRoute.trim().isNotEmpty) {
        _routingUnlocked = true;
      }
      if (_codeController.text != parsed.code &&
          _parseValidCode(_codeController.text) != parsed.code) {
        _codeController.value = TextEditingValue(
          text: parsed.code,
          selection: TextSelection.collapsed(offset: parsed.code.length),
        );
      }
    }
    if (oldState.vpnModeEnabled != state.vpnModeEnabled) {
      _vpnModeEnabled = state.vpnModeEnabled;
    }
    if (oldState.vpnProfileInstalled != state.vpnProfileInstalled) {
      _vpnProfileInstalled = state.vpnProfileInstalled;
    }
    if (oldState.vpnPermissionDenied != state.vpnPermissionDenied) {
      _vpnPermissionDenied = state.vpnPermissionDenied;
    }
    if (oldState.vpnError != state.vpnError) {
      final nextError = state.vpnError?.trim();
      _vpnError = (nextError == null || nextError.isEmpty) ? null : nextError;
    }
    if (oldState.selectedNodeName != state.selectedNodeName &&
        state.selectedNodeName != null) {
      _failedExitNodeName = null;
      _exitError = null;
    }
    if (!mapEquals(oldState.rewriteHostOrigins, state.rewriteHostOrigins)) {
      _rewriteHostOrigins = Map<String, bool>.of(state.rewriteHostOrigins);
      if (_rewriteHostOrigins.isEmpty &&
          _view == _NetworkSheetView.hostRewrite) {
        _view = _NetworkSheetView.main;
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
    final onChanged = widget.callbacks.onExitRouteChanged;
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
    widget.callbacks.onToggleRewriteHostOrigin?.call(origin, enabled);
  }

  bool get _isVpnBusy => _togglingVpn || widget.state.vpnBusy;

  bool get _isNetworkBusy => _isVpnBusy || _selectingExit;

  Future<void> _handleExitTap(BuildContext context, String? nodeName) async {
    final onSelect = widget.callbacks.onSelectExitNode;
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
    final onToggle = widget.callbacks.onToggleVpnMode;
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
    widget.callbacks.onVpnModeChanged?.call(nextValue);
  }

  @override
  Widget build(BuildContext context) {
    final state = widget.state;
    final directSelected =
        state.selectedNodeName == null || state.selectedNodeName!.isEmpty;
    final showHostRewrite =
        _rewriteHostOrigins.isNotEmpty &&
        widget.callbacks.onToggleRewriteHostOrigin != null;

    final Widget body = switch (_view) {
      _NetworkSheetView.main => BrowserSheetBody(
        key: const ValueKey('browser-exit-sheet'),
        scrollable: true,
        children: [
          GestureDetector(
            key: const ValueKey('exit-sheet-header'),
            behavior: HitTestBehavior.opaque,
            onTap: _handleHeaderTap,
            child: BrowserSheetHeader(
              title: 'Network',
              subtitle: _vpnModeEnabled
                  ? 'System VPN and exit routing'
                  : 'VPN and exit routing',
            ),
          ),
          _SystemVpnRow(
            vpnModeEnabled: _vpnModeEnabled,
            vpnStatus: state.vpnStatus,
            vpnProfileInstalled: _vpnProfileInstalled,
            vpnPermissionDenied: _vpnPermissionDenied,
            isVpnBusy: _isVpnBusy,
            isNetworkBusy: _isNetworkBusy,
            togglingVpn: _togglingVpn,
            togglingVpnTarget: _togglingVpnTarget,
            vpnError: _vpnError,
            directSelected: directSelected,
            status: state.status,
            onToggle: (value) => unawaited(_handleVpnToggle(value)),
          ),
          _ExitNodeRow(
            selectedNodeName: state.selectedNodeName,
            status: state.status,
            directSelected: directSelected,
            selectingExit: _selectingExit,
            pendingExitNodeName: _pendingExitNodeName,
            exitError: _exitError,
            onTap: () => setState(() => _view = _NetworkSheetView.exitNode),
          ),
          if (showHostRewrite)
            _HostRewriteRow(
              originCount: _rewriteHostOrigins.length,
              onTap: () =>
                  setState(() => _view = _NetworkSheetView.hostRewrite),
            ),
          if (_routingUnlocked)
            _SplitRoutingSection(
              routeMode: _routeMode,
              codeController: _codeController,
              onSelectMode: _selectRouteMode,
              onCodeChanged: _handleCodeChanged,
            ),
          if (widget.callbacks.onOpenDiagnostics != null) ...[
            const BrowserSheetDivider(),
            _NetworkDiagnosticsRow(
              onTap: () {
                final onOpenDiagnostics = widget.callbacks.onOpenDiagnostics;
                Navigator.of(context).pop();
                onOpenDiagnostics?.call();
              },
            ),
          ],
        ],
      ),
      _NetworkSheetView.exitNode => _ExitNodeSubView(
        key: const ValueKey('network-exit-node-view'),
        nodes: state.nodes,
        selectedNodeName: state.selectedNodeName,
        status: state.status,
        vpnModeEnabled: _vpnModeEnabled,
        directSelected: directSelected,
        isNetworkBusy: _isNetworkBusy,
        selectingExit: _selectingExit,
        pendingExitNodeName: _pendingExitNodeName,
        failedExitNodeName: _failedExitNodeName,
        exitError: _exitError,
        onBack: () => setState(() => _view = _NetworkSheetView.main),
        onSelectExit: (nodeName) =>
            unawaited(_handleExitTap(context, nodeName)),
      ),
      _NetworkSheetView.hostRewrite => _HostRewriteSubView(
        key: const ValueKey('network-host-rewrite-view'),
        origins: _rewriteHostOrigins,
        onBack: () => setState(() => _view = _NetworkSheetView.main),
        onToggleOrigin: _handleToggleRewriteOrigin,
      ),
    };

    return Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: AnimatedSize(
        duration: const Duration(milliseconds: 160),
        curve: Curves.easeOutCubic,
        alignment: Alignment.topCenter,
        child: Material(
          key: ValueKey(_view),
          type: MaterialType.transparency,
          child: body,
        ),
      ),
    );
  }
}

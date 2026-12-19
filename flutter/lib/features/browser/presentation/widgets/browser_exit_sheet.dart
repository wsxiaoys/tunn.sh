import 'dart:async';

import 'package:flutter/material.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/features/browser/presentation/browser_home_widgets.dart';
import 'package:tunn_app/features/browser/presentation/browser_proxy_state.dart';
import 'package:tunn_app/features/browser/presentation/widgets/browser_page_actions_sheet.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Outcome returned by [showBrowserExitSheet].
///
/// Distinguishes explicitly picking "Direct (Off)" ([BrowserExitSelection.direct])
/// from dismissing the sheet without making a change (`null` return from
/// [showBrowserExitSheet]).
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

/// Shows the Browser Exit Node picker modal bottom sheet.
///
/// Returns a [BrowserExitSelection] when the user taps an option, or `null`
/// when the sheet is dismissed without a selection.
Future<BrowserExitSelection?> showBrowserExitSheet(
  BuildContext context, {
  required List<RoomNode> nodes,
  required String? selectedNodeName,
  required BrowserExitStatus status,
  String exitRoute = '',
  ValueChanged<String>? onExitRouteChanged,
  bool vpnModeEnabled = false,
  bool vpnProfileInstalled = false,
  bool vpnPermissionDenied = false,
  ValueChanged<bool>? onVpnModeChanged,
  VoidCallback? onVpnProfileInstalled,
  ValueChanged<bool>? onVpnPermissionDeniedChanged,
}) {
  return showModalBottomSheet<BrowserExitSelection>(
    context: context,
    showDragHandle: true,
    isScrollControlled: true,
    useSafeArea: true,
    builder: (context) => BrowserExitSheet(
      nodes: nodes,
      selectedNodeName: selectedNodeName,
      status: status,
      exitRoute: exitRoute,
      onExitRouteChanged: onExitRouteChanged,
      vpnModeEnabled: vpnModeEnabled,
      vpnProfileInstalled: vpnProfileInstalled,
      vpnPermissionDenied: vpnPermissionDenied,
      onVpnModeChanged: onVpnModeChanged,
      onVpnProfileInstalled: onVpnProfileInstalled,
      onVpnPermissionDeniedChanged: onVpnPermissionDeniedChanged,
    ),
  );
}

enum _ExitRouteMode { all, bypass, only }

/// Bottom sheet for choosing whether public browser traffic goes directly
/// from this device or exits via an eligible room node over direct QUIC.
class BrowserExitSheet extends StatefulWidget {
  const BrowserExitSheet({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    this.exitRoute = '',
    this.onExitRouteChanged,
    this.vpnModeEnabled = false,
    this.vpnProfileInstalled = false,
    this.vpnPermissionDenied = false,
    this.onVpnModeChanged,
    this.onVpnProfileInstalled,
    this.onVpnPermissionDeniedChanged,
    super.key,
  });

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;
  final String exitRoute;
  final ValueChanged<String>? onExitRouteChanged;
  final bool vpnModeEnabled;
  final bool vpnProfileInstalled;
  final bool vpnPermissionDenied;
  final ValueChanged<bool>? onVpnModeChanged;
  final VoidCallback? onVpnProfileInstalled;
  final ValueChanged<bool>? onVpnPermissionDeniedChanged;

  static bool isEligible(RoomNode node) =>
      node.online && node.relay && node.nat.toLowerCase() != 'symmetric';

  @override
  State<BrowserExitSheet> createState() => _BrowserExitSheetState();
}

class _BrowserExitSheetState extends State<BrowserExitSheet> {
  static const String _defaultRegionCode = '86';
  static const int _unlockTapCount = 5;
  static const Duration _unlockTapWindow = Duration(milliseconds: 1500);

  late bool _routingUnlocked;
  late _ExitRouteMode _routeMode;
  late bool _vpnModeEnabled;
  late bool _vpnProfileInstalled;
  late bool _vpnPermissionDenied;
  bool _promptingVpnInstall = false;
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
    _routingUnlocked =
        widget.exitRoute.trim().isNotEmpty || widget.vpnModeEnabled;
    _codeController = TextEditingController(text: parsed.code);
  }

  @override
  void didUpdateWidget(covariant BrowserExitSheet oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (oldWidget.vpnModeEnabled != widget.vpnModeEnabled) {
      _vpnModeEnabled = widget.vpnModeEnabled;
      if (_vpnModeEnabled) {
        _routingUnlocked = true;
      }
    }
    if (oldWidget.vpnProfileInstalled != widget.vpnProfileInstalled) {
      _vpnProfileInstalled = widget.vpnProfileInstalled;
    }
    if (oldWidget.vpnPermissionDenied != widget.vpnPermissionDenied) {
      _vpnPermissionDenied = widget.vpnPermissionDenied;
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
      return (mode: _ExitRouteMode.bypass, code: code ?? _defaultRegionCode);
    }
    if (lower.startsWith('only:')) {
      final code = _parseValidCode(trimmed.substring('only:'.length));
      return (mode: _ExitRouteMode.only, code: code ?? _defaultRegionCode);
    }
    return (mode: _ExitRouteMode.all, code: _defaultRegionCode);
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
      if (mode != _ExitRouteMode.all &&
          _parseValidCode(_codeController.text) == null) {
        _codeController.text = _defaultRegionCode;
      }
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

  Future<void> _handleVpnToggle(bool nextValue) async {
    if (!nextValue) {
      setState(() {
        _vpnModeEnabled = false;
        _vpnPermissionDenied = false;
      });
      widget.onVpnPermissionDeniedChanged?.call(false);
      widget.onVpnModeChanged?.call(false);
      return;
    }

    if (_vpnPermissionDenied) {
      setState(() => _vpnPermissionDenied = false);
      widget.onVpnPermissionDeniedChanged?.call(false);
    }

    if (_vpnProfileInstalled) {
      setState(() => _vpnModeEnabled = true);
      widget.onVpnModeChanged?.call(true);
      return;
    }

    if (_promptingVpnInstall) {
      return;
    }
    _promptingVpnInstall = true;
    try {
      final allowed = await showDialog<bool>(
        context: context,
        builder: (dialogContext) => AlertDialog(
          key: const ValueKey('vpn-profile-install-dialog'),
          title: const Text('Add VPN configuration?'),
          content: const Text(
            'Mock preview: iOS will ask to install the tunn.sh VPN profile '
            'so all device traffic routes through your selected exit node.',
          ),
          actions: [
            TextButton(
              key: const ValueKey('vpn-profile-deny'),
              onPressed: () => Navigator.of(dialogContext).pop(false),
              child: const Text("Don't Allow"),
            ),
            FilledButton(
              key: const ValueKey('vpn-profile-allow'),
              onPressed: () => Navigator.of(dialogContext).pop(true),
              child: const Text('Allow'),
            ),
          ],
        ),
      );
      if (!mounted) {
        return;
      }
      if (allowed == true) {
        setState(() {
          _vpnProfileInstalled = true;
          _vpnPermissionDenied = false;
          _vpnModeEnabled = true;
        });
        widget.onVpnProfileInstalled?.call();
        widget.onVpnPermissionDeniedChanged?.call(false);
        widget.onVpnModeChanged?.call(true);
      } else if (allowed == false) {
        setState(() {
          _vpnModeEnabled = false;
          _vpnPermissionDenied = true;
        });
        widget.onVpnPermissionDeniedChanged?.call(true);
        widget.onVpnModeChanged?.call(false);
      }
    } finally {
      _promptingVpnInstall = false;
    }
  }

  String _vpnSubtitle({required bool directSelected}) {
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

  static String _selectedSubtitle(BrowserExitStatus status) =>
      status == BrowserExitStatus.connecting ? 'Connecting…' : 'Active';

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final accent = scheme.primary;
    final rowTitle = theme.textTheme.bodyLarge?.copyWith(
      fontSize: 15,
      fontWeight: FontWeight.w500,
    );
    final directSelected =
        widget.selectedNodeName == null || widget.selectedNodeName!.isEmpty;

    final eligible = <RoomNode>[];
    final ineligible = <RoomNode>[];
    for (final node in widget.nodes) {
      if (BrowserExitSheet.isEligible(node)) {
        eligible.add(node);
      } else {
        ineligible.add(node);
      }
    }

    return Padding(
      padding: EdgeInsets.only(
        bottom: MediaQuery.viewInsetsOf(context).bottom,
      ),
      child: BrowserSheetBody(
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
          ListTile(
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
              "Use this device's network",
              maxLines: 1,
              overflow: TextOverflow.ellipsis,
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
            trailing: directSelected
                ? Icon(
                    Icons.check_rounded,
                    color: accent.withValues(alpha: 0.85),
                  )
                : null,
            onTap: () => Navigator.of(
              context,
            ).pop(const BrowserExitSelection.direct()),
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
          if (_routingUnlocked) ...[
            const BrowserSheetDivider(),
            _buildVpnModeRow(
              theme: theme,
              scheme: scheme,
              rowTitle: rowTitle,
              directSelected: directSelected,
            ),
            const BrowserSheetDivider(),
            _buildRoutingSection(theme, scheme),
          ],
        ],
      ),
    );
  }

  Widget _buildVpnModeRow({
    required ThemeData theme,
    required ColorScheme scheme,
    required TextStyle? rowTitle,
    required bool directSelected,
  }) {
    final subtitleColor = !_vpnModeEnabled && _vpnPermissionDenied
        ? scheme.error
        : scheme.onSurfaceVariant;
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
      trailing: Switch.adaptive(
        key: const ValueKey('exit-vpn-mode-switch'),
        value: _vpnModeEnabled,
        onChanged: (value) => unawaited(_handleVpnToggle(value)),
      ),
      onTap: () => unawaited(_handleVpnToggle(!_vpnModeEnabled)),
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
                hintText: _defaultRegionCode,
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

  Widget _buildEligibleRow(
    BuildContext context, {
    required RoomNode node,
    required bool selected,
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final subtitleText = selected ? _selectedSubtitle(widget.status) : 'Online';
    final subtitleColor = scheme.onSurfaceVariant;
    Widget? trailing;
    if (selected) {
      trailing = widget.status == BrowserExitStatus.connecting
          ? SizedBox.square(
              dimension: 18,
              child: CircularProgressIndicator(
                strokeWidth: 2,
                color: accent.withValues(alpha: 0.85),
              ),
            )
          : Icon(Icons.check_rounded, color: accent.withValues(alpha: 0.85));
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
        maxLines: 1,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: trailing,
      onTap: () => Navigator.of(context).pop(BrowserExitSelection.node(node.name)),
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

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
    super.key,
  });

  /// Number of consecutive taps on the header required to reveal the split
  /// routing controls.
  static const int routeUnlockTaps = 5;

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;
  final String exitRoute;
  final ValueChanged<String>? onExitRouteChanged;

  static bool isEligible(RoomNode node) =>
      node.online && node.relay && node.nat.toLowerCase() != 'symmetric';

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
  State<BrowserExitSheet> createState() => _BrowserExitSheetState();
}

class _BrowserExitSheetState extends State<BrowserExitSheet> {
  static const Duration _tapResetWindow = Duration(milliseconds: 1500);
  static const String _defaultRegionCode = '86';

  late bool _routeUnlocked;
  late _ExitRouteMode _mode;
  late final TextEditingController _codeController;
  int _headerTapCount = 0;
  DateTime? _lastHeaderTap;

  @override
  void initState() {
    super.initState();
    final trimmed = widget.exitRoute.trim();
    _routeUnlocked = trimmed.isNotEmpty;
    final parsed = _parseRoute(trimmed);
    _mode = parsed.$1;
    _codeController = TextEditingController(text: parsed.$2);
  }

  @override
  void dispose() {
    _codeController.dispose();
    super.dispose();
  }

  static (_ExitRouteMode, String) _parseRoute(String raw) {
    final lower = raw.trim().toLowerCase();
    if (lower.startsWith('bypass:')) {
      final code = lower.substring('bypass:'.length).replaceAll(RegExp(r'\D'), '');
      return (_ExitRouteMode.bypass, code.isEmpty ? _defaultRegionCode : code);
    }
    if (lower.startsWith('only:')) {
      final code = lower.substring('only:'.length).replaceAll(RegExp(r'\D'), '');
      return (_ExitRouteMode.only, code.isEmpty ? _defaultRegionCode : code);
    }
    return (_ExitRouteMode.all, _defaultRegionCode);
  }

  void _handleHeaderTap() {
    if (_routeUnlocked) {
      return;
    }
    final now = DateTime.now();
    if (_lastHeaderTap == null ||
        now.difference(_lastHeaderTap!) > _tapResetWindow) {
      _headerTapCount = 1;
    } else {
      _headerTapCount += 1;
    }
    _lastHeaderTap = now;
    if (_headerTapCount >= BrowserExitSheet.routeUnlockTaps) {
      _headerTapCount = 0;
      unawaited(HapticFeedback.lightImpact());
      setState(() => _routeUnlocked = true);
    }
  }

  void _selectMode(_ExitRouteMode next) {
    if (_mode == next) {
      return;
    }
    if (next != _ExitRouteMode.all && _codeController.text.trim().isEmpty) {
      _codeController.value = const TextEditingValue(
        text: _defaultRegionCode,
        selection: TextSelection.collapsed(offset: _defaultRegionCode.length),
      );
    }
    setState(() => _mode = next);
    _emitRoute();
  }

  void _onCodeChanged(String _) {
    _emitRoute();
  }

  void _emitRoute() {
    if (_mode == _ExitRouteMode.all) {
      widget.onExitRouteChanged?.call('');
      return;
    }
    final code = _codeController.text.trim();
    if (code.isEmpty) {
      widget.onExitRouteChanged?.call('');
      return;
    }
    final prefix = _mode == _ExitRouteMode.bypass ? 'bypass' : 'only';
    widget.onExitRouteChanged?.call('$prefix:$code');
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
      padding: EdgeInsets.only(bottom: MediaQuery.viewInsetsOf(context).bottom),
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
              subtitle: 'Route public sites through a room node',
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
            onTap: () =>
                Navigator.of(context).pop(const BrowserExitSelection.direct()),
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
          if (_routeUnlocked)
            _buildRoutingSection(
              theme: theme,
              scheme: scheme,
              accent: accent,
              rowTitle: rowTitle,
            ),
        ],
      ),
    );
  }

  Widget _buildRoutingSection({
    required ThemeData theme,
    required ColorScheme scheme,
    required Color accent,
    required TextStyle? rowTitle,
  }) {
    final helperSubtitle = _mode == _ExitRouteMode.bypass
        ? 'Bypass matching traffic'
        : 'Exit only matching traffic';
    return Column(
      key: const ValueKey('exit-route-section'),
      crossAxisAlignment: CrossAxisAlignment.stretch,
      mainAxisSize: MainAxisSize.min,
      children: [
        const BrowserSheetDivider(),
        Padding(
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
              Container(
                padding: const EdgeInsets.all(3),
                decoration: BoxDecoration(
                  color: scheme.surfaceContainerHighest,
                  borderRadius: BorderRadius.circular(TunnRadius.control),
                  border: Border.all(color: scheme.outlineVariant),
                ),
                child: Row(
                  children: [
                    _buildSegment(
                      key: const ValueKey('exit-route-mode-all'),
                      label: 'All',
                      mode: _ExitRouteMode.all,
                      theme: theme,
                      scheme: scheme,
                    ),
                    _buildSegment(
                      key: const ValueKey('exit-route-mode-bypass'),
                      label: 'Bypass',
                      mode: _ExitRouteMode.bypass,
                      theme: theme,
                      scheme: scheme,
                    ),
                    _buildSegment(
                      key: const ValueKey('exit-route-mode-only'),
                      label: 'Only',
                      mode: _ExitRouteMode.only,
                      theme: theme,
                      scheme: scheme,
                    ),
                  ],
                ),
              ),
              if (_mode != _ExitRouteMode.all) ...[
                const SizedBox(height: TunnSpace.md),
                Row(
                  key: const ValueKey('exit-route-code-row'),
                  children: [
                    Expanded(
                      child: Column(
                        crossAxisAlignment: CrossAxisAlignment.start,
                        children: [
                          Text(
                            'Region code',
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: rowTitle,
                          ),
                          const SizedBox(height: 2),
                          Text(
                            helperSubtitle,
                            maxLines: 1,
                            overflow: TextOverflow.ellipsis,
                            style: theme.textTheme.bodySmall?.copyWith(
                              color: scheme.onSurfaceVariant,
                            ),
                          ),
                        ],
                      ),
                    ),
                    const SizedBox(width: TunnSpace.md),
                    SizedBox(
                      width: 72,
                      child: TextField(
                        key: const ValueKey('exit-route-code-input'),
                        controller: _codeController,
                        keyboardType: TextInputType.number,
                        textAlign: TextAlign.center,
                        inputFormatters: [
                          FilteringTextInputFormatter.digitsOnly,
                          LengthLimitingTextInputFormatter(4),
                        ],
                        onChanged: _onCodeChanged,
                        style: theme.textTheme.bodyMedium?.copyWith(
                          fontWeight: FontWeight.w600,
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                        decoration: InputDecoration(
                          isDense: true,
                          filled: true,
                          fillColor: scheme.surfaceContainerHighest,
                          contentPadding: const EdgeInsets.symmetric(
                            horizontal: TunnSpace.sm,
                            vertical: 10,
                          ),
                          border: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(
                              TunnRadius.control,
                            ),
                            borderSide: BorderSide(color: scheme.outlineVariant),
                          ),
                          enabledBorder: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(
                              TunnRadius.control,
                            ),
                            borderSide: BorderSide(color: scheme.outlineVariant),
                          ),
                          focusedBorder: OutlineInputBorder(
                            borderRadius: BorderRadius.circular(
                              TunnRadius.control,
                            ),
                            borderSide: BorderSide(
                              color: accent.withValues(alpha: 0.7),
                            ),
                          ),
                        ),
                      ),
                    ),
                  ],
                ),
              ],
            ],
          ),
        ),
      ],
    );
  }

  Widget _buildSegment({
    required Key key,
    required String label,
    required _ExitRouteMode mode,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final selected = _mode == mode;
    return Expanded(
      child: GestureDetector(
        key: key,
        behavior: HitTestBehavior.opaque,
        onTap: () => _selectMode(mode),
        child: Container(
          height: 36,
          alignment: Alignment.center,
          decoration: BoxDecoration(
            color: selected
                ? scheme.surfaceContainerLowest
                : Colors.transparent,
            borderRadius: BorderRadius.circular(TunnRadius.control - 3),
            border: selected ? Border.all(color: scheme.outlineVariant) : null,
          ),
          child: Text(
            label,
            maxLines: 1,
            overflow: TextOverflow.ellipsis,
            style: theme.textTheme.labelMedium?.copyWith(
              fontSize: 13,
              fontWeight: selected ? FontWeight.w600 : FontWeight.w500,
              color: selected ? scheme.onSurface : scheme.onSurfaceVariant,
            ),
          ),
        ),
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
    final subtitleText = selected
        ? BrowserExitSheet._selectedSubtitle(widget.status)
        : 'Online';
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
      onTap: () =>
          Navigator.of(context).pop(BrowserExitSelection.node(node.name)),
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
        BrowserExitSheet._ineligibleReason(node),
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

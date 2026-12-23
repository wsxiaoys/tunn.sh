part of 'network_sheet.dart';

TextStyle? _networkRowTitleStyle(ThemeData theme) =>
    theme.textTheme.bodyLarge?.copyWith(
      fontSize: 15,
      fontWeight: FontWeight.w500,
    );

class _NetworkSubViewBackButton extends StatelessWidget {
  const _NetworkSubViewBackButton({
    required this.buttonKey,
    required this.onBack,
  });

  final Key buttonKey;
  final VoidCallback onBack;

  @override
  Widget build(BuildContext context) {
    final scheme = Theme.of(context).colorScheme;
    return Padding(
      padding: const EdgeInsets.fromLTRB(
        TunnSpace.sm,
        0,
        TunnSpace.lg,
        TunnSpace.xs,
      ),
      child: Align(
        alignment: Alignment.centerLeft,
        child: TextButton.icon(
          key: buttonKey,
          onPressed: onBack,
          icon: const Icon(Icons.chevron_left_rounded, size: 20),
          label: const Text('Network'),
          style: TextButton.styleFrom(
            foregroundColor: scheme.primary,
            splashFactory: NoSplash.splashFactory,
            padding: const EdgeInsets.symmetric(
              horizontal: TunnSpace.sm,
              vertical: TunnSpace.xs,
            ),
            visualDensity: VisualDensity.compact,
            tapTargetSize: MaterialTapTargetSize.shrinkWrap,
          ),
        ),
      ),
    );
  }
}

class _ExitNodeRow extends StatelessWidget {
  const _ExitNodeRow({
    required this.selectedNodeName,
    required this.status,
    required this.directSelected,
    required this.selectingExit,
    required this.pendingExitNodeName,
    required this.exitError,
    required this.onTap,
  });

  final String? selectedNodeName;
  final BrowserExitStatus status;
  final bool directSelected;
  final bool selectingExit;
  final String? pendingExitNodeName;
  final String? exitError;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final rowTitle = _networkRowTitleStyle(theme);

    final isConnecting =
        selectingExit ||
        (!directSelected && status == BrowserExitStatus.connecting);
    final isDisconnecting = selectingExit && pendingExitNodeName == null;
    final hasError = !isConnecting && exitError != null;
    final isUdpBlocked =
        !isConnecting && !directSelected && status == BrowserExitStatus.udpBlocked;

    final String subtitleText;
    if (isConnecting) {
      if (isDisconnecting) {
        subtitleText = 'Disconnecting…';
      } else {
        final rawName = selectingExit ? pendingExitNodeName : selectedNodeName;
        final name = rawName?.trim();
        subtitleText = (name != null && name.isNotEmpty)
            ? '$name · Connecting…'
            : 'Connecting…';
      }
    } else if (hasError) {
      subtitleText = exitError!;
    } else if (directSelected) {
      subtitleText = 'Direct (Off)';
    } else {
      final node = selectedNodeName!;
      subtitleText = switch (status) {
        BrowserExitStatus.direct => '$node · Direct',
        BrowserExitStatus.directWan => '$node · Direct WAN',
        BrowserExitStatus.peerRelay => '$node · amp',
        BrowserExitStatus.udpBlocked => '$node · UDP blocked',
        BrowserExitStatus.off => node,
        BrowserExitStatus.connecting => '$node · Connecting…',
      };
    }

    final subtitleColor = (hasError || isUdpBlocked)
        ? scheme.error
        : scheme.onSurfaceVariant;

    return Theme(
      data: theme.copyWith(splashFactory: NoSplash.splashFactory),
      child: ListTile(
        key: const ValueKey('network-exit-node-row'),
        minTileHeight: tunnRowMinHeight,
        contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
        horizontalTitleGap: TunnSpace.md,
        leading: TunnIconWell.icon(Icons.outbound_rounded),
        title: Text(
          'Exit node',
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: rowTitle,
        ),
        subtitle: Text(
          subtitleText,
          maxLines: hasError ? 2 : 1,
          overflow: TextOverflow.ellipsis,
          style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
        ),
        trailing: isConnecting
            ? SizedBox.square(
                key: const ValueKey('network-exit-node-loading'),
                dimension: 18,
                child: CircularProgressIndicator(
                  strokeWidth: 2,
                  color: scheme.primary.withValues(alpha: 0.85),
                ),
              )
            : Icon(
                Icons.chevron_right_rounded,
                color: scheme.onSurfaceVariant,
              ),
        onTap: onTap,
      ),
    );
  }
}

class _ExitNodeSubView extends StatelessWidget {
  const _ExitNodeSubView({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    required this.vpnModeEnabled,
    required this.directSelected,
    required this.isNetworkBusy,
    required this.selectingExit,
    required this.pendingExitNodeName,
    required this.failedExitNodeName,
    required this.exitError,
    required this.onBack,
    required this.onSelectExit,
    super.key,
  });

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;
  final bool vpnModeEnabled;
  final bool directSelected;
  final bool isNetworkBusy;
  final bool selectingExit;
  final String? pendingExitNodeName;
  final String? failedExitNodeName;
  final String? exitError;
  final VoidCallback onBack;
  final ValueChanged<String?> onSelectExit;

  @override
  Widget build(BuildContext context) {
    return BrowserSheetBody(
      scrollable: true,
      children: [
        _NetworkSubViewBackButton(
          buttonKey: const ValueKey('network-exit-node-back'),
          onBack: onBack,
        ),
        BrowserSheetHeader(
          title: 'Exit node',
          subtitle: vpnModeEnabled
              ? 'Route device traffic through a room node'
              : 'Route public sites through a room node',
        ),
        _ExitNodePickerSection(
          nodes: nodes,
          selectedNodeName: selectedNodeName,
          status: status,
          directSelected: directSelected,
          isNetworkBusy: isNetworkBusy,
          selectingExit: selectingExit,
          pendingExitNodeName: pendingExitNodeName,
          failedExitNodeName: failedExitNodeName,
          exitError: exitError,
          onSelectExit: onSelectExit,
        ),
      ],
    );
  }
}

class _ExitNodePickerSection extends StatelessWidget {
  const _ExitNodePickerSection({
    required this.nodes,
    required this.selectedNodeName,
    required this.status,
    required this.directSelected,
    required this.isNetworkBusy,
    required this.selectingExit,
    required this.pendingExitNodeName,
    required this.failedExitNodeName,
    required this.exitError,
    required this.onSelectExit,
  });

  final List<RoomNode> nodes;
  final String? selectedNodeName;
  final BrowserExitStatus status;
  final bool directSelected;
  final bool isNetworkBusy;
  final bool selectingExit;
  final String? pendingExitNodeName;
  final String? failedExitNodeName;
  final String? exitError;
  final ValueChanged<String?> onSelectExit;

  static String _ineligibleReason(RoomNode node) {
    if (node.sleeping) {
      return 'Sleeping';
    }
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
      case BrowserExitStatus.peerRelay:
        return 'Active · amp';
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
    final rowTitle = _networkRowTitleStyle(theme);

    final eligible = <RoomNode>[];
    final ineligible = <RoomNode>[];
    for (final node in nodes) {
      if (NetworkSheet.isEligible(node)) {
        eligible.add(node);
      } else {
        ineligible.add(node);
      }
    }

    return Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _buildDirectRow(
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
        if (nodes.isEmpty)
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
              node: node,
              selected: selectedNodeName == node.name,
              rowTitle: rowTitle,
              accent: accent,
              theme: theme,
              scheme: scheme,
            ),
          for (final node in ineligible)
            _buildIneligibleRow(
              node: node,
              selected: selectedNodeName == node.name,
              rowTitle: rowTitle,
              theme: theme,
              scheme: scheme,
            ),
        ],
      ],
    );
  }

  Widget _buildDirectRow({
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final isPending = selectingExit && pendingExitNodeName == null;
    final hasError =
        !isPending && failedExitNodeName == null && exitError != null;
    final subtitleText = isPending
        ? 'Disconnecting…'
        : hasError
        ? exitError!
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
      contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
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
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: trailing,
      onTap: isNetworkBusy ? null : () => onSelectExit(null),
    );
  }

  Widget _buildEligibleRow({
    required RoomNode node,
    required bool selected,
    required TextStyle? rowTitle,
    required Color accent,
    required ThemeData theme,
    required ColorScheme scheme,
  }) {
    final isPending = selectingExit && pendingExitNodeName == node.name;
    final isConnecting =
        isPending || (selected && status == BrowserExitStatus.connecting);
    final hasError =
        !isConnecting && failedExitNodeName == node.name && exitError != null;
    final isUdpBlocked =
        !isConnecting && selected && status == BrowserExitStatus.udpBlocked;

    final String subtitleText;
    if (isConnecting) {
      subtitleText = 'Connecting…';
    } else if (hasError) {
      subtitleText = exitError!;
    } else if (selected) {
      subtitleText = _selectedSubtitle(status);
    } else {
      subtitleText = 'Online';
    }

    final subtitleColor = (hasError || isUdpBlocked)
        ? scheme.error
        : scheme.onSurfaceVariant;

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
      onTap: isNetworkBusy ? null : () => onSelectExit(node.name),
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

class _SystemVpnRow extends StatelessWidget {
  const _SystemVpnRow({
    required this.vpnModeEnabled,
    required this.vpnStatus,
    required this.vpnProfileInstalled,
    required this.vpnPermissionDenied,
    required this.isVpnBusy,
    required this.isNetworkBusy,
    required this.togglingVpn,
    required this.togglingVpnTarget,
    required this.vpnError,
    required this.directSelected,
    required this.status,
    required this.onToggle,
  });

  final bool vpnModeEnabled;
  final SystemVpnStatus vpnStatus;
  final bool vpnProfileInstalled;
  final bool vpnPermissionDenied;
  final bool isVpnBusy;
  final bool isNetworkBusy;
  final bool togglingVpn;
  final bool togglingVpnTarget;
  final String? vpnError;
  final bool directSelected;
  final BrowserExitStatus status;
  final ValueChanged<bool> onToggle;

  String _subtitle() {
    if (isVpnBusy) {
      if (togglingVpn && !togglingVpnTarget) {
        return 'Disconnecting…';
      }
      return !vpnProfileInstalled ? 'Installing VPN profile…' : 'Connecting…';
    }
    if (vpnError != null) {
      return vpnError!;
    }
    if (!vpnModeEnabled) {
      if (vpnPermissionDenied) {
        return 'Permission denied';
      }
      if (!vpnProfileInstalled) {
        return 'Route all device traffic · Installs VPN profile';
      }
      return 'Route all device traffic instead of in-app browser';
    }
    if (status == BrowserExitStatus.connecting ||
        vpnStatus == SystemVpnStatus.connecting) {
      return 'Connecting…';
    }
    if (directSelected) {
      return 'Active · Direct';
    }
    return 'Active · All device traffic';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final rowTitle = _networkRowTitleStyle(theme);
    final subtitleColor =
        !isVpnBusy &&
            (vpnError != null || (!vpnModeEnabled && vpnPermissionDenied))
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
        style: vpnModeEnabled
            ? rowTitle?.copyWith(
                color: scheme.onSurface,
                fontWeight: FontWeight.w600,
              )
            : rowTitle,
      ),
      subtitle: Text(
        _subtitle(),
        maxLines: 2,
        overflow: TextOverflow.ellipsis,
        style: theme.textTheme.bodySmall?.copyWith(color: subtitleColor),
      ),
      trailing: isVpnBusy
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
              value: vpnModeEnabled,
              onChanged: isNetworkBusy ? null : onToggle,
            ),
      onTap: isNetworkBusy ? null : () => onToggle(!vpnModeEnabled),
    );
  }
}

class _NetworkDiagnosticsRow extends StatelessWidget {
  const _NetworkDiagnosticsRow({required this.onTap});

  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final rowTitle = _networkRowTitleStyle(theme);

    return Theme(
      data: theme.copyWith(splashFactory: NoSplash.splashFactory),
      child: ListTile(
        key: const ValueKey('network-sheet-diagnostics'),
        minTileHeight: tunnRowMinHeight,
        contentPadding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
        horizontalTitleGap: TunnSpace.md,
        leading: TunnIconWell.icon(Icons.network_check_rounded),
        title: Text(
          'Network diagnostics',
          maxLines: 1,
          overflow: TextOverflow.ellipsis,
          style: rowTitle,
        ),
        subtitle: Text(
          'Netcheck, node ping, and debug logs',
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
        onTap: onTap,
      ),
    );
  }
}

class _HostRewriteRow extends StatelessWidget {
  const _HostRewriteRow({
    required this.originCount,
    required this.onTap,
  });

  final int originCount;
  final VoidCallback onTap;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final rowTitle = _networkRowTitleStyle(theme);
    final subtitle = originCount == 1 ? '1 origin' : '$originCount origins';

    return Theme(
      data: theme.copyWith(splashFactory: NoSplash.splashFactory),
      child: ListTile(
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
        onTap: onTap,
      ),
    );
  }
}

class _HostRewriteSubView extends StatelessWidget {
  const _HostRewriteSubView({
    required this.origins,
    required this.onBack,
    required this.onToggleOrigin,
    super.key,
  });

  final Map<String, bool> origins;
  final VoidCallback onBack;
  final void Function(String origin, bool enabled) onToggleOrigin;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final rowTitle = _networkRowTitleStyle(theme);
    final sortedOrigins = origins.keys.toList()..sort();

    return BrowserSheetBody(
      scrollable: true,
      children: [
        _NetworkSubViewBackButton(
          buttonKey: const ValueKey('network-host-rewrite-back'),
          onBack: onBack,
        ),
        BrowserSheetHeader(
          title: 'Host rewrite',
          subtitle: 'Rewrite HTTP Host header to localhost',
        ),
        for (final origin in sortedOrigins)
          _buildOriginRow(
            origin: origin,
            enabled: origins[origin] ?? false,
            theme: theme,
            scheme: scheme,
            rowTitle: rowTitle,
          ),
      ],
    );
  }

  Widget _buildOriginRow({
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
        onChanged: (next) => onToggleOrigin(origin, next),
      ),
      onTap: () => onToggleOrigin(origin, !enabled),
    );
  }
}

class _SplitRoutingSection extends StatelessWidget {
  const _SplitRoutingSection({
    required this.routeMode,
    required this.codeController,
    required this.onSelectMode,
    required this.onCodeChanged,
  });

  final _ExitRouteMode routeMode;
  final TextEditingController codeController;
  final ValueChanged<_ExitRouteMode> onSelectMode;
  final ValueChanged<String> onCodeChanged;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;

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
            selected: <_ExitRouteMode>{routeMode},
            onSelectionChanged: (selection) {
              if (selection.isNotEmpty) {
                onSelectMode(selection.first);
              }
            },
          ),
          if (routeMode != _ExitRouteMode.all) ...[
            const SizedBox(height: TunnSpace.md),
            TextField(
              key: const ValueKey('exit-route-code-input'),
              controller: codeController,
              keyboardType: TextInputType.number,
              inputFormatters: <TextInputFormatter>[
                FilteringTextInputFormatter.digitsOnly,
                LengthLimitingTextInputFormatter(5),
              ],
              onChanged: onCodeChanged,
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
}

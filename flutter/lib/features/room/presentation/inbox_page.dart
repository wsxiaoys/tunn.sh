import 'dart:async';

import 'package:flutter/material.dart';
import 'package:tunn_app/core/domain/agent_display.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/presentation/agent_harness_icon.dart';
import 'package:tunn_app/core/presentation/agent_status_dot.dart';
import 'package:tunn_app/core/presentation/tunn_brand.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/core/theme/app_palette.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/presentation/agent_widgets.dart';
import 'package:tunn_app/features/room/presentation/relay_host_key_dialog.dart';
import 'package:tunn_app/features/room/presentation/room_controller.dart';
import 'package:tunn_app/features/terminal/presentation/widgets/terminal_blocked_keypad.dart';
import 'package:vt/vt.dart';

/// Persistent agent reminder inbox across all nodes in the room with
/// `Unread` and `All` filters.
class InboxPage extends StatefulWidget {
  const InboxPage({
    required this.controller,
    required this.hasOpenWork,
    required this.palette,
    required this.entries,
    required this.onMarkRead,
    required this.onMarkUnread,
    required this.onMarkAllRead,
    required this.onOpenItem,
    required this.onOpenRoomTab,
    required this.onOpenAppearance,
    required this.onLock,
    required this.onDisconnect,
    this.onSendFeedback,
    this.showPushDeniedHint = false,
    this.onOpenPushSettings,
    this.onDismissPushDeniedHint,
    this.clock = DateTime.now,
    this.initialFilter = InboxFilter.unread,
    this.filter,
    this.onFilterChanged,
    this.projectRoom,
    super.key,
  }) : assert(
         (filter == null) == (onFilterChanged == null),
         'filter and onFilterChanged must be provided together',
       );

  final RoomController controller;
  final bool Function() hasOpenWork;
  final AppPalette palette;
  final List<InboxEntry> entries;
  final ValueChanged<InboxProjectionItem> onMarkRead;
  final ValueChanged<InboxProjectionItem> onMarkUnread;
  final VoidCallback onMarkAllRead;
  final ValueChanged<InboxProjectionItem> onOpenItem;
  final VoidCallback onOpenRoomTab;
  final VoidCallback onOpenAppearance;
  final VoidCallback onLock;
  final VoidCallback onDisconnect;
  final VoidCallback? onSendFeedback;

  /// True when iOS push authorization is denied and the passive hint has not
  /// been dismissed.
  final bool showPushDeniedHint;

  /// Opens this app's page in the iOS system Settings app.
  final VoidCallback? onOpenPushSettings;

  /// Dismisses the passive push-denied hint.
  final VoidCallback? onDismissPushDeniedHint;

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  /// Initial filter tab (defaults to [InboxFilter.unread]) when uncontrolled.
  final InboxFilter initialFilter;

  /// Optional controlled filter tab paired with [onFilterChanged].
  final InboxFilter? filter;

  /// Called when the user switches the filter tab in controlled mode.
  final ValueChanged<InboxFilter>? onFilterChanged;

  /// Optional memoized projector (e.g. `InboxCoordinator.project`) so building
  /// this page reuses the coordinator's cached [InboxProjection] instead of
  /// recomputing [projectInbox] on every frame.
  final InboxProjection Function(RoomInfo room)? projectRoom;

  @override
  State<InboxPage> createState() => _InboxPageState();
}

class _InboxPageState extends State<InboxPage> {
  late InboxFilter _filter;
  String? _selectedQuickReplyId;

  InboxFilter get _effectiveFilter => widget.filter ?? _filter;

  static bool _isQuickReplyEligible(InboxProjectionItem item) {
    final nodeOnline = item.liveNode?.online ?? false;
    return item.isLiveAlert &&
        item.needsAttention &&
        item.entry.alertState == AgentState.blocked &&
        nodeOnline;
  }

  static String _primaryTitleFor(InboxProjectionItem item) {
    final agent = item.isLiveAlert && item.liveAgent != null
        ? item.liveAgent!
        : item.entry.toSnapshotAgent();
    return resolveAgentRowDisplay(
      title: agent.title,
      app: agent.app,
      status: agent.status,
      fallbackId: agent.tab,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      workspaceLabel: agent.workspaceLabel,
    ).primaryText;
  }

  static String _formatTextLabel(String text) {
    if (text == ' ') {
      return 'Space';
    }
    return '"$text"';
  }

  static String _formatKeyLabel(VtKey key, {bool shift = false}) {
    return switch (key) {
      VtKey.enter => 'Enter',
      VtKey.escape => 'Esc',
      VtKey.tab => shift ? 'Shift+Tab' : 'Tab',
      VtKey.arrowUp => '↑',
      VtKey.arrowDown => '↓',
      _ => key.name,
    };
  }

  void _toggleQuickReply(InboxProjectionItem item) {
    setState(() {
      _selectedQuickReplyId = _selectedQuickReplyId == item.entry.id
          ? null
          : item.entry.id;
    });
  }

  void _handleMockQuickReply(
    BuildContext context, {
    required InboxProjectionItem item,
    required String label,
    required List<InboxProjectionItem> quickReplyItems,
    required int currentIndex,
  }) {
    final targetTitle = _primaryTitleFor(item);
    final messenger = ScaffoldMessenger.maybeOf(context);
    messenger
      ?..clearSnackBars()
      ..showSnackBar(
        SnackBar(
          content: Text('Sent $label to $targetTitle (mock)'),
          behavior: SnackBarBehavior.floating,
          duration: const Duration(seconds: 2),
        ),
      );
    if (quickReplyItems.length > 1) {
      setState(() {
        _selectedQuickReplyId =
            quickReplyItems[(currentIndex + 1) % quickReplyItems.length]
                .entry
                .id;
      });
    }
  }

  @override
  void initState() {
    super.initState();
    _filter = widget.filter ?? widget.initialFilter;
  }

  @override
  void didUpdateWidget(covariant InboxPage oldWidget) {
    super.didUpdateWidget(oldWidget);
    if (widget.filter == null && oldWidget.filter != null) {
      _filter = oldWidget.filter!;
    }
  }

  @override
  Widget build(BuildContext context) {
    return ListenableBuilder(
      listenable: widget.controller,
      builder: (context, _) {
        final room = widget.controller.room;
        final projection = room == null
            ? null
            : (widget.projectRoom?.call(room) ??
                  projectInbox(room, widget.entries));
        final showMarkAllRead =
            projection != null && projection.hasMarkableUnreadItems;
        final visibleItems = projection?.itemsFor(_effectiveFilter) ?? const [];
        final quickReplyItems = [
          for (final item in visibleItems)
            if (_isQuickReplyEligible(item)) item,
        ];
        final selectedQuickReplyIndex = _selectedQuickReplyId == null
            ? -1
            : quickReplyItems.indexWhere(
                (item) => item.entry.id == _selectedQuickReplyId,
              );
        final selectedQuickReplyItem = selectedQuickReplyIndex >= 0
            ? quickReplyItems[selectedQuickReplyIndex]
            : null;
        if (_selectedQuickReplyId != null && selectedQuickReplyItem == null) {
          final staleId = _selectedQuickReplyId;
          WidgetsBinding.instance.addPostFrameCallback((_) {
            if (mounted && _selectedQuickReplyId == staleId) {
              setState(() => _selectedQuickReplyId = null);
            }
          });
        }

        return Scaffold(
          appBar: AppBar(
            title: const Text('Inbox'),
            actions: [
              if (showMarkAllRead)
                IconButton(
                  key: const ValueKey('inbox-mark-all-read'),
                  icon: const Icon(Icons.done_all_rounded),
                  tooltip: 'Mark all read',
                  onPressed: widget.onMarkAllRead,
                ),
              ...buildRoomAppBarActions(
                context: context,
                controller: widget.controller,
                hasOpenWork: widget.hasOpenWork,
                onOpenAppearance: widget.onOpenAppearance,
                onSendFeedback: widget.onSendFeedback,
                onLock: widget.onLock,
                onDisconnect: widget.onDisconnect,
                bodyOwnsInitialLoading: true,
              ),
            ],
          ),
          body: TunnBackdrop(
            palette: widget.palette,
            child: SafeArea(
              bottom: selectedQuickReplyItem == null,
              child: _buildBody(
                context,
                room: room,
                projection: projection,
                visibleItems: visibleItems,
                selectedQuickReplyItem: selectedQuickReplyItem,
              ),
            ),
          ),
          bottomNavigationBar: selectedQuickReplyItem == null
              ? null
              : _InboxQuickReplyTray(
                  item: selectedQuickReplyItem,
                  targetTitle: _primaryTitleFor(selectedQuickReplyItem),
                  index: selectedQuickReplyIndex,
                  totalCount: quickReplyItems.length,
                  palette: widget.palette,
                  onSendText: (text) => _handleMockQuickReply(
                    context,
                    item: selectedQuickReplyItem,
                    label: _formatTextLabel(text),
                    quickReplyItems: quickReplyItems,
                    currentIndex: selectedQuickReplyIndex,
                  ),
                  onSendKey: (key, {shift = false}) => _handleMockQuickReply(
                    context,
                    item: selectedQuickReplyItem,
                    label: _formatKeyLabel(key, shift: shift),
                    quickReplyItems: quickReplyItems,
                    currentIndex: selectedQuickReplyIndex,
                  ),
                  onNextBlocked: quickReplyItems.length > 1
                      ? () => setState(() {
                          _selectedQuickReplyId =
                              quickReplyItems[(selectedQuickReplyIndex + 1) %
                                      quickReplyItems.length]
                                  .entry
                                  .id;
                        })
                      : null,
                  onOpenTerminal: () =>
                      widget.onOpenItem(selectedQuickReplyItem),
                  onDismiss: () => setState(() => _selectedQuickReplyId = null),
                ),
        );
      },
    );
  }

  Widget _buildBody(
    BuildContext context, {
    required RoomInfo? room,
    required InboxProjection? projection,
    required List<InboxProjectionItem> visibleItems,
    required InboxProjectionItem? selectedQuickReplyItem,
  }) {
    if (room == null || projection == null) {
      if (widget.controller.status == RoomStatus.error) {
        return _InboxErrorState(
          message:
              widget.controller.errorMessage ?? 'Could not load the room.',
          isHostKeyMismatch: widget.controller.isHostKeyMismatch,
          onRetry: widget.controller.refresh,
          onReenroll: widget.controller.showOnboarding,
          onResetHostKey: () => unawaited(
            confirmResetRelayHostKey(context, widget.controller),
          ),
        );
      }
      return const TunnSurfaceOverlay(
        loading: true,
        title: 'Connecting to your room…',
      );
    }

    final colorScheme = Theme.of(context).colorScheme;
    final now = widget.clock();
    final deniedHint = widget.showPushDeniedHint
        ? _PushDeniedHintBanner(
            onOpenSettings: widget.onOpenPushSettings,
            onDismiss: widget.onDismissPushDeniedHint,
          )
        : null;

    final header = Column(
      mainAxisSize: MainAxisSize.min,
      crossAxisAlignment: CrossAxisAlignment.stretch,
      children: [
        _InboxFilterBar(
          selected: _effectiveFilter,
          unreadCount: projection.unreadCount,
          onSelected: (next) {
            if (_effectiveFilter != next) {
              if (widget.onFilterChanged != null) {
                widget.onFilterChanged!(next);
              } else {
                setState(() => _filter = next);
              }
            }
          },
        ),
        if (deniedHint != null) ...[
          const SizedBox(height: TunnSpace.sm),
          deniedHint,
        ],
      ],
    );

    if (visibleItems.isEmpty) {
      return RefreshIndicator(
        color: colorScheme.primary,
        onRefresh: widget.controller.pullRefresh,
        child: LayoutBuilder(
          builder: (context, constraints) => SingleChildScrollView(
            physics: const AlwaysScrollableScrollPhysics(),
            child: ConstrainedBox(
              constraints: BoxConstraints(minHeight: constraints.maxHeight),
              child: Column(
                mainAxisAlignment: MainAxisAlignment.spaceBetween,
                children: [
                  Padding(
                    padding: const EdgeInsets.fromLTRB(
                      TunnSpace.lg,
                      TunnSpace.md,
                      TunnSpace.lg,
                      0,
                    ),
                    child: header,
                  ),
                  _InboxEmptyState(
                    filter: _effectiveFilter,
                    workingCount: projection.workingCount,
                    idleCount: projection.idleCount,
                    onOpenRoomTab: widget.onOpenRoomTab,
                  ),
                  if (widget.controller.errorMessage != null)
                    Padding(
                      padding: const EdgeInsets.fromLTRB(
                        TunnSpace.lg,
                        0,
                        TunnSpace.lg,
                        TunnSpace.lg,
                      ),
                      child: Column(
                        mainAxisSize: MainAxisSize.min,
                        children: [
                          Text(
                            widget.controller.errorMessage!,
                            textAlign: TextAlign.center,
                            style: TextStyle(color: colorScheme.error),
                          ),
                          if (widget.controller.isHostKeyMismatch) ...[
                            const SizedBox(height: TunnSpace.sm),
                            RelayHostKeyMismatchNotice(
                              onResetHostKey: () => unawaited(
                                confirmResetRelayHostKey(
                                  context,
                                  widget.controller,
                                ),
                              ),
                            ),
                          ],
                        ],
                      ),
                    )
                  else
                    const SizedBox.shrink(),
                ],
              ),
            ),
          ),
        ),
      );
    }

    return RefreshIndicator(
      color: colorScheme.primary,
      onRefresh: widget.controller.pullRefresh,
      child: ListView(
        physics: const AlwaysScrollableScrollPhysics(),
        padding: EdgeInsets.fromLTRB(
          TunnSpace.lg,
          TunnSpace.md,
          TunnSpace.lg,
          selectedQuickReplyItem != null ? TunnSpace.lg : TunnSpace.xxl,
        ),
        children: [
          header,
          const SizedBox(height: TunnSpace.md),
          for (final item in visibleItems) ...[
            _InboxEntryRow(
              item: item,
              filter: _effectiveFilter,
              palette: widget.palette,
              now: now,
              isQuickReplySelected:
                  selectedQuickReplyItem?.entry.id == item.entry.id,
              onTap: () => widget.onOpenItem(item),
              onToggleQuickReply: _isQuickReplyEligible(item)
                  ? () => _toggleQuickReply(item)
                  : null,
              onMarkRead: () => widget.onMarkRead(item),
              onMarkUnread: () => widget.onMarkUnread(item),
            ),
            const SizedBox(height: 8),
          ],
          if (widget.controller.errorMessage != null) ...[
            const SizedBox(height: 12),
            Text(
              widget.controller.errorMessage!,
              style: TextStyle(color: colorScheme.error),
            ),
            if (widget.controller.isHostKeyMismatch) ...[
              const SizedBox(height: TunnSpace.sm),
              RelayHostKeyMismatchNotice(
                onResetHostKey: () => unawaited(
                  confirmResetRelayHostKey(context, widget.controller),
                ),
              ),
            ],
          ],
        ],
      ),
    );
  }
}

class _InboxFilterBar extends StatelessWidget {
  const _InboxFilterBar({
    required this.selected,
    required this.unreadCount,
    required this.onSelected,
  });

  final InboxFilter selected;
  final int unreadCount;
  final ValueChanged<InboxFilter> onSelected;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final unreadLabel = unreadCount > 0 ? 'Unread ($unreadCount)' : 'Unread';
    return Container(
      key: const ValueKey('inbox-filter-bar'),
      padding: const EdgeInsets.all(3),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerHigh,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: scheme.outlineVariant.withValues(alpha: 0.5),
          width: 0.5,
        ),
      ),
      child: Row(
        children: [
          _buildSegment(
            context: context,
            filter: InboxFilter.unread,
            label: unreadLabel,
            segmentKey: const ValueKey('inbox-filter-unread'),
          ),
          _buildSegment(
            context: context,
            filter: InboxFilter.all,
            label: 'All',
            segmentKey: const ValueKey('inbox-filter-all'),
          ),
        ],
      ),
    );
  }

  Widget _buildSegment({
    required BuildContext context,
    required InboxFilter filter,
    required String label,
    required Key segmentKey,
  }) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final isSelected = selected == filter;
    return Expanded(
      child: Semantics(
        button: true,
        selected: isSelected,
        child: Material(
          color: isSelected ? scheme.surfaceContainerHighest : Colors.transparent,
          borderRadius: BorderRadius.circular(7),
          child: InkWell(
            key: segmentKey,
            borderRadius: BorderRadius.circular(7),
            onTap: () => onSelected(filter),
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 6, vertical: 7),
              child: Text(
                label,
                maxLines: 1,
                overflow: TextOverflow.ellipsis,
                textAlign: TextAlign.center,
                style: theme.textTheme.labelMedium?.copyWith(
                  color: isSelected
                      ? scheme.onSurface
                      : scheme.onSurfaceVariant,
                  fontWeight: isSelected ? FontWeight.w600 : FontWeight.w500,
                ),
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _InboxEntryRow extends StatelessWidget {
  const _InboxEntryRow({
    required this.item,
    required this.filter,
    required this.palette,
    required this.now,
    required this.onTap,
    required this.onMarkRead,
    required this.onMarkUnread,
    this.isQuickReplySelected = false,
    this.onToggleQuickReply,
  });

  final InboxProjectionItem item;
  final InboxFilter filter;
  final AppPalette palette;
  final DateTime now;
  final VoidCallback onTap;
  final VoidCallback onMarkRead;
  final VoidCallback onMarkUnread;
  final bool isQuickReplySelected;
  final VoidCallback? onToggleQuickReply;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final entry = item.entry;
    final needsAttention = item.needsAttention;
    final isUnread = entry.status == InboxItemStatus.unread;
    final isLive = item.isLiveAlert;
    final isLiveHighlight = isLive && needsAttention;
    final agent = isLive && item.liveAgent != null
        ? item.liveAgent!
        : entry.toSnapshotAgent();

    final alertColor = agentStatusColor(
      entry.alertState,
      palette,
      theme.brightness,
    );
    final isLiveUrgent =
        isLiveHighlight &&
        (entry.alertState == AgentState.blocked ||
            entry.alertState == AgentState.error);
    final isLiveDone = isLiveHighlight && entry.alertState == AgentState.done;
    final Color? iconWellTint = isLiveUrgent ? alertColor : null;
    final Color iconColor;
    final Color leadingDotColor;
    if (isLiveUrgent && alertColor != null) {
      iconColor = alertColor;
      leadingDotColor = alertColor;
    } else if (isLiveDone) {
      iconColor = scheme.onSurface.withValues(alpha: 0.65);
      leadingDotColor = scheme.onSurface.withValues(alpha: 0.48);
    } else {
      iconColor = scheme.onSurface.withValues(alpha: 0.48);
      leadingDotColor = scheme.onSurface.withValues(alpha: 0.34);
    }

    final display = resolveAgentRowDisplay(
      title: agent.title,
      app: agent.app,
      status: agent.status,
      fallbackId: agent.tab,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      workspaceLabel: agent.workspaceLabel,
    );
    final locationLabel = resolveAgentLocationLabel(
      workspaceLabel: agent.workspaceLabel,
      cwd: agent.cwd,
      cwdLabel: agent.cwdLabel,
      primaryText: display.primaryText,
    );
    final showSecondaryMsg =
        display.secondaryMsg != null && !display.secondaryIsBlockedFallback;

    final relativeTime = formatCompactRelativeTime(
      item.effectiveTimestamp,
      now: now,
    );

    final baseTitleStyle = TunnListRow.titleStyleOf(context);
    final TextStyle? titleStyle;
    if (!needsAttention) {
      titleStyle = baseTitleStyle?.copyWith(
        color: scheme.onSurface.withValues(alpha: 0.72),
        fontWeight: FontWeight.w500,
      );
    } else if (display.primaryIsBlockedFallback &&
        isLiveUrgent &&
        alertColor != null) {
      titleStyle = baseTitleStyle?.copyWith(
        color: alertColor,
        fontWeight: FontWeight.w600,
      );
    } else {
      titleStyle = baseTitleStyle?.copyWith(fontWeight: FontWeight.w600);
    }

    final Widget? rawTrailingStatus;
    if (isLiveUrgent && alertColor != null) {
      final pillLabel = display.primaryIsBlockedFallback
          ? 'Blocked'
          : agentStatusPillLabel(agent.status);
      rawTrailingStatus = TunnStatusPill(
        label: pillLabel,
        color: alertColor,
        compact: true,
      );
    } else if (isLiveDone) {
      rawTrailingStatus = Tooltip(
        message: agentStatusPillLabel(agent.status),
        child: AgentStatusDot(color: palette.success, size: 8),
      );
    } else {
      rawTrailingStatus = null;
    }

    final Widget? trailingAccessory;
    if (rawTrailingStatus != null && onToggleQuickReply != null) {
      final maxAccessoryWidth = (MediaQuery.sizeOf(context).width * 0.52).clamp(
        130.0,
        260.0,
      );
      trailingAccessory = ConstrainedBox(
        constraints: BoxConstraints(maxWidth: maxAccessoryWidth),
        child: FittedBox(
          fit: BoxFit.scaleDown,
          alignment: Alignment.centerRight,
          child: Row(
            mainAxisSize: MainAxisSize.min,
            children: [
              rawTrailingStatus,
              const SizedBox(width: 6),
              _InboxQuickReplyButton(
                entryId: entry.id,
                selected: isQuickReplySelected,
                accentColor: alertColor ?? scheme.primary,
                onPressed: onToggleQuickReply!,
              ),
            ],
          ),
        ),
      );
    } else if (rawTrailingStatus != null) {
      trailingAccessory = isLiveUrgent
          ? fittedAccessory(context, rawTrailingStatus)
          : rawTrailingStatus;
    } else if (onToggleQuickReply != null) {
      trailingAccessory = _InboxQuickReplyButton(
        entryId: entry.id,
        selected: isQuickReplySelected,
        accentColor: alertColor ?? scheme.primary,
        onPressed: onToggleQuickReply!,
      );
    } else {
      trailingAccessory = null;
    }

    final leading = TunnIconWell(
      tint: iconWellTint,
      child: agent.app.isNotEmpty
          ? AgentHarnessIcon(harness: agent.app, color: iconColor, size: 18)
          : AgentStatusDot(
              color: leadingDotColor,
              size: 10,
              outlined: !isLiveHighlight,
            ),
    );

    final locationTag = AgentLocationText(
      nodeName: entry.nodeName,
      location: locationLabel,
    );
    final nodeOnline = item.liveNode?.online ?? false;
    final trimmedSnippet = entry.snippet.trim();

    final mainRow = Row(
      children: [
        leading,
        const SizedBox(width: TunnSpace.md),
        Expanded(
          child: Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.start,
            children: [
              Row(
                children: [
                  if (isUnread) ...[
                    Container(
                      key: ValueKey('inbox-unread-dot:${entry.id}'),
                      width: 7,
                      height: 7,
                      decoration: BoxDecoration(
                        color: alertColor ?? scheme.primary,
                        shape: BoxShape.circle,
                      ),
                    ),
                    const SizedBox(width: 6),
                  ],
                  Expanded(
                    child: Text(
                      display.primaryText,
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: titleStyle,
                    ),
                  ),
                  if (relativeTime.isNotEmpty) ...[
                    const SizedBox(width: TunnSpace.sm),
                    Text(
                      relativeTime,
                      style: theme.textTheme.labelSmall?.copyWith(
                        color: scheme.onSurfaceVariant,
                        fontFeatures: const [FontFeature.tabularFigures()],
                      ),
                    ),
                  ],
                ],
              ),
              if (showSecondaryMsg) ...[
                const SizedBox(height: 2),
                Text(
                  display.secondaryMsg!,
                  maxLines: 1,
                  overflow: TextOverflow.ellipsis,
                  style: theme.textTheme.bodySmall?.copyWith(
                    color:
                        isLiveUrgent &&
                            entry.alertState == AgentState.blocked &&
                            alertColor != null
                        ? alertColor
                        : (needsAttention
                              ? scheme.onSurfaceVariant
                              : scheme.onSurfaceVariant.withValues(
                                  alpha: 0.72,
                                )),
                  ),
                ),
              ],
              const SizedBox(height: 5),
              Row(
                children: [
                  Expanded(child: locationTag),
                  if (trailingAccessory != null) ...[
                    const SizedBox(width: TunnSpace.sm),
                    trailingAccessory,
                  ],
                ],
              ),
            ],
          ),
        ),
      ],
    );

    final rowContent = trimmedSnippet.isEmpty
        ? mainRow
        : Column(
            mainAxisSize: MainAxisSize.min,
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              mainRow,
              const SizedBox(height: 8),
              _InboxSnippetShelf(
                entryId: entry.id,
                snippet: trimmedSnippet,
                isLive: isLiveHighlight,
                expanded: isQuickReplySelected,
                alertColor: alertColor,
                palette: palette,
              ),
            ],
          );

    final selectedAccent = alertColor ?? scheme.primary;
    final cardColor = isQuickReplySelected
        ? Color.alphaBlend(
            selectedAccent.withValues(
              alpha: theme.brightness == Brightness.dark ? 0.12 : 0.08,
            ),
            scheme.surfaceContainerHighest,
          )
        : (needsAttention
              ? scheme.surfaceContainerHighest
              : scheme.surfaceContainerHigh);
    final cardShape = isQuickReplySelected
        ? RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(12),
            side: BorderSide(color: selectedAccent, width: 1.5),
          )
        : null;

    final card = Card(
      key: ValueKey('inbox-item:${entry.nodeName}:${entry.tab}'),
      elevation: 0,
      color: cardColor,
      shape: cardShape,
      clipBehavior: Clip.antiAlias,
      child: InkWell(
        onTap: onTap,
        child: ConstrainedBox(
          constraints: const BoxConstraints(minHeight: tunnRowMinHeight),
          child: Padding(
            padding: const EdgeInsets.symmetric(
              horizontal: TunnSpace.md,
              vertical: 10,
            ),
            child: nodeOnline
                ? rowContent
                : Opacity(opacity: 0.72, child: rowContent),
          ),
        ),
      ),
    );

    final direction = item.canMarkRead
        ? DismissDirection.endToStart
        : DismissDirection.none;
    final swipeIcon = filter == InboxFilter.unread || isUnread
        ? Icons.mark_email_read_outlined
        : Icons.mark_email_unread_outlined;

    return Dismissible(
      key: ValueKey('inbox-dismiss:${filter.name}:${entry.id}'),
      direction: direction,
      background: const SizedBox.shrink(),
      secondaryBackground: Container(
        alignment: Alignment.centerRight,
        padding: const EdgeInsets.symmetric(horizontal: TunnSpace.lg),
        decoration: BoxDecoration(
          color: scheme.surfaceContainerHigh,
          borderRadius: BorderRadius.circular(10),
        ),
        child: Icon(swipeIcon, color: scheme.primary),
      ),
      confirmDismiss: (dir) async {
        if (!item.canMarkRead || dir != DismissDirection.endToStart) {
          return false;
        }
        if (filter == InboxFilter.unread) {
          return true;
        }
        if (isUnread) {
          onMarkRead();
        } else {
          onMarkUnread();
        }
        // Row stays in the All list; return false so Dismissible snaps back
        // cleanly instead of asserting.
        return false;
      },
      onDismissed: (dir) {
        if (dir == DismissDirection.endToStart &&
            filter == InboxFilter.unread) {
          onMarkRead();
        }
      },
      child: card,
    );
  }
}

class _InboxSnippetShelf extends StatelessWidget {
  const _InboxSnippetShelf({
    required this.entryId,
    required this.snippet,
    required this.isLive,
    required this.alertColor,
    required this.palette,
    this.expanded = false,
  });

  final String entryId;
  final String snippet;
  final bool isLive;
  final bool expanded;
  final Color? alertColor;
  final AppPalette palette;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final background = theme.brightness == Brightness.dark
        ? Color.alphaBlend(
            Colors.black.withValues(alpha: 0.34),
            palette.canvasFor(theme.brightness),
          )
        : Color.alphaBlend(
            scheme.onSurface.withValues(alpha: 0.045),
            scheme.surfaceContainerLow,
          );
    final borderColor = scheme.outlineVariant.withValues(
      alpha: isLive ? 0.85 : 0.55,
    );
    final stripeColor = isLive
        ? (alertColor ?? scheme.primary).withValues(alpha: 0.85)
        : scheme.outlineVariant;

    return Container(
      key: ValueKey('inbox-snippet:$entryId'),
      decoration: BoxDecoration(
        color: background,
        borderRadius: BorderRadius.circular(6),
        border: Border.all(color: borderColor, width: 0.75),
      ),
      child: ClipRRect(
        borderRadius: BorderRadius.circular(5.25),
        child: IntrinsicHeight(
          child: Row(
            crossAxisAlignment: CrossAxisAlignment.stretch,
            children: [
              Container(width: 2.5, color: stripeColor),
              Expanded(
                child: Padding(
                  padding: const EdgeInsets.fromLTRB(9, 7, 10, 7),
                  child: Text(
                    snippet,
                    maxLines: expanded ? 10 : (isLive ? 5 : 2),
                    overflow: TextOverflow.ellipsis,
                    style: TextStyle(
                      fontFamily: 'AtkynsonMonoNerdFontMono',
                      fontSize: 11.0,
                      height: 1.38,
                      color: isLive
                          ? scheme.onSurface.withValues(alpha: 0.88)
                          : scheme.onSurfaceVariant.withValues(alpha: 0.72),
                    ),
                  ),
                ),
              ),
            ],
          ),
        ),
      ),
    );
  }
}

class _InboxQuickReplyButton extends StatelessWidget {
  const _InboxQuickReplyButton({
    required this.entryId,
    required this.selected,
    required this.accentColor,
    required this.onPressed,
  });

  final String entryId;
  final bool selected;
  final Color accentColor;
  final VoidCallback onPressed;

  @override
  Widget build(BuildContext context) {
    final foreground = selected
        ? (ThemeData.estimateBrightnessForColor(accentColor) == Brightness.dark
              ? Colors.white
              : Colors.black)
        : accentColor;
    final background = selected
        ? accentColor
        : accentColor.withValues(alpha: 0.12);

    return Tooltip(
      message: selected ? 'Hide quick reply' : 'Quick reply',
      child: Semantics(
        button: true,
        selected: selected,
        label: selected ? 'Hide quick reply' : 'Quick reply',
        child: Material(
          color: background,
          shape: RoundedRectangleBorder(
            borderRadius: BorderRadius.circular(999),
            side: BorderSide(
              color: selected
                  ? accentColor
                  : accentColor.withValues(alpha: 0.35),
              width: 0.75,
            ),
          ),
          clipBehavior: Clip.antiAlias,
          child: InkWell(
            key: ValueKey('inbox-quick-reply-toggle:$entryId'),
            onTap: onPressed,
            child: Padding(
              padding: const EdgeInsets.symmetric(horizontal: 7, vertical: 3),
              child: Row(
                mainAxisSize: MainAxisSize.min,
                children: [
                  Icon(Icons.dialpad_rounded, size: 13, color: foreground),
                  const SizedBox(width: 3),
                  Text(
                    'Reply',
                    style: TextStyle(
                      fontSize: 11,
                      height: 1.15,
                      fontWeight: FontWeight.w600,
                      color: foreground,
                    ),
                  ),
                ],
              ),
            ),
          ),
        ),
      ),
    );
  }
}

class _InboxQuickReplyTray extends StatelessWidget {
  const _InboxQuickReplyTray({
    required this.item,
    required this.targetTitle,
    required this.index,
    required this.totalCount,
    required this.palette,
    required this.onSendText,
    required this.onSendKey,
    required this.onNextBlocked,
    required this.onOpenTerminal,
    required this.onDismiss,
  });

  final InboxProjectionItem item;
  final String targetTitle;
  final int index;
  final int totalCount;
  final AppPalette palette;
  final ValueChanged<String> onSendText;
  final TerminalBlockedKeySender onSendKey;
  final VoidCallback? onNextBlocked;
  final VoidCallback onOpenTerminal;
  final VoidCallback onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final brightness = theme.brightness;
    final scheme = theme.colorScheme;
    final alertColor =
        agentStatusColor(item.entry.alertState, palette, brightness) ??
        scheme.primary;

    final safePadding = MediaQuery.paddingOf(context);
    return DecoratedBox(
      key: const ValueKey('inbox-quick-reply-tray'),
      decoration: BoxDecoration(
        color: palette.canvasFor(brightness),
        border: Border(
          top: BorderSide(color: palette.hairlineFor(brightness)),
        ),
      ),
      child: SafeArea(
        top: false,
        left: false,
        right: false,
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Padding(
              padding: EdgeInsets.fromLTRB(
                safePadding.left + 12,
                8,
                safePadding.right + 8,
                6,
              ),
              child: Row(
                children: [
                  AgentStatusDot(color: alertColor, size: 8),
                  const SizedBox(width: 8),
                  Expanded(
                    child: Text(
                      '$targetTitle · ${item.entry.nodeName}',
                      key: const ValueKey('inbox-quick-reply-target'),
                      maxLines: 1,
                      overflow: TextOverflow.ellipsis,
                      style: theme.textTheme.labelMedium?.copyWith(
                        color: palette.foregroundFor(brightness),
                        fontWeight: FontWeight.w600,
                      ),
                    ),
                  ),
                  if (totalCount > 1) ...[
                    const SizedBox(width: 6),
                    Container(
                      key: const ValueKey('inbox-quick-reply-counter'),
                      padding: const EdgeInsets.symmetric(
                        horizontal: 6,
                        vertical: 2,
                      ),
                      decoration: BoxDecoration(
                        color: scheme.surfaceContainerHighest,
                        borderRadius: BorderRadius.circular(999),
                      ),
                      child: Text(
                        '${index + 1}/$totalCount',
                        style: theme.textTheme.labelSmall?.copyWith(
                          color: palette.mutedForegroundFor(brightness),
                          fontWeight: FontWeight.w600,
                          fontFeatures: const [FontFeature.tabularFigures()],
                        ),
                      ),
                    ),
                  ],
                  const SizedBox(width: 8),
                  Material(
                    color: scheme.surfaceContainerHigh,
                    borderRadius: BorderRadius.circular(8),
                    clipBehavior: Clip.antiAlias,
                    child: InkWell(
                      key: const ValueKey('inbox-quick-reply-open-terminal'),
                      onTap: onOpenTerminal,
                      child: Padding(
                        padding: const EdgeInsets.symmetric(
                          horizontal: 8,
                          vertical: 5,
                        ),
                        child: Row(
                          mainAxisSize: MainAxisSize.min,
                          children: [
                            Icon(
                              Icons.terminal_rounded,
                              size: 14,
                              color: palette.accentFor(brightness),
                            ),
                            const SizedBox(width: 4),
                            Text(
                              'Open terminal',
                              style: theme.textTheme.labelSmall?.copyWith(
                                color: palette.foregroundFor(brightness),
                                fontWeight: FontWeight.w600,
                              ),
                            ),
                          ],
                        ),
                      ),
                    ),
                  ),
                ],
              ),
            ),
            Padding(
              padding: EdgeInsets.fromLTRB(0, 0, safePadding.right + 4, 8),
              child: TerminalBlockedKeypad(
                palette: palette,
                brightness: brightness,
                safePadding: safePadding,
                onSendText: onSendText,
                onSendKey: onSendKey,
                onSecondaryAction: onNextBlocked,
                secondaryTooltip: 'Next blocked',
                secondaryIcon: Icons.skip_next_rounded,
                secondaryKey: const ValueKey('inbox-quick-reply-next'),
                onDismiss: onDismiss,
                dismissTooltip: 'Close quick reply',
              ),
            ),
          ],
        ),
      ),
    );
  }
}

class _InboxEmptyState extends StatelessWidget {
  const _InboxEmptyState({
    required this.filter,
    required this.workingCount,
    required this.idleCount,
    required this.onOpenRoomTab,
  });

  final InboxFilter filter;
  final int workingCount;
  final int idleCount;
  final VoidCallback onOpenRoomTab;

  String? _roomHint() {
    final parts = <String>[
      if (workingCount > 0) '$workingCount working',
      if (idleCount > 0) '$idleCount idle',
    ];
    if (parts.isEmpty) return null;
    return '${parts.join(', ')} in Room →';
  }

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    final hint = _roomHint();
    final (icon, title, subtitle) = switch (filter) {
      InboxFilter.unread => (
        Icons.check_circle_outline_rounded,
        'All caught up',
        'Nothing needs attention',
      ),
      InboxFilter.all => (
        Icons.inbox_outlined,
        'No reminders yet',
        'Completed, blocked, and error alerts appear here for 7 days',
      ),
    };
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(TunnSpace.xl),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(
              icon,
              size: 44,
              color: scheme.onSurfaceVariant.withValues(alpha: 0.7),
            ),
            const SizedBox(height: TunnSpace.md),
            Text(
              title,
              style: theme.textTheme.titleMedium?.copyWith(
                fontWeight: FontWeight.w700,
              ),
            ),
            const SizedBox(height: TunnSpace.xs),
            Text(
              subtitle,
              textAlign: TextAlign.center,
              style: theme.textTheme.bodyMedium?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
            if (hint != null) ...[
              const SizedBox(height: TunnSpace.lg),
              InkWell(
                key: const ValueKey('inbox-zero-room-hint'),
                onTap: onOpenRoomTab,
                borderRadius: BorderRadius.circular(TunnRadius.well),
                child: Padding(
                  padding: const EdgeInsets.symmetric(
                    horizontal: TunnSpace.md,
                    vertical: TunnSpace.sm,
                  ),
                  child: Text(
                    hint,
                    style: theme.textTheme.bodySmall?.copyWith(
                      color: scheme.onSurfaceVariant,
                      fontWeight: FontWeight.w500,
                    ),
                  ),
                ),
              ),
            ],
          ],
        ),
      ),
    );
  }
}

class _PushDeniedHintBanner extends StatelessWidget {
  const _PushDeniedHintBanner({
    required this.onOpenSettings,
    required this.onDismiss,
  });

  final VoidCallback? onOpenSettings;
  final VoidCallback? onDismiss;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final scheme = theme.colorScheme;
    return Container(
      key: const ValueKey('inbox-push-denied-hint'),
      padding: const EdgeInsets.symmetric(
        horizontal: TunnSpace.md,
        vertical: TunnSpace.sm,
      ),
      decoration: BoxDecoration(
        color: scheme.surfaceContainerHigh,
        borderRadius: BorderRadius.circular(10),
        border: Border.all(
          color: scheme.outlineVariant.withValues(alpha: 0.6),
        ),
      ),
      child: Row(
        children: [
          Icon(
            Icons.notifications_off_outlined,
            size: 18,
            color: scheme.onSurfaceVariant,
          ),
          const SizedBox(width: TunnSpace.sm),
          Expanded(
            child: Text(
              'Alerts are off in iOS Settings.',
              style: theme.textTheme.bodySmall?.copyWith(
                color: scheme.onSurfaceVariant,
              ),
            ),
          ),
          if (onOpenSettings != null)
            TextButton(
              key: const ValueKey('inbox-push-denied-settings'),
              onPressed: onOpenSettings,
              style: TextButton.styleFrom(
                visualDensity: VisualDensity.compact,
                padding: const EdgeInsets.symmetric(horizontal: TunnSpace.sm),
              ),
              child: const Text('Settings'),
            ),
          if (onDismiss != null)
            IconButton(
              key: const ValueKey('inbox-push-denied-dismiss'),
              onPressed: onDismiss,
              icon: const Icon(Icons.close_rounded, size: 18),
              tooltip: 'Dismiss',
              visualDensity: VisualDensity.compact,
              padding: EdgeInsets.zero,
              constraints: const BoxConstraints(minWidth: 28, minHeight: 28),
            ),
        ],
      ),
    );
  }
}

class _InboxErrorState extends StatelessWidget {
  const _InboxErrorState({
    required this.message,
    required this.isHostKeyMismatch,
    required this.onRetry,
    required this.onReenroll,
    required this.onResetHostKey,
  });

  final String message;
  final bool isHostKeyMismatch;
  final VoidCallback onRetry;
  final VoidCallback onReenroll;
  final VoidCallback onResetHostKey;

  @override
  Widget build(BuildContext context) {
    final theme = Theme.of(context);
    final colorScheme = theme.colorScheme;
    return Center(
      child: Padding(
        padding: const EdgeInsets.all(24),
        child: Column(
          mainAxisSize: MainAxisSize.min,
          children: [
            Icon(Icons.cloud_off_rounded, size: 40, color: colorScheme.error),
            const SizedBox(height: 12),
            Text(message, textAlign: TextAlign.center),
            if (isHostKeyMismatch) ...[
              const SizedBox(height: 8),
              Text(
                relayHostKeyMismatchHint,
                key: const ValueKey('room-error-host-key-hint'),
                textAlign: TextAlign.center,
                style: theme.textTheme.bodySmall?.copyWith(
                  color: colorScheme.onSurfaceVariant,
                  height: 1.35,
                ),
              ),
            ],
            const SizedBox(height: 16),
            Wrap(
              alignment: WrapAlignment.center,
              spacing: 8,
              runSpacing: 8,
              children: [
                TextButton(
                  onPressed: onReenroll,
                  child: const Text('Re-enroll'),
                ),
                if (isHostKeyMismatch)
                  OutlinedButton(
                    key: const ValueKey('room-error-reset-host-key'),
                    onPressed: onResetHostKey,
                    child: const Text('Reset host key'),
                  ),
                FilledButton(onPressed: onRetry, child: const Text('Retry')),
              ],
            ),
          ],
        ),
      ),
    );
  }
}

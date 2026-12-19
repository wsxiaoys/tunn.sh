import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/room/domain/inbox.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// User-interaction and app-bar callbacks for [InboxPage].
@immutable
class InboxPageActions {
  const InboxPageActions({
    required this.onMarkRead,
    required this.onMarkUnread,
    required this.onMarkAllRead,
    required this.onOpenItem,
    required this.onOpenRoomTab,
    required this.onOpenAppearance,
    required this.onDisconnect,
    this.onOpenNetwork,
    this.networkSubtitle,
    this.onSendFeedback,
    this.activeWebTabCount = 0,
    this.onOpenWebHub,
  });

  final ValueChanged<InboxProjectionItem> onMarkRead;
  final ValueChanged<InboxProjectionItem> onMarkUnread;
  final VoidCallback onMarkAllRead;
  final ValueChanged<InboxProjectionItem> onOpenItem;
  final VoidCallback onOpenRoomTab;
  final VoidCallback onOpenAppearance;
  final VoidCallback onDisconnect;
  final VoidCallback? onOpenNetwork;
  final String? networkSubtitle;
  final VoidCallback? onSendFeedback;
  final int activeWebTabCount;
  final VoidCallback? onOpenWebHub;
}

/// Configuration for the passive iOS push-denied hint banner in [InboxPage].
@immutable
class InboxPushHintConfig {
  const InboxPushHintConfig({
    this.show = false,
    this.onOpenSettings,
    this.onDismiss,
  });

  /// True when iOS push authorization is denied and the passive hint has not
  /// been dismissed.
  final bool show;

  /// Opens this app's page in the iOS system Settings app.
  final VoidCallback? onOpenSettings;

  /// Dismisses the passive push-denied hint.
  final VoidCallback? onDismiss;
}

/// Optional clock, filter-mode, and projection overrides for [InboxPage].
@immutable
class InboxPageOptions {
  const InboxPageOptions({
    this.clock = DateTime.now,
    this.initialFilter = InboxFilter.unread,
    this.filter,
    this.onFilterChanged,
    this.projectRoom,
  }) : assert(
         (filter == null) == (onFilterChanged == null),
         'filter and onFilterChanged must be provided together',
       );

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
}

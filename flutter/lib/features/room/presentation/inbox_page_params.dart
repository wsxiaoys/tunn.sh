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

/// Optional clock and projection overrides for [InboxPage].
@immutable
class InboxPageOptions {
  const InboxPageOptions({
    this.clock = DateTime.now,
    this.projectRoom,
  });

  /// Injectable clock for deterministic relative time formatting in tests.
  final DateTime Function() clock;

  /// Optional memoized projector (e.g. `InboxCoordinator.project`) so building
  /// this page reuses the coordinator's cached [InboxProjection] instead of
  /// recomputing [projectInbox] on every frame.
  final InboxProjection Function(RoomInfo room)? projectRoom;
}

import 'package:tunn_app/features/room/domain/inbox.dart';

/// Persistence contract for per-room Inbox reminder entries.
abstract interface class InboxRepository {
  /// Loads the persisted Inbox entries for [roomId], or an empty list when
  /// absent.
  Future<List<InboxEntry>> load(String roomId);

  /// Persists [entries] for [roomId]. Saving an empty list removes the room's
  /// entry so unused rooms do not linger in local storage.
  Future<void> save(String roomId, List<InboxEntry> entries);
}

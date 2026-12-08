import 'package:tunn_app/features/room/domain/room_identity.dart';

/// One live `info --json --watch` stream. Calling [stop] cancels the
/// underlying watch and releases its resources; it is idempotent.
abstract interface class RoomWatchHandle {
  /// Raw newline-delimited JSON lines delivered by the relay (each either an
  /// `infoOutput` snapshot or an `{"error":"..."}` notice on stream end).
  Stream<String> get lines;

  /// Cancels the watch and closes [lines]. Idempotent.
  void stop();
}

/// Factory for live room watches, injectable into [AppShell] so tests can
/// drive watch snapshots and stream failures without the native dylib.
abstract interface class RoomWatchSource {
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  });
}

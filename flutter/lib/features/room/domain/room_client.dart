import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// Fetches the room by running `info --json` over an SSH session to the relay.
///
/// The real implementation connects to the relay and executes the command; a
/// test double returns a canned [RoomInfo].
abstract interface class RoomClient {
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  });
}

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

/// The relay accepted the device: it is now a member of [room] named [name].
/// [jump] is the relay's `ssh -J` address (`tunn.sh`, `host:port`) from the
/// welcome, when the relay sent one.
class PairingWelcome {
  const PairingWelcome({required this.room, required this.name, this.jump});

  final String room;
  final String name;
  final String? jump;
}

/// Pairing ended without a welcome: the relay refused ([code] set from its
/// `error` message), the socket failed, or the user cancelled.
class PairingFailure extends AppFailure {
  const PairingFailure(super.message, {this.code, this.cancelled = false});

  /// The relay's error code (`pairing`, `denied`, `limited`, …), when it sent
  /// one.
  final String? code;

  /// The user cancelled; nothing to show.
  final bool cancelled;
}

/// One pairing attempt in flight. [result] completes with the welcome or
/// throws [PairingFailure]; [cancel] closes the socket at once, so the relay
/// abandons its claim and the admin's TUI prompt clears.
class PairingSession {
  const PairingSession({
    required this.result,
    required void Function() onCancel,
  }) : _cancel = onCancel;

  final Future<PairingWelcome> result;
  final void Function() _cancel;

  void cancel() => _cancel();
}

/// Domain contract for pairing a device identity with a room via a
/// [PairingLink].
abstract interface class PairingClient {
  PairingSession start({
    required PairingLink link,
    required RoomIdentity identity,
    String? label,
    void Function(String fingerprint)? onPending,
  });
}

import 'dart:convert';
import 'dart:isolate';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';

/// The relay's SSH username. tunn.sh authenticates callers by public key and
/// ignores the username, but the client wants a non-empty one. It matches
/// [Dartssh2RoomClient] so both paths authenticate as the same principal and
/// share the engine's pooled relay connection.
const _relayUsername = 'tunn.sh';

/// Runs `tunn_room_info` and resolves its raw JSON reply, or null when the
/// embedded engine (or those symbols) is unavailable. It is a seam so a test can
/// drive [NativeRoomClient] with no dylib, and so the blocking call runs off the
/// UI isolate.
typedef RoomInfoInvoker =
    Future<String?> Function({
      required String relay,
      required String user,
      required String keyPem,
      required String relayHostKey,
    });

/// The room client that runs `info --json` over the embedded engine's shared
/// relay connection pool (`tunn_room_info`), so a room refresh reuses the same
/// warm relay connection a terminal open or node dial will use — bringing the
/// hot-connect relay overhead in line with the desktop client (0 handshakes, 1
/// RTT). When the engine (or the symbol on an older dylib) is unavailable it
/// falls back to [fallback] (the relay bastion client), so the app still works.
///
/// Relay host-key verification: [relayHostKey] carries the relay's pinned
/// `authorized_keys` line when the app has one; the embedded dial bridge the
/// same app already uses passes `""` (accept any), so this path matches that
/// existing trust and never *adds* a weaker decision than the one already made
/// for every terminal/SOCKS connection. When there is no pin the [fallback]
/// path still performs its own known-host (TOFU) verification.
class NativeRoomClient implements RoomClient {
  NativeRoomClient({
    required RoomClient fallback,
    RoomInfoInvoker? invoke,
    String relayHostKey = '',
  }) : _fallback = fallback,
       _invoke = invoke ?? isolateRoomInfo,
       _relayHostKey = relayHostKey;

  final RoomClient _fallback;
  final RoomInfoInvoker _invoke;
  final String _relayHostKey;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    if (!relay.isValid) {
      throw const AppFailure('Enter a relay host and port.');
    }
    final raw = await _invoke(
      relay: relay.endpoint,
      user: _relayUsername,
      keyPem: identity.privateKeyPem,
      relayHostKey: _relayHostKey,
    );
    if (raw == null) {
      // The embedded engine, or these symbols on an older dylib, is
      // unavailable: the relay bastion client is the fallback.
      return _fallback.fetchRoom(relay: relay, identity: identity);
    }
    return parseTunnRoomInfo(raw);
  }
}

/// Loads the embedded engine inside a background isolate and runs
/// `tunn_room_info`, which blocks up to ~20s (it dials the relay and runs
/// `info --json`), so the UI thread stays responsive. Returns null when the
/// engine is absent or predates the symbol, so the caller falls back; a
/// `{"error":...}` reply is a real failure and is surfaced, not swallowed.
Future<String?> isolateRoomInfo({
  required String relay,
  required String user,
  required String keyPem,
  required String relayHostKey,
}) {
  return Isolate.run(() {
    final library = TunnDialLibrary.tryLoad();
    if (library == null || !library.supportsRoomInfo) {
      return null;
    }
    return library.roomInfo(
      relay: relay,
      user: user,
      keyPem: keyPem,
      relayHostKey: relayHostKey,
    );
  });
}

/// Parses the JSON `tunn_room_info` returns:
///
///   `{"output":"<room json>"}` on success
///   `{"error":"..."}`          on failure
///
/// Returns the parsed [RoomInfo], or throws [AppFailure] with the bridge's
/// error (a relay refusal) or a clear message when the reply is malformed or
/// carries no room object.
RoomInfo parseTunnRoomInfo(String json) {
  final Object? decoded;
  try {
    decoded = jsonDecode(json);
  } on FormatException {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  if (decoded is! Map) {
    throw const AppFailure('The tunn dial bridge returned an invalid reply.');
  }
  final error = decoded['error'];
  if (error is String && error.isNotEmpty) {
    throw AppFailure('The relay refused the room request.', error);
  }
  final output = decoded['output'];
  if (output is! String) {
    throw const AppFailure(
      'The tunn dial bridge returned no room information.',
    );
  }
  final info = RoomInfo.tryParse(output);
  if (info == null) {
    throw const AppFailure(
      'The relay did not return room information. Is this a tunn.sh relay?',
    );
  }
  return info;
}

import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/data/pairing_link.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:pinenacl/ed25519.dart' as ed25519;

/// The domain separator of the device sign-in signature
/// (`relayproto.SignInContext`).
const String signInContext = 'tunn-relay-v1\x00';

/// What a device signs to prove its key on one relay WebSocket
/// (`relayproto.SignInMessage`): `SignInContext ‖ nonce ‖ origin ‖ 0x00 ‖ host`.
/// The origin is the page origin the socket sent; the host is the relay's own
/// (its `Host` header), so a signature cannot be replayed at another relay.
Uint8List signInMessage(List<int> nonce, String origin, String host) {
  final builder = BytesBuilder(copy: false)
    ..add(utf8.encode(signInContext))
    ..add(nonce)
    ..add(utf8.encode(origin))
    ..addByte(0)
    ..add(utf8.encode(host));
  return builder.toBytes();
}

/// Signs [message] with the identity's Ed25519 key (pinenacl), returning the
/// raw 64-byte signature.
Uint8List signWithIdentity(RoomIdentity identity, Uint8List message) {
  final pairs = SSHKeyPair.fromPem(identity.privateKeyPem);
  final pair = pairs.isEmpty ? null : pairs.first;
  if (pair is! OpenSSHEd25519KeyPair) {
    throw const AppFailure('The app key is not an Ed25519 key.');
  }
  final signer = ed25519.SigningKey.fromValidBytes(pair.privateKey);
  return Uint8List.fromList(signer.sign(message).signature.asTypedList);
}

/// The device label suggested to the room (the relay normalizes it into the
/// member name the admin sees and can edit), e.g. `iphone`, `macos`.
String defaultPairingLabel([TargetPlatform? platform]) {
  switch (platform ?? defaultTargetPlatform) {
    case TargetPlatform.iOS:
      return 'iphone';
    case TargetPlatform.macOS:
      return 'macos';
    case TargetPlatform.android:
      return 'android';
    case TargetPlatform.linux:
      return 'linux';
    case TargetPlatform.windows:
      return 'windows';
    case TargetPlatform.fuchsia:
      return 'fuchsia';
  }
}

/// The relay accepted the device: it is now a member of [room] named [name].
/// [jump] is the relay's `ssh -J` address (`tunn.sh`, `host:port`) from the
/// first room snapshot, when the relay sent one before the socket closed.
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

/// The minimal WebSocket the pairing handshake needs, so tests can stand in
/// for `dart:io`.
abstract class PairingSocket {
  Stream<Object?> get messages;
  void send(String text);
  Future<void> close();
}

typedef PairingSocketConnector =
    Future<PairingSocket> Function(Uri uri, {required String origin});

/// One pairing attempt in flight. [result] completes with the welcome or
/// throws [PairingFailure]; [cancel] closes the socket at once, so the relay
/// abandons its claim and the admin's TUI prompt clears.
class PairingSession {
  PairingSession._(this.result, this._cancel);

  final Future<PairingWelcome> result;
  final void Function() _cancel;

  void cancel() => _cancel();
}

/// Speaks the relay's `/v1/control` pairing handshake — the same one the web
/// app runs after opening a pairing link — directly from Dart:
///
/// 1. connect with the link's page origin as `Origin`;
/// 2. read `challenge{nonce}`, answer `hello{key, sig, token, label}` signed
///    over [signInMessage];
/// 3. `pending{fingerprint}` while the admin decides in `ssh tunn.sh`;
/// 4. `welcome{room, name}` (then a `room` snapshot carrying `jump`), or
///    `error{code, error}`.
class PairingClient {
  PairingClient({PairingSocketConnector? connect, this.snapshotTimeout})
    : _connect = connect ?? _ioConnect;

  final PairingSocketConnector _connect;

  /// How long to wait after the welcome for the first room snapshot (it names
  /// the relay's SSH address). Null uses two seconds.
  final Duration? snapshotTimeout;

  PairingSession start({
    required PairingLink link,
    required RoomIdentity identity,
    String? label,
    void Function(String fingerprint)? onPending,
  }) {
    final completer = Completer<PairingWelcome>();
    PairingSocket? socket;
    StreamSubscription<Object?>? subscription;
    Timer? snapshotTimer;
    var cancelled = false;
    PairingWelcome? welcome;

    void finish({PairingWelcome? value, PairingFailure? error}) {
      snapshotTimer?.cancel();
      if (completer.isCompleted) return;
      if (error != null) {
        completer.completeError(error);
      } else {
        completer.complete(value);
      }
      unawaited(subscription?.cancel());
      final open = socket;
      if (open != null) unawaited(open.close().catchError((Object _) {}));
    }

    void onMessage(Object? data) {
      if (data is! String) return;
      final Object? decoded;
      try {
        decoded = jsonDecode(data);
      } on FormatException {
        return;
      }
      if (decoded is! Map<String, Object?>) return;
      switch (decoded['type']) {
        case 'challenge':
          final nonce = decoded['nonce'];
          if (nonce is! String) {
            finish(
              error: const PairingFailure('The relay sent a bad challenge.'),
            );
            return;
          }
          try {
            final message = signInMessage(
              base64.decode(nonce),
              link.origin,
              link.relayHost,
            );
            final sig = signWithIdentity(identity, message);
            socket!.send(
              jsonEncode({
                'type': 'hello',
                'key': identity.publicKeyOpenSsh,
                'sig': base64.encode(sig),
                'token': link.secret,
                'label': label ?? defaultPairingLabel(),
              }),
            );
          } on Object catch (error) {
            finish(
              error: PairingFailure('Could not sign in to the relay: $error'),
            );
          }
        case 'pending':
          final fingerprint = decoded['fingerprint'];
          onPending?.call(fingerprint is String ? fingerprint : '');
        case 'welcome':
          final room = decoded['room'];
          final name = decoded['name'];
          welcome = PairingWelcome(
            room: room is String ? room : '',
            name: name is String ? name : '',
          );
          // The relay follows the welcome with a room snapshot naming its SSH
          // address; give it a moment, then finish either way.
          snapshotTimer = Timer(
            snapshotTimeout ?? const Duration(seconds: 2),
            () => finish(value: welcome),
          );
        case 'room':
          final paired = welcome;
          if (paired == null) return;
          final jump = decoded['jump'];
          finish(
            value: PairingWelcome(
              room: paired.room,
              name: paired.name,
              jump: jump is String && jump.isNotEmpty ? jump : null,
            ),
          );
        case 'error':
          final error = decoded['error'];
          final code = decoded['code'];
          finish(
            error: PairingFailure(
              error is String && error.isNotEmpty
                  ? _sentence(error)
                  : 'The relay refused pairing.',
              code: code is String ? code : null,
            ),
          );
      }
    }

    void onDone() {
      final paired = welcome;
      if (paired != null) {
        finish(value: paired);
        return;
      }
      finish(
        error: cancelled
            ? const PairingFailure('Pairing cancelled.', cancelled: true)
            : const PairingFailure(
                'The relay closed the connection before pairing finished.',
              ),
      );
    }

    Future<void> run() async {
      final PairingSocket opened;
      try {
        opened = await _connect(link.controlUri, origin: link.origin);
      } on Object catch (error) {
        finish(
          error: cancelled
              ? const PairingFailure('Pairing cancelled.', cancelled: true)
              : PairingFailure(
                  'Could not reach the relay at ${link.relayHost}: $error',
                ),
        );
        return;
      }
      if (completer.isCompleted) {
        unawaited(opened.close().catchError((Object _) {}));
        return;
      }
      socket = opened;
      subscription = opened.messages.listen(
        onMessage,
        onError: (Object error) {
          if (cancelled) return;
          finish(error: PairingFailure('The relay connection failed: $error'));
        },
        onDone: onDone,
        cancelOnError: true,
      );
    }

    unawaited(run());
    return PairingSession._(completer.future, () {
      cancelled = true;
      finish(
        error: const PairingFailure('Pairing cancelled.', cancelled: true),
      );
    });
  }
}

String _sentence(String message) {
  if (message.isEmpty) return message;
  return message[0].toUpperCase() + message.substring(1);
}

Future<PairingSocket> _ioConnect(Uri uri, {required String origin}) async {
  final socket = await WebSocket.connect(
    uri.toString(),
    headers: {'Origin': origin},
  ).timeout(const Duration(seconds: 15));
  return _IoPairingSocket(socket);
}

class _IoPairingSocket implements PairingSocket {
  _IoPairingSocket(this._socket);

  final WebSocket _socket;

  @override
  Stream<Object?> get messages => _socket;

  @override
  void send(String text) => _socket.add(text);

  @override
  Future<void> close() => _socket.close(WebSocketStatus.normalClosure);
}

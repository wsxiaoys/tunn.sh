import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';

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

/// Production [PairingClient] backed by the embedded Go engine's
/// `tunn_pair_start` / `tunn_pair_stop` FFI exports (`internal/tnet.Client.Pair`).
///
/// Each pairing attempt owns a [ReceivePort] whose `nativePort` is handed to
/// the Go bridge along with `NativeApi.initializeApiDLData` (the bridge
/// performs one-time `Dart_InitializeApiDL`). Go posts JSON event messages:
///
/// - `{"type":"pending","fingerprint":"SHA256:..."}` -> [onPending]
/// - `{"type":"welcome","room":"...","name":"...","jump":"..."}` -> completes
///   with [PairingWelcome]
/// - `{"type":"error","error":"...","code":"...","cancelled":true}` ->
///   completes with [PairingFailure]
class NativePairingClient implements PairingClient {
  NativePairingClient(
    this._backend, {
    Pointer<Void>? dartApi,
    @visibleForTesting ReceivePort Function()? createReceivePort,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new;

  final TunnDialBackend _backend;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;

  @override
  PairingSession start({
    required PairingLink link,
    required RoomIdentity identity,
    String? label,
    void Function(String fingerprint)? onPending,
  }) {
    final completer = Completer<PairingWelcome>();
    final receivePort = _createReceivePort();
    StreamSubscription<dynamic>? subscription;
    String? sessionId;
    var closed = false;

    void cleanup() {
      if (closed) return;
      closed = true;
      unawaited(subscription?.cancel());
      subscription = null;
      receivePort.close();
    }

    void finish({PairingWelcome? value, PairingFailure? error}) {
      if (completer.isCompleted) return;
      cleanup();
      if (error != null) {
        completer.completeError(error);
      } else {
        completer.complete(value);
      }
    }

    subscription = receivePort.listen((message) {
      if (closed || completer.isCompleted) return;
      if (message is! String) return;
      final Object? decoded;
      try {
        decoded = jsonDecode(message);
      } on FormatException {
        return;
      }
      if (decoded is! Map<String, Object?>) return;
      switch (decoded['type']) {
        case 'pending':
          final fingerprint = decoded['fingerprint'];
          onPending?.call(fingerprint is String ? fingerprint : '');
        case 'welcome':
          final room = decoded['room'];
          final name = decoded['name'];
          final jump = decoded['jump'];
          finish(
            value: PairingWelcome(
              room: room is String ? room : '',
              name: name is String ? name : '',
              jump: jump is String && jump.isNotEmpty ? jump : null,
            ),
          );
        case 'error':
          final cancelled = decoded['cancelled'] == true;
          final error = decoded['error'];
          final code = decoded['code'];
          finish(
            error: PairingFailure(
              error is String && error.isNotEmpty
                  ? (cancelled ? error : _sentence(error))
                  : (cancelled
                        ? 'Pairing cancelled.'
                        : 'The relay refused pairing.'),
              code: code is String && code.isNotEmpty ? code : null,
              cancelled: cancelled,
            ),
          );
      }
    });

    final String reply;
    try {
      reply = _backend.pairStart(
        link: link.raw,
        keyPem: identity.libtunnKeySpec,
        label: label ?? defaultPairingLabel(),
        port: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
    } on Object catch (error) {
      finish(error: PairingFailure('Could not start pairing: $error'));
      return PairingSession(result: completer.future, onCancel: () {});
    }

    final parsed = _parseStartReply(reply);
    if (parsed.id == null) {
      final err = parsed.error;
      finish(
        error: PairingFailure(
          err != null && err.isNotEmpty
              ? _sentence(err)
              : 'Could not start pairing.',
        ),
      );
      return PairingSession(result: completer.future, onCancel: () {});
    }
    sessionId = parsed.id;

    return PairingSession(
      result: completer.future,
      onCancel: () {
        if (completer.isCompleted) return;
        final id = sessionId;
        finish(
          error: const PairingFailure('Pairing cancelled.', cancelled: true),
        );
        if (id != null) {
          try {
            _backend.pairStop(id);
          } catch (_) {
            // Best-effort cancellation.
          }
        }
      },
    );
  }

  static ({String? id, String? error}) _parseStartReply(String raw) {
    try {
      final decoded = jsonDecode(raw);
      if (decoded is Map) {
        final id = decoded['id'];
        if (id is String && id.isNotEmpty) {
          return (id: id, error: null);
        }
        final error = decoded['error'];
        if (error is String && error.isNotEmpty) {
          return (id: null, error: error);
        }
      }
    } on FormatException {
      return (id: null, error: null);
    }
    return (id: null, error: null);
  }
}

String _sentence(String message) {
  if (message.isEmpty) return message;
  return message[0].toUpperCase() + message.substring(1);
}

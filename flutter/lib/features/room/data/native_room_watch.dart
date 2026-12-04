import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';

import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';

/// Matches [NativeRoomClient] and [NativeTunnDial] so the watch shares the
/// embedded engine's pooled relay connection.
const _relayUsername = 'tunn.sh';

/// One live `info --json --watch` stream. Calling [stop] cancels the
/// underlying watch and releases its resources; it is idempotent.
abstract interface class RoomWatchHandle {
  /// Raw newline-delimited JSON lines delivered by the relay (each either an
  /// `infoOutput` snapshot or an `{"error":"..."}` notice on stream end).
  Stream<String> get lines;

  /// Cancels the watch and closes [lines]. Idempotent.
  void stop();
}

/// Factory for live room watches, injectable into [RoomShell] so tests can
/// drive watch snapshots and stream failures without the native dylib.
abstract interface class RoomWatchSource {
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  });
}

/// Production [RoomWatchSource] backed by the embedded Go engine's
/// `tunn_room_watch_start` / `tunn_room_watch_stop` FFI exports.
///
/// Each started watch owns a [ReceivePort] whose `nativePort` is handed to the
/// Go bridge along with `NativeApi.initializeApiDLData` (the bridge performs
/// one-time `Dart_InitializeApiDL`). Calling [RoomWatchHandle.stop] cancels the
/// Go goroutine and closes the port.
class NativeRoomWatch implements RoomWatchSource {
  NativeRoomWatch(this._backend, {Pointer<Void>? dartApi})
    : _dartApi = dartApi ?? NativeApi.initializeApiDLData;

  final TunnDialBackend _backend;
  final Pointer<Void> _dartApi;

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    if (!relay.isValid) {
      return const _NoopRoomWatchHandle();
    }
    final receivePort = ReceivePort();
    final String reply;
    try {
      reply = _backend.roomWatchStart(
        relay: relay.endpoint,
        user: _relayUsername,
        keyPem: identity.privateKeyPem,
        relayHostKey: relayHostKey,
        port: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
    } catch (_) {
      receivePort.close();
      return const _NoopRoomWatchHandle();
    }
    final id = _parseWatchId(reply);
    if (id == null) {
      receivePort.close();
      return const _NoopRoomWatchHandle();
    }
    return _NativeRoomWatchHandle(_backend, id, receivePort);
  }

  static String? _parseWatchId(String raw) {
    try {
      final decoded = jsonDecode(raw);
      if (decoded is Map) {
        final id = decoded['id'];
        if (id is String && id.isNotEmpty) {
          return id;
        }
      }
    } on FormatException {
      return null;
    }
    return null;
  }
}

class _NativeRoomWatchHandle implements RoomWatchHandle {
  _NativeRoomWatchHandle(this._backend, this._id, this._receivePort) {
    _controller = StreamController<String>(onCancel: stop);
    _portSubscription = _receivePort.listen(
      (message) {
        if (_stopped || _controller.isClosed) return;
        if (message is String) {
          _controller.add(message);
        }
      },
      onDone: () {
        if (!_controller.isClosed) {
          unawaited(_controller.close());
        }
      },
    );
  }

  final TunnDialBackend _backend;
  final String _id;
  final ReceivePort _receivePort;
  late final StreamController<String> _controller;
  StreamSubscription<dynamic>? _portSubscription;
  bool _stopped = false;

  @override
  Stream<String> get lines => _controller.stream;

  @override
  void stop() {
    if (_stopped) return;
    _stopped = true;
    try {
      _backend.roomWatchStop(_id);
    } catch (_) {
      // Best-effort cancellation.
    }
    unawaited(_portSubscription?.cancel());
    _portSubscription = null;
    _receivePort.close();
    if (!_controller.isClosed) {
      unawaited(_controller.close());
    }
  }
}

class _NoopRoomWatchHandle implements RoomWatchHandle {
  const _NoopRoomWatchHandle();

  @override
  Stream<String> get lines => const Stream<String>.empty();

  @override
  void stop() {}
}

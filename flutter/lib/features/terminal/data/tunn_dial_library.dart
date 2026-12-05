import 'dart:ffi';
import 'dart:io';
import 'dart:isolate';

import 'package:ffi/ffi.dart';

/// The native calls the embedded Go bridge exposes. It is an interface so a test
/// (or a future non-FFI backend) can stand in without the dylib.
abstract interface class TunnDialBackend {
  /// Starts a dial proxy and returns the bridge's raw JSON reply
  /// (`{"addr":...}` or `{"error":...}`).
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
  });

  /// Stops the proxy whose loopback address [start] returned.
  void stop(String addr);

  /// Returns the bridge's raw JSON route reply for the proxy at [addr]:
  /// `{"state":"ready","route":...,"rtt_ms":...}`, `{"state":"pending"}`, or
  /// `{"error":"unknown proxy"}`. Cheap enough to poll.
  String status(String addr);

  /// Runs `tunn netcheck` for [relay] and returns its Result JSON. BLOCKING, up
  /// to ~10s; the caller must run it off the UI thread (a background isolate).
  String netcheck(String relay);

  /// Runs `ssh <relay> info --json` over the embedded engine's shared relay
  /// connection pool and returns its raw JSON reply:
  ///
  ///   `{"output":"<room json>"}` on success
  ///   `{"error":"..."}`          on failure
  ///
  /// It warms the pool on the first call, so a later [start] (a terminal open)
  /// and the next room refresh reuse one warm relay connection. BLOCKING (up to
  /// ~20s), so the caller must run it off the UI thread (a background isolate).
  /// [relayHostKey] is the relay's pinned authorized_keys line, or `""` to
  /// accept any (matching [start]).
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  });

  /// Runs `tunn ping` — the four-route RTT diagnostic (LAN direct, WAN hole
  /// punch, in-room Peer Relay, and the relay) — over the embedded engine's
  /// shared relay connection pool and returns its raw JSON reply:
  ///
  ///   the PingResult JSON on success
  ///   `{"error":"..."}`        on failure
  ///
  /// It does not exec ssh: it drives the in-process relay client, so it works on
  /// iOS. BLOCKING (up to ~25s), so the caller must run it off the UI thread (a
  /// background isolate). [relayHostKey] is the relay's pinned authorized_keys
  /// line, or `""` to accept any (matching [start]).
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  });

  /// Drops every pooled relay connection, so an app returning from the iOS
  /// background or switching networks does not stall on a half-open socket. The
  /// next dial / room-info call dials fresh. Returns `{"ok":true}`.
  String resetRelay();

  /// Starts a background `info --json --watch` stream over the embedded
  /// engine's shared relay connection pool, posting each JSON snapshot line to
  /// the Dart `SendPort` identified by [port] (after one-time
  /// `Dart_InitializeApiDL` with [dartApi]). Returns `{"id":"w..."}` on start
  /// or `{"error":"..."}` on failure.
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  });

  /// Cancels the live room watch identified by [id] (from [roomWatchStart]).
  /// Idempotent.
  void roomWatchStop(String id);
}

typedef _StartNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _StartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _StopNative = Void Function(Pointer<Utf8>);
typedef _StopDart = void Function(Pointer<Utf8>);
typedef _StatusNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _StatusDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _NetcheckNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _NetcheckDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _RoomInfoNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _RoomInfoDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _ResetRelayNative = Pointer<Utf8> Function();
typedef _ResetRelayDart = Pointer<Utf8> Function();
typedef _RoomWatchStartNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Int64,
      Pointer<Void>,
    );
typedef _RoomWatchStartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef _RoomWatchStopNative = Void Function(Pointer<Utf8>);
typedef _RoomWatchStopDart = void Function(Pointer<Utf8>);
typedef _PingNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _PingDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _FreeNative = Void Function(Pointer<Utf8>);
typedef _FreeDart = void Function(Pointer<Utf8>);

/// The embedded Go `tunn dial` engine, exposed to dart:ffi through its C API:
/// `tunn_dial_start` (returns `127.0.0.1:<port>`), `tunn_dial_stop`,
/// `tunn_dial_status` (the live route), `tunn_netcheck` (the local NAT/edge
/// check), `tunn_ping` (the four-route RTT diagnostic over the in-process relay
/// client), and `tunn_dial_free`.
///
/// On macOS the engine ships as the `libtunn.dylib` built by `make dial-lib`
/// and linked into the app bundle; it is loaded there with [DynamicLibrary.open].
/// On iOS the engine is statically linked into Runner.app (built by
/// `make dial-lib-ios` into `TunnDial.xcframework`), so its symbols live in the
/// process image and are resolved with [DynamicLibrary.process]. Either way,
/// when the symbols cannot be found the loader returns null and the caller
/// reports the embedded engine as unavailable.
class TunnDialLibrary implements TunnDialBackend {
  TunnDialLibrary._(
    this._start,
    this._stop,
    this._status,
    this._netcheck,
    this._ping,
    this._free,
    this._roomInfo,
    this._resetRelay,
    this._roomWatchStart,
    this._roomWatchStop,
  );

  final _StartDart _start;
  final _StopDart _stop;
  final _StatusDart _status;
  final _NetcheckDart _netcheck;
  final _PingDart _ping;
  final _FreeDart _free;

  /// The room-info / relay-reset / room-watch symbols. Release builds gate
  /// every exported symbol together, so a library without them is not one this
  /// client loads; [tryLoad] returns null and the caller reports the engine as
  /// unavailable rather than falling back to a second relay client.
  final _RoomInfoDart _roomInfo;
  final _ResetRelayDart _resetRelay;
  final _RoomWatchStartDart _roomWatchStart;
  final _RoomWatchStopDart _roomWatchStop;

  /// Loads the bridge. An explicit [overridePath] (and `$TUNN_DIAL_LIB`) wins on
  /// every platform, so tests and dev runs can point at a specific library.
  ///
  /// Then, on iOS, the process image is consulted via [processLibrary]
  /// ([DynamicLibrary.process] by default): the Go engine is linked into
  /// Runner.app there rather than side-loaded as a dylib. On other platforms the
  /// `@rpath` bundle and dev-checkout candidates are tried with
  /// [DynamicLibrary.open] as before.
  ///
  /// Returns null when nothing resolves (the caller then falls back to the relay
  /// bastion), so a build without the engine still runs.
  ///
  /// [isIOS] and [processLibrary] exist only so a test can exercise the iOS path
  /// on a host that is not iOS itself.
  static TunnDialLibrary? tryLoad({
    String? overridePath,
    bool? isIOS,
    DynamicLibrary Function()? processLibrary,
  }) {
    final ios = isIOS ?? Platform.isIOS;

    for (final path in _explicitCandidates(overridePath)) {
      final library = _openLibrary(() => DynamicLibrary.open(path));
      if (library != null) {
        return library;
      }
    }

    if (ios) {
      // The statically linked engine cannot be found by a path lookup; resolve
      // it from the process image. Absent symbols mean a build without the Go
      // engine, so fall back to the relay bastion.
      return _openLibrary(processLibrary ?? DynamicLibrary.process);
    }

    for (final path in _dylibCandidates()) {
      final library = _openLibrary(() => DynamicLibrary.open(path));
      if (library != null) {
        return library;
      }
    }
    return null;
  }

  /// Resolves the ten C symbols from [open]; returns null (rather than
  /// throwing) when the library cannot be loaded or a symbol is missing, so one
  /// bad candidate does not abort the search.
  static TunnDialLibrary? _openLibrary(DynamicLibrary Function() open) {
    try {
      final lib = open();
      return TunnDialLibrary._(
        lib.lookupFunction<_StartNative, _StartDart>('tunn_dial_start'),
        lib.lookupFunction<_StopNative, _StopDart>('tunn_dial_stop'),
        lib.lookupFunction<_StatusNative, _StatusDart>('tunn_dial_status'),
        lib.lookupFunction<_NetcheckNative, _NetcheckDart>('tunn_netcheck'),
        lib.lookupFunction<_PingNative, _PingDart>('tunn_ping'),
        lib.lookupFunction<_FreeNative, _FreeDart>('tunn_dial_free'),
        lib.lookupFunction<_RoomInfoNative, _RoomInfoDart>('tunn_room_info'),
        lib.lookupFunction<_ResetRelayNative, _ResetRelayDart>('tunn_relay_reset'),
        lib.lookupFunction<_RoomWatchStartNative, _RoomWatchStartDart>(
          'tunn_room_watch_start',
        ),
        lib.lookupFunction<_RoomWatchStopNative, _RoomWatchStopDart>(
          'tunn_room_watch_stop',
        ),
      );
    } catch (_) {
      return null;
    }
  }

  /// The explicit override and the `$TUNN_DIAL_LIB` env var, in that order.
  static Iterable<String> _explicitCandidates(String? overridePath) sync* {
    if (overridePath != null && overridePath.isNotEmpty) {
      yield overridePath;
    }
    final env = Platform.environment['TUNN_DIAL_LIB'];
    if (env != null && env.isNotEmpty) {
      yield env;
    }
  }

  /// The macOS-oriented `@rpath` / dev-checkout candidates, tried on every
  /// non-iOS platform.
  static Iterable<String> _dylibCandidates() sync* {
    yield '@rpath/libtunn.dylib';
    yield '${Directory.current.path}/macos/Frameworks/libtunn.dylib';
    final executable = File(Platform.resolvedExecutable).parent;
    yield '${executable.path}/../Frameworks/libtunn.dylib';
  }

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    final relayC = relay.toNativeUtf8();
    final targetC = target.toNativeUtf8();
    final portC = port.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      final result = _start(relayC, targetC, portC, userC, keyC, hostKeyC);
      if (result == nullptr) {
        return '{"error":"the tunn dial bridge returned nothing"}';
      }
      try {
        return result.toDartString();
      } finally {
        _free(result);
      }
    } finally {
      malloc
        ..free(relayC)
        ..free(targetC)
        ..free(portC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC);
    }
  }

  @override
  void stop(String addr) {
    final addrC = addr.toNativeUtf8();
    try {
      _stop(addrC);
    } finally {
      malloc.free(addrC);
    }
  }

  @override
  String status(String addr) => _stringCall(_status, addr);

  @override
  String netcheck(String relay) => _stringCall(_netcheck, relay);

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    final relayC = relay.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      final result = _roomInfo(relayC, userC, keyC, hostKeyC);
      if (result == nullptr) {
        return '{"error":"the tunn dial bridge returned nothing"}';
      }
      try {
        return result.toDartString();
      } finally {
        _free(result);
      }
    } finally {
      malloc
        ..free(relayC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC);
    }
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    final relayC = relay.toNativeUtf8();
    final targetC = target.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      final result = _ping(relayC, targetC, userC, keyC, hostKeyC);
      if (result == nullptr) {
        return '{"error":"the tunn dial bridge returned nothing"}';
      }
      try {
        return result.toDartString();
      } finally {
        _free(result);
      }
    } finally {
      malloc
        ..free(relayC)
        ..free(targetC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC);
    }
  }

  @override
  String resetRelay() {
    final result = _resetRelay();
    if (result == nullptr) {
      return '{"error":"the tunn dial bridge returned nothing"}';
    }
    try {
      return result.toDartString();
    } finally {
      _free(result);
    }
  }

  @override
  String roomWatchStart({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    final relayC = relay.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      final result = _roomWatchStart(
        relayC,
        userC,
        keyC,
        hostKeyC,
        port,
        dartApi,
      );
      if (result == nullptr) {
        return '{"error":"the tunn dial bridge returned nothing"}';
      }
      try {
        return result.toDartString();
      } finally {
        _free(result);
      }
    } finally {
      malloc
        ..free(relayC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC);
    }
  }

  @override
  void roomWatchStop(String id) {
    final idC = id.toNativeUtf8();
    try {
      _roomWatchStop(idC);
    } finally {
      malloc.free(idC);
    }
  }

  /// Calls a `char* f(char*)` export, copying the returned string and freeing
  /// both it and the argument. A null return is surfaced as an error object so
  /// the caller's parser degrades instead of dereferencing null.
  String _stringCall(_StatusDart fn, String arg) {
    final argC = arg.toNativeUtf8();
    try {
      final result = fn(argC);
      if (result == nullptr) {
        return '{"error":"the tunn dial bridge returned nothing"}';
      }
      try {
        return result.toDartString();
      } finally {
        _free(result);
      }
    } finally {
      malloc.free(argC);
    }
  }
}

/// Loads the embedded engine inside a background isolate and calls
/// `tunn_relay_reset`, so Go mutex acquisition and pooled socket teardown never
/// block the UI thread. Returns null when the engine is absent.
Future<String?> isolateResetRelay() {
  return Isolate.run(() {
    final library = TunnDialLibrary.tryLoad();
    if (library == null) {
      return null;
    }
    return library.resetRelay();
  });
}

/// Drops pooled relay connections without blocking the UI thread when backed
/// by the real FFI [TunnDialLibrary]; non-FFI [TunnDialBackend] test doubles
/// run directly without spawning an isolate.
Future<String?> resetRelayOffUiThread(TunnDialBackend backend) async {
  if (backend is TunnDialLibrary) {
    return isolateResetRelay();
  }
  return backend.resetRelay();
}

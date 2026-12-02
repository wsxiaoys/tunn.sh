import 'dart:ffi';
import 'dart:io';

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

  /// Drops every pooled relay connection, so an app returning from the iOS
  /// background or switching networks does not stall on a half-open socket. The
  /// next dial / room-info call dials fresh. Returns `{"ok":true}`.
  String resetRelay();

  /// Whether [roomInfo] and [resetRelay] resolve. False for an older library
  /// that predates them, so the caller falls back to its relay client.
  bool get supportsRoomInfo;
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
typedef _FreeNative = Void Function(Pointer<Utf8>);
typedef _FreeDart = void Function(Pointer<Utf8>);

/// The embedded Go `tunn dial` engine, exposed to dart:ffi through its C API:
/// `tunn_dial_start` (returns `127.0.0.1:<port>`), `tunn_dial_stop`,
/// `tunn_dial_status` (the live route), `tunn_netcheck` (the local NAT/edge
/// check), and `tunn_dial_free`.
///
/// On macOS the engine ships as the `libtunn.dylib` built by `make dial-lib`
/// and linked into the app bundle; it is loaded there with [DynamicLibrary.open].
/// On iOS the engine is statically linked into Runner.app (built by
/// `make dial-lib-ios` into `TunnDial.xcframework`), so its symbols live in the
/// process image and are resolved with [DynamicLibrary.process]. Either way,
/// when the symbols cannot be found the loader returns null and the caller
/// falls back to the relay bastion.
class TunnDialLibrary implements TunnDialBackend {
  TunnDialLibrary._(
    this._start,
    this._stop,
    this._status,
    this._netcheck,
    this._free,
    this._roomInfo,
    this._resetRelay,
  );

  final _StartDart _start;
  final _StopDart _stop;
  final _StatusDart _status;
  final _NetcheckDart _netcheck;
  final _FreeDart _free;

  /// The room-info / relay-reset symbols, present only on a newer library. An
  /// older dylib resolves the rest and reports [supportsRoomInfo] false, so the
  /// caller falls back to its relay client instead of failing.
  final _RoomInfoDart? _roomInfo;
  final _ResetRelayDart? _resetRelay;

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

  /// Resolves the five C symbols from [open]; returns null (rather than
  /// throwing) when the library cannot be loaded or a symbol is missing, so one
  /// bad candidate does not abort the search (and an older library without the
  /// route/netcheck symbols falls back to the relay bastion).
  static TunnDialLibrary? _openLibrary(DynamicLibrary Function() open) {
    try {
      final lib = open();
      // The room-info / relay-reset symbols are newer than the rest: resolve
      // them best-effort so an older library (which lacks them) still loads and
      // the caller falls back, rather than the whole engine degrading.
      _RoomInfoDart? roomInfo;
      _ResetRelayDart? resetRelay;
      try {
        roomInfo = lib.lookupFunction<_RoomInfoNative, _RoomInfoDart>(
          'tunn_room_info',
        );
        resetRelay = lib.lookupFunction<_ResetRelayNative, _ResetRelayDart>(
          'tunn_relay_reset',
        );
      } catch (_) {
        roomInfo = null;
        resetRelay = null;
      }
      return TunnDialLibrary._(
        lib.lookupFunction<_StartNative, _StartDart>('tunn_dial_start'),
        lib.lookupFunction<_StopNative, _StopDart>('tunn_dial_stop'),
        lib.lookupFunction<_StatusNative, _StatusDart>('tunn_dial_status'),
        lib.lookupFunction<_NetcheckNative, _NetcheckDart>('tunn_netcheck'),
        lib.lookupFunction<_FreeNative, _FreeDart>('tunn_dial_free'),
        roomInfo,
        resetRelay,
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
  bool get supportsRoomInfo => _roomInfo != null;

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    final fn = _roomInfo;
    if (fn == null) {
      return '{"error":"the tunn dial bridge is too old for room info"}';
    }
    final relayC = relay.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      final result = fn(relayC, userC, keyC, hostKeyC);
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
  String resetRelay() {
    final fn = _resetRelay;
    if (fn == null) {
      // An older library pools nothing this client controls; report success so
      // the foreground-resume path stays unconditional.
      return '{"ok":true}';
    }
    final result = fn();
    if (result == nullptr) {
      return '{"error":"the tunn dial bridge returned nothing"}';
    }
    try {
      return result.toDartString();
    } finally {
      _free(result);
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

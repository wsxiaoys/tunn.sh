import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';

/// The native calls the embedded Go bridge exposes. It is an interface so a test
/// (or a future non-FFI backend) can stand in without the dylib.
abstract interface class TunnDialBackend {
  /// Starts an in-process dial session that pushes raw SSH bytes (`Uint8List`)
  /// and JSON status/closed events (`String`) to [dartPort] via
  /// `Dart_PostCObject` (after one-time `Dart_InitializeApiDL` with [dartApi]).
  /// Returns the bridge's raw JSON reply (`{"id":"d1"}` or `{"error":...}`).
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Enqueues outbound bytes for the live session [id] without blocking.
  /// Returns `0` on success, `-1` if [id] is unknown/closed, or `-2` if the
  /// session's bounded write buffer is full.
  int write(String id, Uint8List data);

  /// Stops the session whose opaque ID [start] returned. Idempotent.
  void stop(String id);

  /// Triggers an immediate liveness probe of the live resume transport for
  /// session [id], or for every active dial session when [id] is empty (`""`).
  /// Strictly non-blocking.
  void probe(String id);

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

  /// Runs a single command (e.g. `push register ...` or `push unregister`)
  /// over the embedded engine's shared relay connection pool and returns its
  /// raw JSON envelope:
  ///
  ///   `{"ok":true,"stdout":"..."}` on success
  ///   `{"ok":false,"error":"..."}` on failure
  ///
  /// BLOCKING (up to ~20s), so the caller must run it off the UI thread (a
  /// background isolate). [relayHostKey] is the relay's pinned
  /// `authorized_keys` line, or `""` to accept any (matching [roomInfo]).
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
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
      Int64,
      Pointer<Void>,
    );
typedef _StartDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      int,
      Pointer<Void>,
    );
typedef _WriteNative = Int32 Function(Pointer<Utf8>, Pointer<Uint8>, Int32);
typedef _WriteDart = int Function(Pointer<Utf8>, Pointer<Uint8>, int);
typedef _StopNative = Void Function(Pointer<Utf8>);
typedef _StopDart = void Function(Pointer<Utf8>);
typedef _ProbeNative = Void Function(Pointer<Utf8>);
typedef _ProbeDart = void Function(Pointer<Utf8>);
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
typedef _RelayExecNative =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
typedef _RelayExecDart =
    Pointer<Utf8> Function(
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
      Pointer<Utf8>,
    );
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
typedef _DebugLogConfigureNative = Pointer<Utf8> Function(Pointer<Utf8>, Int32);
typedef _DebugLogConfigureDart = Pointer<Utf8> Function(Pointer<Utf8>, int);
typedef _DebugLogClearNative = Pointer<Utf8> Function();
typedef _DebugLogClearDart = Pointer<Utf8> Function();
typedef _NetifaceSetNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _NetifaceSetDart = Pointer<Utf8> Function(Pointer<Utf8>);

const String _emptyDialReplyError =
    '{"error":"the tunn dial bridge returned nothing"}';

/// The embedded Go `tunn dial` engine, exposed to dart:ffi through its C API:
/// `tunn_dial_start` (returns opaque session id `{"id":"d1"}`),
/// `tunn_dial_write`, `tunn_dial_stop`, `tunn_dial_probe`, `tunn_netcheck`
/// (the local NAT/edge check), `tunn_ping` (the four-route RTT diagnostic over
/// the in-process relay client), `tunn_room_info`, `tunn_room_watch_start`,
/// `tunn_room_watch_stop`, `tunn_relay_exec`, `tunn_relay_reset`, and
/// `tunn_dial_free`.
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
    this._write,
    this._stop,
    this._probe,
    this._netcheck,
    this._ping,
    this._free,
    this._roomInfo,
    this._relayExec,
    this._resetRelay,
    this._roomWatchStart,
    this._roomWatchStop, {
    _DebugLogConfigureDart? debugLogConfigure,
    _DebugLogClearDart? debugLogClear,
    _NetifaceSetDart? netifaceSet,
  }) : _debugLogConfigure = debugLogConfigure,
       _debugLogClear = debugLogClear,
       _netifaceSet = netifaceSet;

  final _StartDart _start;
  final _WriteDart _write;
  final _StopDart _stop;
  final _ProbeDart _probe;
  final _NetcheckDart _netcheck;
  final _PingDart _ping;
  final TunnFreeDart _free;

  /// The room-info / relay-reset / room-watch symbols. Release builds gate
  /// every exported symbol together, so a library without them is not one this
  /// client loads; [tryBind] returns null and the caller reports the engine as
  /// unavailable rather than falling back to a second relay client.
  final _RoomInfoDart _roomInfo;
  final _RelayExecDart _relayExec;
  final _ResetRelayDart _resetRelay;
  final _RoomWatchStartDart _roomWatchStart;
  final _RoomWatchStopDart _roomWatchStop;

  /// Optional debug-log & platform-netiface symbols. Resolved safely so older
  /// prebuilt binaries in dev/test builds still load when these exports are
  /// absent.
  final _DebugLogConfigureDart? _debugLogConfigure;
  final _DebugLogClearDart? _debugLogClear;
  final _NetifaceSetDart? _netifaceSet;

  /// Binds the dial bridge symbols from an already-opened [lib] using the
  /// shared [free] function pointer. Returns null when any required symbol is
  /// missing.
  static TunnDialLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      _DebugLogConfigureDart? debugLogConfigure;
      try {
        debugLogConfigure = lib
            .lookupFunction<_DebugLogConfigureNative, _DebugLogConfigureDart>(
              'tunn_debug_log_configure',
            );
      } catch (_) {
        debugLogConfigure = null;
      }
      _DebugLogClearDart? debugLogClear;
      try {
        debugLogClear = lib
            .lookupFunction<_DebugLogClearNative, _DebugLogClearDart>(
              'tunn_debug_log_clear',
            );
      } catch (_) {
        debugLogClear = null;
      }
      _NetifaceSetDart? netifaceSet;
      try {
        netifaceSet = lib
            .lookupFunction<_NetifaceSetNative, _NetifaceSetDart>(
              'tunn_netiface_set',
            );
      } catch (_) {
        netifaceSet = null;
      }
      return TunnDialLibrary._(
        lib.lookupFunction<_StartNative, _StartDart>('tunn_dial_start'),
        lib.lookupFunction<_WriteNative, _WriteDart>('tunn_dial_write'),
        lib.lookupFunction<_StopNative, _StopDart>('tunn_dial_stop'),
        lib.lookupFunction<_ProbeNative, _ProbeDart>('tunn_dial_probe'),
        lib.lookupFunction<_NetcheckNative, _NetcheckDart>('tunn_netcheck'),
        lib.lookupFunction<_PingNative, _PingDart>('tunn_ping'),
        free,
        lib.lookupFunction<_RoomInfoNative, _RoomInfoDart>('tunn_room_info'),
        lib.lookupFunction<_RelayExecNative, _RelayExecDart>('tunn_relay_exec'),
        lib.lookupFunction<_ResetRelayNative, _ResetRelayDart>(
          'tunn_relay_reset',
        ),
        lib.lookupFunction<_RoomWatchStartNative, _RoomWatchStartDart>(
          'tunn_room_watch_start',
        ),
        lib.lookupFunction<_RoomWatchStopNative, _RoomWatchStopDart>(
          'tunn_room_watch_stop',
        ),
        debugLogConfigure: debugLogConfigure,
        debugLogClear: debugLogClear,
        netifaceSet: netifaceSet,
      );
    } catch (_) {
      return null;
    }
  }

  /// Loads the bridge by probing candidate `libtunn` locations via
  /// [openTunnDylib]. Returns null when nothing resolves, so a build without
  /// the engine still runs.
  static TunnDialLibrary? tryLoad({
    String? overridePath,
    bool? isIOS,
    bool? isAndroid,
    DynamicLibrary Function()? processLibrary,
    DynamicLibrary Function(String path)? openLibrary,
    Map<String, String>? environment,
  }) => openTunnDylib(
    tryBind,
    overridePath: overridePath,
    isIOS: isIOS,
    isAndroid: isAndroid,
    processLibrary: processLibrary,
    openLibrary: openLibrary,
    environment: environment,
  );

  @override
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    final relayC = relay.toNativeUtf8();
    final targetC = target.toNativeUtf8();
    final portC = port.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        _start(
          relayC,
          targetC,
          portC,
          userC,
          keyC,
          hostKeyC,
          dartPort,
          dartApi,
        ),
        _free,
        emptyError: _emptyDialReplyError,
      );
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
  int write(String id, Uint8List data) {
    final idC = id.toNativeUtf8();
    Pointer<Uint8> buf = nullptr;
    try {
      if (data.isNotEmpty) {
        buf = malloc.allocate<Uint8>(data.length);
        buf.asTypedList(data.length).setAll(0, data);
      }
      return _write(idC, buf, data.length);
    } finally {
      if (buf != nullptr) {
        malloc.free(buf);
      }
      malloc.free(idC);
    }
  }

  @override
  void stop(String id) {
    final idC = id.toNativeUtf8();
    try {
      _stop(idC);
    } finally {
      malloc.free(idC);
    }
  }

  @override
  void probe(String id) {
    final idC = id.toNativeUtf8();
    try {
      _probe(idC);
    } finally {
      malloc.free(idC);
    }
  }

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
      return consumeNativeUtf8(
        _roomInfo(relayC, userC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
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
      return consumeNativeUtf8(
        _ping(relayC, targetC, userC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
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
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    final relayC = relay.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    final cmdC = cmd.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        _relayExec(relayC, userC, keyC, hostKeyC, cmdC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    } finally {
      malloc
        ..free(relayC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC)
        ..free(cmdC);
    }
  }

  @override
  String resetRelay() =>
      consumeNativeUtf8(_resetRelay(), _free, emptyError: _emptyDialReplyError);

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
      return consumeNativeUtf8(
        _roomWatchStart(relayC, userC, keyC, hostKeyC, port, dartApi),
        _free,
        emptyError: _emptyDialReplyError,
      );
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

  /// Configures native rotated debug logging in [dir]. Returns `false` safely
  /// if the symbol is absent from this library build or the native call returns
  /// an error.
  bool configureDebugLog({required String dir, required bool enabled}) {
    final fn = _debugLogConfigure;
    if (fn == null) return false;
    final dirC = dir.toNativeUtf8();
    try {
      final raw = consumeNativeUtf8(
        fn(dirC, enabled ? 1 : 0),
        _free,
        emptyError: _emptyDialReplyError,
      );
      return _isOkJsonReply(raw);
    } catch (_) {
      return false;
    } finally {
      malloc.free(dirC);
    }
  }

  /// Clears native rotated debug log files. Returns `false` safely if the
  /// symbol is absent from this library build or the native call returns an
  /// error.
  bool clearDebugLog() {
    final fn = _debugLogClear;
    if (fn == null) return false;
    try {
      final raw = consumeNativeUtf8(
        fn(),
        _free,
        emptyError: _emptyDialReplyError,
      );
      return _isOkJsonReply(raw);
    } catch (_) {
      return false;
    }
  }

  /// Injects a platform-supplied network interface snapshot (JSON array) into
  /// Go's `internal/netiface` (used on Android 11+ where SELinux blocks Go's
  /// `net.Interfaces()`). Returns `false` safely if the symbol is absent or the
  /// native call returns an error.
  bool setNetworkInterfaces(String interfacesJson) {
    final fn = _netifaceSet;
    if (fn == null) return false;
    final jsonC = interfacesJson.toNativeUtf8();
    try {
      final raw = consumeNativeUtf8(
        fn(jsonC),
        _free,
        emptyError: _emptyDialReplyError,
      );
      return _isOkJsonReply(raw);
    } catch (_) {
      return false;
    } finally {
      malloc.free(jsonC);
    }
  }

  static bool _isOkJsonReply(String raw) {
    try {
      final decoded = jsonDecode(raw);
      if (decoded is! Map) return false;
      if (decoded['ok'] == true) return true;
      if (decoded['ok'] == false) return false;
      final err = decoded['error'];
      if (err is String && err.isNotEmpty) return false;
      return err == null;
    } catch (_) {
      return false;
    }
  }

  /// Calls a `char* f(char*)` export, copying the returned string and freeing
  /// both it and the argument.
  String _stringCall(_NetcheckDart fn, String arg) {
    final argC = arg.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        fn(argC),
        _free,
        emptyError: _emptyDialReplyError,
      );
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

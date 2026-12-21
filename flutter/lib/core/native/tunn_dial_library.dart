import 'dart:convert';
import 'dart:ffi';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_ffi_bindings.g.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';

/// The native calls the embedded Go bridge exposes. It is an interface so a test
/// (or a future non-FFI backend) can stand in without the dylib.
abstract interface class TunnDialBackend {
  /// Starts an in-process dial session that pushes raw SSH bytes (`Uint8List`)
  /// and JSON status/closed events (`String`) to [dartPort] via
  /// `Dart_PostCObject` (after one-time `Dart_InitializeApiDL` with [dartApi]).
  /// Returns the bridge's raw JSON reply (`{"id":1}` or `{"error":...}`).
  String start({
    required String relay,
    required String target,
    required String port,
    required String user,
    required String keyPem,
    required String relayHostKey,
    String room = '',
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Enqueues outbound bytes for the live session [id] without blocking.
  /// Returns `0` on success, `-1` if [id] is unknown/closed, or `-2` if the
  /// session's bounded write buffer is full.
  int write(int id, Uint8List data);

  /// Stops the session whose numeric handle [start] returned. Idempotent.
  void stop(int id);

  /// Triggers an immediate liveness probe of the live resume transport for
  /// session [id], or for every active dial session when [id] is `0`.
  /// Strictly non-blocking.
  void probe(int id);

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

  /// Starts a background `/v1/pair` pairing handshake over the embedded Go
  /// engine (`tunn_pair_start`), posting JSON event messages (`pending`,
  /// `welcome`, `error`) to the Dart `SendPort` identified by [port] (after
  /// one-time `Dart_InitializeApiDL` with [dartApi]). Returns `{"id":"p..."}`
  /// on start or `{"error":"..."}` on immediate validation failure.
  String pairStart({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  });

  /// Cancels the live pairing handshake identified by [id] (from [pairStart]).
  /// Idempotent.
  void pairStop(String id);

  /// Verifies, unseals, decrypts, and validates a node's sealed `AgentsBlob`
  /// JSON in Go (`internal/proto.OpenAgentsBlob`). Returns:
  ///
  ///   `{"ok":true,"agents":[...]}` on success
  ///   `{"ok":false}`               on failure
  String openRoomAgentsBlob({
    required String blobJson,
    required String roomId,
    required String hostKey,
    required String recipientSeedB64,
  });
}

const String _emptyDialReplyError =
    '{"error":"the tunn dial bridge returned nothing"}';

/// The embedded Go `tunn dial` engine, exposed to dart:ffi through its C API:
/// `tunn_dial_start` (returns numeric session handle `{"id":1}`),
/// `tunn_dial_write`, `tunn_dial_stop`, `tunn_dial_probe`, `tunn_netcheck`
/// (the local NAT/edge check), `tunn_ping` (the four-route RTT diagnostic over
/// the in-process relay client), `tunn_room_info`, `tunn_room_watch_start`,
/// `tunn_room_watch_stop`, `tunn_pair_start`, `tunn_pair_stop`,
/// `tunn_relay_exec`, `tunn_relay_reset`, `tunn_ed25519_generate`, and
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
    this._debugLogConfigure,
    this._debugLogClear,
    this._netifaceSet,
    this._openRoomAgentsBlob,
    this._ed25519Generate,
    this._pairStart,
    this._pairStop,
  });

  final TunnDialStartDart _start;
  final TunnDialWriteDart _write;
  final TunnDialStopDart _stop;
  final TunnDialProbeDart _probe;
  final TunnNetcheckDart _netcheck;
  final TunnPingDart _ping;
  final TunnFreeDart _free;

  /// The room-info / relay-reset / room-watch symbols. Release builds gate
  /// every exported symbol together, so a library without them is not one this
  /// client loads; [tryBind] returns null and the caller reports the engine as
  /// unavailable rather than falling back to a second relay client.
  final TunnRoomInfoDart _roomInfo;
  final TunnRelayExecDart _relayExec;
  final TunnRelayResetDart _resetRelay;
  final TunnRoomWatchStartDart _roomWatchStart;
  final TunnRoomWatchStopDart _roomWatchStop;

  /// Optional debug-log & platform-netiface symbols. Resolved safely so older
  /// prebuilt binaries in dev/test builds still load when these exports are
  /// absent.
  final TunnDebugLogConfigureDart? _debugLogConfigure;
  final TunnDebugLogClearDart? _debugLogClear;
  final TunnNetifaceSetDart? _netifaceSet;
  final TunnOpenRoomAgentsBlobDart? _openRoomAgentsBlob;
  final TunnEd25519GenerateDart? _ed25519Generate;
  final TunnPairStartDart? _pairStart;
  final TunnPairStopDart? _pairStop;

  /// Binds the dial bridge symbols from an already-opened [lib] using the
  /// shared [free] function pointer. Returns null when any required symbol is
  /// missing.
  static TunnDialLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      final bindings = TunnFfiBindings(lib);
      return TunnDialLibrary._(
        bindings.lookupTunnDialStart(),
        bindings.lookupTunnDialWrite(),
        bindings.lookupTunnDialStop(),
        bindings.lookupTunnDialProbe(),
        bindings.lookupTunnNetcheck(),
        bindings.lookupTunnPing(),
        free,
        bindings.lookupTunnRoomInfo(),
        bindings.lookupTunnRelayExec(),
        bindings.lookupTunnRelayReset(),
        bindings.lookupTunnRoomWatchStart(),
        bindings.lookupTunnRoomWatchStop(),
        debugLogConfigure: bindings.tryLookupTunnDebugLogConfigure(),
        debugLogClear: bindings.tryLookupTunnDebugLogClear(),
        netifaceSet: bindings.tryLookupTunnNetifaceSet(),
        openRoomAgentsBlob: bindings.tryLookupTunnOpenRoomAgentsBlob(),
        ed25519Generate: bindings.tryLookupTunnEd25519Generate(),
        pairStart: bindings.tryLookupTunnPairStart(),
        pairStop: bindings.tryLookupTunnPairStop(),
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
    String room = '',
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final targetC = target.toNativeUtf8(allocator: arena);
      final portC = port.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      final roomC = room.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _start(
          relayC,
          targetC,
          portC,
          userC,
          keyC,
          hostKeyC,
          roomC,
          dartPort,
          dartApi,
        ),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  int write(int id, Uint8List data) {
    Pointer<Uint8> buf = nullptr;
    try {
      if (data.isNotEmpty) {
        buf = malloc.allocate<Uint8>(data.length);
        buf.asTypedList(data.length).setAll(0, data);
      }
      return _write(id, buf, data.length);
    } finally {
      if (buf != nullptr) {
        malloc.free(buf);
      }
    }
  }

  @override
  void stop(int id) => _stop(id);

  @override
  void probe(int id) => _probe(id);

  @override
  String netcheck(String relay) => _stringCall(_netcheck, relay);

  /// Generates an Ed25519 SSH identity via `tunn_ed25519_generate` and returns
  /// its raw JSON reply (`{"private_key_pem":...,"public_key_openssh":...,
  /// "fingerprint_sha256":...}` on success or `{"error":...}` on failure).
  String ed25519Generate(String requestJson) {
    final fn = _ed25519Generate;
    if (fn == null) {
      return '{"error":"tunn_ed25519_generate is not exported by this engine build"}';
    }
    return _stringCall(fn, requestJson);
  }

  @override
  String roomInfo({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _roomInfo(relayC, userC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String user,
    required String keyPem,
    required String relayHostKey,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final targetC = target.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _ping(relayC, targetC, userC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  String relayExec({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      final cmdC = cmd.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _relayExec(relayC, userC, keyC, hostKeyC, cmdC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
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
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _roomWatchStart(relayC, userC, keyC, hostKeyC, port, dartApi),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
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

  @override
  String pairStart({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    final fn = _pairStart;
    if (fn == null) {
      return '{"error":"tunn_pair_start is not exported by this engine build"}';
    }
    return using((Arena arena) {
      final linkC = link.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final labelC = label.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        fn(linkC, keyC, labelC, port, dartApi),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  void pairStop(String id) {
    final fn = _pairStop;
    if (fn == null) return;
    final idC = id.toNativeUtf8();
    try {
      fn(idC);
    } finally {
      malloc.free(idC);
    }
  }

  @override
  String openRoomAgentsBlob({
    required String blobJson,
    required String roomId,
    required String hostKey,
    required String recipientSeedB64,
  }) {
    final fn = _openRoomAgentsBlob;
    if (fn == null) {
      return '{"ok":false}';
    }
    return using((Arena arena) {
      final blobC = blobJson.toNativeUtf8(allocator: arena);
      final roomC = roomId.toNativeUtf8(allocator: arena);
      final hostKeyC = hostKey.toNativeUtf8(allocator: arena);
      final seedC = recipientSeedB64.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        fn(blobC, roomC, hostKeyC, seedC),
        _free,
        emptyError: '{"ok":false}',
      );
    });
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
  /// Go's `internal/x/netiface` (used on Android 11+ where SELinux blocks Go's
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
  String _stringCall(Pointer<Utf8> Function(Pointer<Utf8>) fn, String arg) {
    return using((Arena arena) {
      final argC = arg.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        fn(argC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }
}

/// Runs `tunn_relay_reset` on the shared FFI worker isolate pool, so Go mutex
/// acquisition and pooled socket teardown never block the UI thread. Returns
/// null when the engine is absent.
Future<String?> isolateResetRelay() {
  return TunnFfiWorkerPool.instance.run((native) {
    final dial = native?.dial;
    if (dial == null) {
      return null;
    }
    return dial.resetRelay();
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

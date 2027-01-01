import 'dart:convert';
import 'dart:ffi';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_ffi_bindings.g.dart';

/// The room, relay, pairing, ping, and netcheck calls exposed by the embedded
/// Go `libtunn` bridge. Abstracted behind an interface so host tests can stand
/// in without the dylib.
abstract interface class TunnDialBackend {
  /// Runs `tunn netcheck` for [relay] and returns its Result JSON. BLOCKING, up
  /// to ~10s; the caller must run it off the UI thread (a background isolate).
  String netcheck(String relay);

  /// Runs `ssh <relay> info --json` over the embedded engine's shared relay
  /// connection pool and returns its raw JSON reply:
  ///
  ///   `{"output":"<room json>"}` on success
  ///   `{"error":"..."}`          on failure
  ///
  /// BLOCKING (up to ~20s), so the caller must run it off the UI thread.
  String roomInfo({
    required String relay,
    required String keyPem,
    required String relayHostKey,
  });

  /// Runs `tunn ping` — the four-route RTT diagnostic (LAN direct, WAN hole
  /// punch, in-room Peer Relay, and the relay) — over the embedded engine's
  /// shared relay connection pool and returns its raw JSON reply.
  /// BLOCKING (up to ~25s), so the caller must run it off the UI thread.
  String ping({
    required String relay,
    required String target,
    required String keyPem,
    required String relayHostKey,
  });

  /// Runs a single command (e.g. `push register ...` or `push unregister`)
  /// over the embedded engine's shared relay connection pool and returns its
  /// raw JSON envelope. BLOCKING (up to ~20s).
  String relayExec({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  });

  /// Drops every pooled relay connection, so an app returning from background
  /// or switching networks does not stall on a half-open socket. Returns
  /// `{"ok":true}`.
  String resetRelay();

  /// Starts a background `info --json --watch` stream over the embedded
  /// engine's shared relay connection pool, posting each JSON snapshot line to
  /// the Dart `SendPort` identified by [port].
  String roomWatchStart({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  });

  /// Cancels the live room watch identified by [id] (from [roomWatchStart]).
  /// Idempotent.
  void roomWatchStop(String id);

  /// Starts a background `/v1/pair` pairing handshake over the embedded Go
  /// engine (`tunn_pair_start`).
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
  /// JSON in Go (`internal/proto.OpenAgentsBlob`).
  String openRoomAgentsBlob({
    required String blobJson,
    required String roomId,
    required String hostKey,
    required String recipientSeedB64,
  });
}

const String _emptyDialReplyError =
    '{"error":"the tunn engine returned nothing"}';

/// Concrete [TunnDialBackend] bound to `cmd/libtunn`'s room/relay/ping/
/// netcheck/pair/debug-log C exports (`tunn_netcheck`, `tunn_ping`,
/// `tunn_room_info`, `tunn_room_watch_start`, `tunn_room_watch_stop`,
/// `tunn_pair_start`, `tunn_pair_stop`, `tunn_relay_exec`, `tunn_relay_reset`,
/// `tunn_ed25519_generate`, and `tunn_dial_free`).
class TunnDialLibrary implements TunnDialBackend {
  TunnDialLibrary._(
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
    this._netifaceSetNat64Prefix,
    this._openRoomAgentsBlob,
    this._ed25519Generate,
    this._pairStart,
    this._pairStop,
  });

  final TunnNetcheckDart _netcheck;
  final TunnPingDart _ping;
  final TunnFreeDart _free;
  final TunnRoomInfoDart _roomInfo;
  final TunnRelayExecDart _relayExec;
  final TunnRelayResetDart _resetRelay;
  final TunnRoomWatchStartDart _roomWatchStart;
  final TunnRoomWatchStopDart _roomWatchStop;
  final TunnDebugLogConfigureDart? _debugLogConfigure;
  final TunnDebugLogClearDart? _debugLogClear;
  final TunnNetifaceSetDart? _netifaceSet;
  final TunnNetifaceSetNat64PrefixDart? _netifaceSetNat64Prefix;
  final TunnOpenRoomAgentsBlobDart? _openRoomAgentsBlob;
  final TunnEd25519GenerateDart? _ed25519Generate;
  final TunnPairStartDart? _pairStart;
  final TunnPairStopDart? _pairStop;

  /// Binds the room/relay bridge symbols from an already-opened [lib] using the
  /// shared [free] (`tunn_dial_free`) function pointer. Returns null when any
  /// required symbol is missing.
  static TunnDialLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      final bindings = TunnFfiBindings(lib);
      return TunnDialLibrary._(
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
        netifaceSetNat64Prefix: bindings.tryLookupTunnNetifaceSetNat64Prefix(),
        openRoomAgentsBlob: bindings.tryLookupTunnOpenRoomAgentsBlob(),
        ed25519Generate: bindings.tryLookupTunnEd25519Generate(),
        pairStart: bindings.tryLookupTunnPairStart(),
        pairStop: bindings.tryLookupTunnPairStop(),
      );
    } catch (_) {
      return null;
    }
  }

  @override
  String netcheck(String relay) => _stringCall(_netcheck, relay);

  /// Generates an Ed25519 SSH identity via `tunn_ed25519_generate`.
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
    required String keyPem,
    required String relayHostKey,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _roomInfo(relayC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  String ping({
    required String relay,
    required String target,
    required String keyPem,
    required String relayHostKey,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final targetC = target.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _ping(relayC, targetC, keyC, hostKeyC),
        _free,
        emptyError: _emptyDialReplyError,
      );
    });
  }

  @override
  String relayExec({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required String cmd,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      final cmdC = cmd.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _relayExec(relayC, keyC, hostKeyC, cmdC),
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
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _roomWatchStart(relayC, keyC, hostKeyC, port, dartApi),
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

  /// Configures native rotated debug logging in [dir].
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

  /// Clears native rotated debug log files.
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
  /// Go's `internal/x/netiface`.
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

  /// Installs or clears a platform-discovered RFC 6052 NAT64 prefix (e.g. from
  /// Android API 30+ `LinkProperties.getNat64Prefix()`) in Go's
  /// `internal/x/netiface`. Passing null or empty clears any prior platform
  /// NAT64 prefix.
  ///
  /// Callers MUST invoke this strictly AFTER [setNetworkInterfaces] for the
  /// same snapshot because `tunn_netiface_set` invalidates cached NAT64 state
  /// whenever the interface snapshot changes.
  bool setNetworkNat64Prefix(String? prefix) {
    final fn = _netifaceSetNat64Prefix;
    if (fn == null) return false;
    final prefixC = (prefix?.trim() ?? '').toNativeUtf8();
    try {
      final raw = consumeNativeUtf8(
        fn(prefixC),
        _free,
        emptyError: _emptyDialReplyError,
      );
      return _isOkJsonReply(raw);
    } catch (_) {
      return false;
    } finally {
      malloc.free(prefixC);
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

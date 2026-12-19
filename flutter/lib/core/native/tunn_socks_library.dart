import 'dart:ffi';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_ffi_bindings.g.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';

/// The native SOCKS5 calls the embedded Go bridge exposes. It is an interface so
/// a test (or a future non-FFI backend) can stand in without the dylib.
abstract interface class TunnSocksBackend {
  /// Starts an in-process SOCKS5 proxy for one room and returns the bridge's
  /// raw JSON reply: `{"addr":"127.0.0.1:<port>","user":"...","pass":"..."}` on
  /// success, `{"error":"..."}` otherwise.
  String start({
    required String relay,
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  });

  /// Replaces the node list of the proxy at [addr] — without touching its
  /// listener or its credentials. An empty [nodesJson] means "no nodes".
  /// Returns the bridge's raw JSON reply: `{"ok":true}` or `{"error":"..."}`.
  String updateNodes(String addr, String nodesJson);

  /// Replaces the set of `<host>:<port>` origins whose HTTP `Host` header is
  /// rewritten to `localhost:<port>` on the proxy at [addr]. [originsJson] is
  /// a JSON array of origin strings (e.g. `["laptop.tunn:5173"]`). Returns the
  /// bridge's raw JSON reply: `{"ok":true}` or `{"error":"..."}`.
  String setRewriteHosts(String addr, String originsJson);

  /// Selects (or clears, when [nodeName] is empty) the exit node used for
  /// outbound public traffic on the proxy at [addr]. Returns the bridge's raw
  /// JSON reply: `{"ok":true,"node":"<name>","status":"<status>"}` or
  /// `{"error":"..."}`.
  String setExit(String addr, String nodeName);

  /// Updates the exit routing policy (e.g. `""`, `"all"`, `"bypass:86"`,
  /// `"only:86"`) on the proxy at [addr]. Returns the bridge's raw JSON reply:
  /// `{"ok":true,"route":"<canonical>"}` or `{"error":"..."}`.
  String setExitRoute(String addr, String route);

  /// Drops the proxy's pooled node connections while keeping its listener, so
  /// a foregrounded browser keeps the address it is configured with. Returns
  /// the bridge's raw JSON reply: `{"ok":true}` or `{"error":"..."}`.
  String reset(String addr);

  /// Closes the proxy whose address [start] returned. It is idempotent.
  void stop(String addr);
}

const String _emptySocksReplyError =
    '{"error":"the tunn socks bridge returned nothing"}';

/// The embedded Go SOCKS5 engine (`internal/socks`), exposed to dart:ffi through
/// its C API: `tunn_socks_start`, `tunn_socks_update_nodes`,
/// `tunn_socks_set_rewrite_hosts`, `tunn_socks_reset` and `tunn_socks_stop`.
/// Returned strings are released with `tunn_dial_free`, the free shared with
/// the `tunn dial` bridge.
///
/// On macOS the engine ships inside the same `libtunn.dylib` the dial bridge
/// loads (built by `make dial-lib`) and is loaded with [DynamicLibrary.open]; on
/// iOS it is statically linked into Runner.app (built by `make dial-lib-ios`
/// into `TunnDial.xcframework`) and resolved from the process image with
/// [DynamicLibrary.process]. When the symbols cannot be found the loader
/// returns null and the caller surfaces "browsing needs the embedded engine"
/// instead of crashing.
class TunnSocksLibrary implements TunnSocksBackend {
  TunnSocksLibrary._(
    this._start,
    this._updateNodes,
    this._setRewriteHosts,
    this._setExit,
    this._setExitRoute,
    this._reset,
    this._stop,
    this._free,
  );

  final TunnSocksStartDart _start;
  final TunnSocksUpdateNodesDart _updateNodes;
  final TunnSocksSetRewriteHostsDart _setRewriteHosts;
  final TunnSocksSetExitDart _setExit;
  final TunnSocksSetExitRouteDart _setExitRoute;
  final TunnSocksResetDart _reset;
  final TunnSocksStopDart _stop;
  final TunnFreeDart _free;

  /// Binds the SOCKS5 bridge symbols from an already-opened [lib] using the
  /// shared [free] function pointer. Returns null when any required symbol is
  /// missing (e.g. an older library without SOCKS5 exports).
  static TunnSocksLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      final bindings = TunnFfiBindings(lib);
      return TunnSocksLibrary._(
        bindings.lookupTunnSocksStart(),
        bindings.lookupTunnSocksUpdateNodes(),
        bindings.lookupTunnSocksSetRewriteHosts(),
        bindings.lookupTunnSocksSetExit(),
        bindings.lookupTunnSocksSetExitRoute(),
        bindings.lookupTunnSocksReset(),
        bindings.lookupTunnSocksStop(),
        free,
      );
    } catch (_) {
      return null;
    }
  }

  /// Loads the bridge by probing candidate `libtunn` locations via
  /// [openTunnDylib]. Returns null when nothing resolves, so a build without
  /// the engine still runs.
  static TunnSocksLibrary? tryLoad({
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
    required String user,
    required String keyPem,
    required String relayHostKey,
    required String nodesJson,
  }) {
    return using((Arena arena) {
      final relayC = relay.toNativeUtf8(allocator: arena);
      final userC = user.toNativeUtf8(allocator: arena);
      final keyC = keyPem.toNativeUtf8(allocator: arena);
      final hostKeyC = relayHostKey.toNativeUtf8(allocator: arena);
      final nodesC = nodesJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _start(relayC, userC, keyC, hostKeyC, nodesC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    });
  }

  @override
  String updateNodes(String addr, String nodesJson) {
    return using((Arena arena) {
      final addrC = addr.toNativeUtf8(allocator: arena);
      final nodesC = nodesJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _updateNodes(addrC, nodesC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    });
  }

  @override
  String setRewriteHosts(String addr, String originsJson) {
    return using((Arena arena) {
      final addrC = addr.toNativeUtf8(allocator: arena);
      final originsC = originsJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _setRewriteHosts(addrC, originsC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    });
  }

  @override
  String setExit(String addr, String nodeName) {
    return using((Arena arena) {
      final addrC = addr.toNativeUtf8(allocator: arena);
      final nodeC = nodeName.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _setExit(addrC, nodeC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    });
  }

  @override
  String setExitRoute(String addr, String route) {
    return using((Arena arena) {
      final addrC = addr.toNativeUtf8(allocator: arena);
      final routeC = route.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _setExitRoute(addrC, routeC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    });
  }

  @override
  String reset(String addr) {
    final addrC = addr.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        _reset(addrC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    } finally {
      malloc.free(addrC);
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
}

/// Runs `tunn_socks_reset` for [addr] on the shared FFI worker isolate pool, so
/// Go mutex acquisition, socket teardown, and TCP listener rebinding never
/// block the UI thread.
Future<String> isolateSocksReset(String addr) {
  return TunnFfiWorkerPool.instance.run((native) {
    final socks = native?.socks;
    if (socks == null) {
      return '{"error":"the tunn socks engine is unavailable"}';
    }
    return socks.reset(addr);
  });
}

/// Runs `tunn_socks_set_exit` for [addr] and [nodeName] on the shared FFI
/// worker isolate pool, so the up-to-15s QUIC exit dial never blocks the UI
/// thread.
Future<String> isolateSocksSetExit(String addr, String nodeName) {
  return TunnFfiWorkerPool.instance.run((native) {
    final socks = native?.socks;
    if (socks == null) {
      return '{"error":"the tunn socks engine is unavailable"}';
    }
    return socks.setExit(addr, nodeName);
  });
}

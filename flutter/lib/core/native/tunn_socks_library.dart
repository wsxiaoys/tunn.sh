import 'dart:ffi';
import 'dart:isolate';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';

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

  /// Drops the proxy's pooled node connections while keeping its listener, so
  /// a foregrounded browser keeps the address it is configured with. Returns
  /// the bridge's raw JSON reply: `{"ok":true}` or `{"error":"..."}`.
  String reset(String addr);

  /// Closes the proxy whose address [start] returned. It is idempotent.
  void stop(String addr);
}

typedef _StartNative =
    Pointer<Utf8> Function(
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
    );
typedef _TwoStringNative =
    Pointer<Utf8> Function(Pointer<Utf8>, Pointer<Utf8>);
typedef _TwoStringDart = Pointer<Utf8> Function(Pointer<Utf8>, Pointer<Utf8>);
typedef _OneStringNative = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _OneStringDart = Pointer<Utf8> Function(Pointer<Utf8>);
typedef _StopNative = Void Function(Pointer<Utf8>);
typedef _StopDart = void Function(Pointer<Utf8>);

const String _emptySocksReplyError =
    '{"error":"the tunn socks bridge returned nothing"}';

/// The embedded Go SOCKS5 engine (`internal/socks`), exposed to dart:ffi through
/// its C API: `tunn_socks_start`, `tunn_socks_update_nodes`, `tunn_socks_reset`
/// and `tunn_socks_stop`. Returned strings are released with `tunn_dial_free`,
/// the free shared with the `tunn dial` bridge.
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
    this._reset,
    this._stop,
    this._free,
  );

  final _StartDart _start;
  final _TwoStringDart _updateNodes;
  final _OneStringDart _reset;
  final _StopDart _stop;
  final TunnFreeDart _free;

  /// Binds the SOCKS5 bridge symbols from an already-opened [lib] using the
  /// shared [free] function pointer. Returns null when any required symbol is
  /// missing (e.g. an older library without SOCKS5 exports).
  static TunnSocksLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      return TunnSocksLibrary._(
        lib.lookupFunction<_StartNative, _StartDart>('tunn_socks_start'),
        lib.lookupFunction<_TwoStringNative, _TwoStringDart>(
          'tunn_socks_update_nodes',
        ),
        lib.lookupFunction<_OneStringNative, _OneStringDart>(
          'tunn_socks_reset',
        ),
        lib.lookupFunction<_StopNative, _StopDart>('tunn_socks_stop'),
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
    final relayC = relay.toNativeUtf8();
    final userC = user.toNativeUtf8();
    final keyC = keyPem.toNativeUtf8();
    final hostKeyC = relayHostKey.toNativeUtf8();
    final nodesC = nodesJson.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        _start(relayC, userC, keyC, hostKeyC, nodesC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    } finally {
      malloc
        ..free(relayC)
        ..free(userC)
        ..free(keyC)
        ..free(hostKeyC)
        ..free(nodesC);
    }
  }

  @override
  String updateNodes(String addr, String nodesJson) {
    final addrC = addr.toNativeUtf8();
    final nodesC = nodesJson.toNativeUtf8();
    try {
      return consumeNativeUtf8(
        _updateNodes(addrC, nodesC),
        _free,
        emptyError: _emptySocksReplyError,
      );
    } finally {
      malloc
        ..free(addrC)
        ..free(nodesC);
    }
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

/// Loads the embedded SOCKS5 engine inside a background isolate and calls
/// `tunn_socks_reset` for [addr], so Go mutex acquisition, socket teardown,
/// and TCP listener rebinding never block the UI thread.
Future<String> isolateSocksReset(String addr) {
  return Isolate.run(() {
    final library = TunnSocksLibrary.tryLoad();
    if (library == null) {
      return '{"error":"the tunn socks engine is unavailable"}';
    }
    return library.reset(addr);
  });
}

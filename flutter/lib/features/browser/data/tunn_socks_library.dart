import 'dart:ffi';
import 'dart:io';
import 'dart:isolate';

import 'package:ffi/ffi.dart';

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
typedef _FreeNative = Void Function(Pointer<Utf8>);
typedef _FreeDart = void Function(Pointer<Utf8>);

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
  final _FreeDart _free;

  /// Loads the bridge. An explicit [overridePath] (and `$TUNN_DIAL_LIB`) wins on
  /// every platform, so tests and dev runs can point at a specific library.
  /// Then, on iOS, the process image is consulted via [processLibrary]
  /// ([DynamicLibrary.process] by default): the Go engine is linked into
  /// Runner.app there rather than side-loaded as a dylib. On other platforms the
  /// `@rpath` bundle and dev-checkout candidates are tried with
  /// [DynamicLibrary.open].
  ///
  /// Returns null when nothing resolves, so a build without the engine still
  /// runs.
  ///
  /// [isIOS] and [processLibrary] exist only so a test can exercise the iOS path
  /// on a host that is not iOS itself.
  static TunnSocksLibrary? tryLoad({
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
  /// socks symbols falls back to "no browsing").
  static TunnSocksLibrary? _openLibrary(DynamicLibrary Function() open) {
    try {
      final lib = open();
      return TunnSocksLibrary._(
        lib.lookupFunction<_StartNative, _StartDart>('tunn_socks_start'),
        lib.lookupFunction<_TwoStringNative, _TwoStringDart>(
          'tunn_socks_update_nodes',
        ),
        lib.lookupFunction<_OneStringNative, _OneStringDart>(
          'tunn_socks_reset',
        ),
        lib.lookupFunction<_StopNative, _StopDart>('tunn_socks_stop'),
        lib.lookupFunction<_FreeNative, _FreeDart>('tunn_dial_free'),
      );
    } catch (_) {
      return null;
    }
  }

  static Iterable<String> _explicitCandidates(String? overridePath) sync* {
    if (overridePath != null && overridePath.isNotEmpty) {
      yield overridePath;
    }
    final env = Platform.environment['TUNN_DIAL_LIB'];
    if (env != null && env.isNotEmpty) {
      yield env;
    }
  }

  static Iterable<String> _dylibCandidates() sync* {
    yield '@rpath/libtunn.dylib';
    yield '${Directory.current.path}/macos/Frameworks/libtunn.dylib';
    final executable = File(Platform.resolvedExecutable).parent;
    yield '${executable.path}/../Frameworks/libtunn.dylib';
  }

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
      final result = _start(relayC, userC, keyC, hostKeyC, nodesC);
      return _consume(result);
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
      return _consume(_updateNodes(addrC, nodesC));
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
      return _consume(_reset(addrC));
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

  /// Copies a returned C string and frees it. A null return is surfaced as an
  /// error object so the caller's parser degrades instead of dereferencing null.
  String _consume(Pointer<Utf8> result) {
    if (result == nullptr) {
      return '{"error":"the tunn socks bridge returned nothing"}';
    }
    try {
      return result.toDartString();
    } finally {
      _free(result);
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

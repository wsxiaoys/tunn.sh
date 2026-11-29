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
typedef _FreeNative = Void Function(Pointer<Utf8>);
typedef _FreeDart = void Function(Pointer<Utf8>);

/// `libtunn.dylib`, built by `make dial-lib` and linked into the macOS app, is
/// the embedded Go `tunn dial` engine. This is the dart:ffi view of its C API:
/// `tunn_dial_start` (returns `127.0.0.1:<port>`) and `tunn_dial_stop`.
class TunnDialLibrary implements TunnDialBackend {
  TunnDialLibrary._(this._start, this._stop, this._free);

  final _StartDart _start;
  final _StopDart _stop;
  final _FreeDart _free;

  /// Loads the bridge, trying an explicit path, `$TUNN_DIAL_LIB`, the app
  /// bundle's `@rpath`, and a dev checkout, in that order. Returns null when
  /// none load (the caller then falls back to the relay bastion), so a build
  /// without the dylib still runs.
  static TunnDialLibrary? tryLoad({String? overridePath}) {
    for (final path in _candidates(overridePath)) {
      try {
        final lib = DynamicLibrary.open(path);
        return TunnDialLibrary._(
          lib.lookupFunction<_StartNative, _StartDart>('tunn_dial_start'),
          lib.lookupFunction<_StopNative, _StopDart>('tunn_dial_stop'),
          lib.lookupFunction<_FreeNative, _FreeDart>('tunn_dial_free'),
        );
      } catch (_) {
        // Try the next candidate.
      }
    }
    return null;
  }

  static Iterable<String> _candidates(String? overridePath) sync* {
    if (overridePath != null && overridePath.isNotEmpty) {
      yield overridePath;
    }
    final env = Platform.environment['TUNN_DIAL_LIB'];
    if (env != null && env.isNotEmpty) {
      yield env;
    }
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
}

import 'dart:ffi';
import 'dart:io';

import 'package:conduit/core/native/tunn_dial_library.dart';
import 'package:conduit/core/native/tunn_socks_library.dart';
import 'package:ffi/ffi.dart';

export 'package:conduit/core/native/tunn_dial_library.dart';
export 'package:conduit/core/native/tunn_socks_library.dart';

/// Native signature of `tunn_dial_free`, shared by all `libtunn` C exports
/// that return heap-allocated UTF-8 strings.
typedef TunnFreeNative = Void Function(Pointer<Utf8>);

/// Dart signature of `tunn_dial_free`.
typedef TunnFreeDart = void Function(Pointer<Utf8>);

/// Copies a native UTF-8 string returned by `libtunn` and frees it via [free].
/// When [ptr] is [nullptr], returns [emptyError] so the caller's parser
/// degrades cleanly instead of dereferencing null.
String consumeNativeUtf8(
  Pointer<Utf8> ptr,
  TunnFreeDart free, {
  required String emptyError,
}) {
  if (ptr == nullptr) {
    return emptyError;
  }
  try {
    return ptr.toDartString();
  } finally {
    free(ptr);
  }
}

/// Probes candidate locations for `libtunn` in priority order, resolves the
/// shared `tunn_dial_free` symbol, and invokes [bind] on each candidate until
/// one returns a non-null result.
///
/// Probing order:
/// 1. Explicit candidates: [overridePath] (if non-empty), then
///    `Platform.environment['TUNN_DIAL_LIB']` (if non-empty).
/// 2. On iOS (`isIOS ?? Platform.isIOS`): [processLibrary]
///    ([DynamicLibrary.process] by default), because the Go engine is statically
///    linked into `Runner.app`.
/// 3. On other platforms: `@rpath/libtunn.dylib`,
///    `${Directory.current.path}/macos/Frameworks/libtunn.dylib`, and
///    `${File(Platform.resolvedExecutable).parent.path}/../Frameworks/libtunn.dylib`.
///
/// Errors opening a candidate or resolving symbols are caught so one bad
/// candidate does not abort the search. Returns null when no candidate binds.
T? openTunnDylib<T>(
  T? Function(DynamicLibrary lib, TunnFreeDart free) bind, {
  String? overridePath,
  bool? isIOS,
  DynamicLibrary Function()? processLibrary,
}) {
  final ios = isIOS ?? Platform.isIOS;

  for (final path in _explicitCandidates(overridePath)) {
    final result = _tryOpen(() => DynamicLibrary.open(path), bind);
    if (result != null) {
      return result;
    }
  }

  if (ios) {
    return _tryOpen(processLibrary ?? DynamicLibrary.process, bind);
  }

  for (final path in _dylibCandidates()) {
    final result = _tryOpen(() => DynamicLibrary.open(path), bind);
    if (result != null) {
      return result;
    }
  }

  return null;
}

T? _tryOpen<T>(
  DynamicLibrary Function() open,
  T? Function(DynamicLibrary lib, TunnFreeDart free) bind,
) {
  try {
    final lib = open();
    final free = lib.lookupFunction<TunnFreeNative, TunnFreeDart>(
      'tunn_dial_free',
    );
    return bind(lib, free);
  } catch (_) {
    return null;
  }
}

Iterable<String> _explicitCandidates(String? overridePath) sync* {
  if (overridePath != null && overridePath.isNotEmpty) {
    yield overridePath;
  }
  final env = Platform.environment['TUNN_DIAL_LIB'];
  if (env != null && env.isNotEmpty) {
    yield env;
  }
}

Iterable<String> _dylibCandidates() sync* {
  yield '@rpath/libtunn.dylib';
  yield '${Directory.current.path}/macos/Frameworks/libtunn.dylib';
  final executable = File(Platform.resolvedExecutable).parent;
  yield '${executable.path}/../Frameworks/libtunn.dylib';
}

/// Unified handle to the embedded `libtunn` Go engine, binding both the dial
/// bridge ([dial]) and the SOCKS5 bridge ([socks]) from the same
/// [DynamicLibrary] handle and sharing one `tunn_dial_free` function pointer.
class TunnNativeLibrary {
  const TunnNativeLibrary({this.dial, this.socks});

  /// The dial / room-info / room-watch / ping / netcheck bridge, or null if
  /// its symbols were not present in the loaded library.
  final TunnDialLibrary? dial;

  /// The in-process SOCKS5 bridge, or null if its symbols were not present
  /// (e.g. an older `libtunn` build that only exports dial symbols).
  final TunnSocksLibrary? socks;

  /// Probes for `libtunn` once and binds both [dial] and [socks] from the same
  /// library handle. Returns null if no candidate could be opened or if
  /// neither bridge's symbols resolved.
  static TunnNativeLibrary? tryLoad({
    String? overridePath,
    bool? isIOS,
    DynamicLibrary Function()? processLibrary,
  }) {
    return openTunnDylib<TunnNativeLibrary>(
      (lib, free) {
        final dial = TunnDialLibrary.tryBind(lib, free);
        final socks = TunnSocksLibrary.tryBind(lib, free);
        if (dial == null && socks == null) {
          return null;
        }
        return TunnNativeLibrary(dial: dial, socks: socks);
      },
      overridePath: overridePath,
      isIOS: isIOS,
      processLibrary: processLibrary,
    );
  }
}

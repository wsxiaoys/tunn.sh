import 'dart:developer' as developer;
import 'dart:ffi';
import 'dart:io';

import 'package:ffi/ffi.dart';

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
///    `TUNN_DIAL_LIB` from [environment] (defaults to [Platform.environment]).
/// 2. On iOS (`isIOS ?? Platform.isIOS`): [processLibrary]
///    ([DynamicLibrary.process] by default), because the Go engine is statically
///    linked into `Runner.app`.
/// 3. On Android (`isAndroid ?? Platform.isAndroid`): `libtunn.so`.
/// 4. On other platforms (matching `TunnHardwareLibtunnCallbacks.candidateMacOSDylibPaths`):
///    `@rpath/libtunn.dylib`,
///    `${File(Platform.resolvedExecutable).parent.path}/../Frameworks/libtunn.dylib`, and
///    `${Directory.current.path}/macos/Frameworks/libtunn.dylib`.
///
/// Errors opening a candidate or resolving symbols are caught and logged (via
/// [onLog], or [developer.log] by default) so one bad candidate does not abort
/// the search. Returns null when no candidate binds.
T? openTunnDylib<T>(
  T? Function(DynamicLibrary lib, TunnFreeDart free) bind, {
  String? overridePath,
  bool? isIOS,
  bool? isAndroid,
  DynamicLibrary Function()? processLibrary,
  DynamicLibrary Function(String path)? openLibrary,
  Map<String, String>? environment,
  void Function(String message)? onLog,
}) {
  final ios = isIOS ?? Platform.isIOS;
  final android = isAndroid ?? Platform.isAndroid;
  final open = openLibrary ?? DynamicLibrary.open;
  final env = environment ?? Platform.environment;

  void logFailure(String label, Object error, StackTrace stackTrace) {
    final message = 'libtunn candidate "$label" failed: $error';
    if (onLog != null) {
      onLog(message);
    } else {
      developer.log(
        message,
        name: 'tunn.dylib',
        error: error,
        stackTrace: stackTrace,
      );
    }
  }

  for (final path in _explicitCandidates(overridePath, env)) {
    final result = _tryOpen(path, () => open(path), bind, logFailure);
    if (result != null) {
      return result;
    }
  }

  if (ios) {
    return _tryOpen(
      'DynamicLibrary.process',
      processLibrary ?? DynamicLibrary.process,
      bind,
      logFailure,
    );
  }

  for (final path in _dylibCandidates(isAndroid: android)) {
    final result = _tryOpen(path, () => open(path), bind, logFailure);
    if (result != null) {
      return result;
    }
  }

  return null;
}

T? _tryOpen<T>(
  String label,
  DynamicLibrary Function() open,
  T? Function(DynamicLibrary lib, TunnFreeDart free) bind,
  void Function(String label, Object error, StackTrace stackTrace) onError,
) {
  try {
    final lib = open();
    final free = lib.lookupFunction<TunnFreeNative, TunnFreeDart>(
      'tunn_dial_free',
    );
    return bind(lib, free);
  } catch (error, stackTrace) {
    onError(label, error, stackTrace);
    return null;
  }
}

Iterable<String> _explicitCandidates(
  String? overridePath,
  Map<String, String> environment,
) sync* {
  if (overridePath != null && overridePath.isNotEmpty) {
    yield overridePath;
  }
  final env = environment['TUNN_DIAL_LIB'];
  if (env != null && env.isNotEmpty) {
    yield env;
  }
}

Iterable<String> _dylibCandidates({required bool isAndroid}) sync* {
  if (isAndroid) {
    yield 'libtunn.so';
    return;
  }
  yield '@rpath/libtunn.dylib';
  final executable = File(Platform.resolvedExecutable).parent;
  yield '${executable.path}/../Frameworks/libtunn.dylib';
  yield '${Directory.current.path}/macos/Frameworks/libtunn.dylib';
}

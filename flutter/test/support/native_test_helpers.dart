import 'dart:ffi';
import 'dart:io';

/// Returns a [DynamicLibrary] handle guaranteed not to export `tunn_*` symbols,
/// even if another test in the same process already `dlopen`ed `libtunn.dylib`
/// into the global symbol namespace.
DynamicLibrary libraryWithoutTunnSymbols() {
  if (Platform.isMacOS) {
    return DynamicLibrary.open('/usr/lib/libSystem.B.dylib');
  }
  if (Platform.isLinux) {
    try {
      return DynamicLibrary.open('libc.so.6');
    } catch (_) {
      return DynamicLibrary.executable();
    }
  }
  return DynamicLibrary.executable();
}

/// Locates an existing built `libtunn` shared library on disk (from
/// `TUNN_DIAL_LIB` or the local macOS Frameworks build output), or returns
/// `null` when absent.
String? findBuiltLibtunnDylib() {
  final candidates = <String>[
    if (Platform.environment['TUNN_DIAL_LIB'] case final env?
        when env.isNotEmpty)
      env,
    '${Directory.current.path}/macos/Frameworks/libtunn.dylib',
  ];
  for (final path in candidates) {
    if (File(path).existsSync()) {
      return path;
    }
  }
  return null;
}

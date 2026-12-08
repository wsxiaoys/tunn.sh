import 'dart:ffi';

import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_socks_library.dart';

export 'package:tunn_app/core/native/tunn_dial_library.dart';
export 'package:tunn_app/core/native/tunn_dylib_loader.dart';
export 'package:tunn_app/core/native/tunn_socks_library.dart';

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
    bool? isAndroid,
    DynamicLibrary Function()? processLibrary,
    DynamicLibrary Function(String path)? openLibrary,
    Map<String, String>? environment,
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
      isAndroid: isAndroid,
      processLibrary: processLibrary,
      openLibrary: openLibrary,
      environment: environment,
    );
  }
}

import 'dart:ffi';

import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_socks_backend.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';

export 'package:tunn_app/core/native/tunn_dial_library.dart';
export 'package:tunn_app/core/native/tunn_dylib_loader.dart';
export 'package:tunn_app/core/native/tunn_socks_backend.dart';
export 'package:tunn_app/core/native/tunn_ssh_backend.dart';

/// Unified handle to the embedded `libtunn` Go engine, binding the room/relay
/// bridge ([dial]), the inner-SSH/SFTP bridge ([ssh]), and the SOCKS5 bridge
/// ([socks]) from the same [DynamicLibrary] handle and sharing one
/// `tunn_dial_free` function pointer.
class TunnNativeLibrary {
  const TunnNativeLibrary({this.dial, this.ssh, this.socks});

  /// The room-info / room-watch / pair / ping / netcheck / relay bridge, or
  /// null if its symbols were not present in the loaded library.
  final TunnDialLibrary? dial;

  /// The inner-SSH / PTY / Unix HTTP / PTY request / SFTP / probe bridge, or null
  /// if its symbols were not present in the loaded library.
  final TunnSshLibrary? ssh;

  /// The in-process SOCKS5 bridge, or null if its symbols were not present.
  final TunnSocksLibrary? socks;

  /// Probes for `libtunn` once and binds [dial], [ssh], and [socks] from the
  /// same library handle. Returns null if no candidate could be opened or if
  /// none of the bridges resolved.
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
        final ssh = TunnSshLibrary.tryBind(lib, free);
        final socks = TunnSocksLibrary.tryBind(lib, free);
        if (dial == null && ssh == null && socks == null) {
          return null;
        }
        return TunnNativeLibrary(dial: dial, ssh: ssh, socks: socks);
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

import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';

/// Runs `tunn_relay_reset` on the shared FFI worker isolate pool, so Go mutex
/// acquisition and pooled socket teardown never block the UI thread. Returns
/// null when the engine is absent.
Future<String?> isolateResetRelay() {
  return TunnFfiWorkerPool.instance.run((native) {
    final dial = native?.dial;
    if (dial == null) {
      return null;
    }
    return dial.resetRelay();
  });
}

/// Drops pooled relay connections without blocking the UI thread when backed
/// by the real FFI [TunnDialLibrary]; non-FFI [TunnDialBackend] test doubles
/// run directly without spawning an isolate.
Future<String?> resetRelayOffUiThread(TunnDialBackend backend) async {
  if (backend is TunnDialLibrary) {
    return isolateResetRelay();
  }
  return backend.resetRelay();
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

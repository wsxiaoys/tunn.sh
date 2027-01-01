import 'dart:ffi';

import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';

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

/// Runs `tunn_socks_resume` for [addr] on the shared FFI worker isolate pool
/// (falling back to `tunn_socks_reset` when `tunn_socks_resume` is absent), so
/// loopback listener liveness checks and SSH keepalive probes never block the
/// UI thread.
Future<String> isolateSocksResume(String addr) {
  return TunnFfiWorkerPool.instance.run((native) {
    final socks = native?.socks;
    if (socks == null) {
      return '{"error":"the tunn socks engine is unavailable"}';
    }
    return socks.resume(addr);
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

/// Runs `tunn_ssh_exec` on the shared FFI worker isolate pool when backed by
/// [TunnSshLibrary]; non-FFI test doubles execute directly.
Future<String> sshExecOffUiThread(
  TunnSshBackend backend, {
  required int sessionId,
  required String command,
  required int timeoutMs,
}) async {
  if (backend is TunnSshLibrary) {
    return TunnFfiWorkerPool.instance.run((native) {
      final ssh = native?.ssh;
      if (ssh == null) {
        return '{"error":"the tunn ssh engine is unavailable","code":"internal_error"}';
      }
      return ssh.exec(sessionId, command, timeoutMs);
    });
  }
  return backend.exec(sessionId, command, timeoutMs);
}

/// Runs `tunn_ssh_ctrl_open` on the shared FFI worker isolate pool when backed
/// by [TunnSshLibrary]; non-FFI test doubles execute directly.
Future<String> sshCtrlOpenOffUiThread(
  TunnSshBackend backend, {
  required int sessionId,
  required int dartPort,
  required Pointer<Void> dartApi,
}) async {
  if (backend is TunnSshLibrary) {
    return TunnFfiWorkerPool.instance.run((native) {
      final ssh = native?.ssh;
      if (ssh == null) {
        return '{"error":"the tunn ssh engine is unavailable","code":"internal_error"}';
      }
      return ssh.ctrlOpen(
        sessionId: sessionId,
        dartPort: dartPort,
        dartApi: NativeApi.initializeApiDLData,
      );
    });
  }
  return backend.ctrlOpen(
    sessionId: sessionId,
    dartPort: dartPort,
    dartApi: dartApi,
  );
}

/// Runs `tunn_ssh_sftp_open` on the shared FFI worker isolate pool when backed
/// by [TunnSshLibrary]; non-FFI test doubles execute directly.
Future<String> sshSftpOpenOffUiThread(
  TunnSshBackend backend,
  int sessionId,
) async {
  if (backend is TunnSshLibrary) {
    return TunnFfiWorkerPool.instance.run((native) {
      final ssh = native?.ssh;
      if (ssh == null) {
        return '{"error":"the tunn ssh engine is unavailable","code":"internal_error"}';
      }
      return ssh.sftpOpen(sessionId);
    });
  }
  return backend.sftpOpen(sessionId);
}

/// Runs `tunn_ssh_sftp_op` on the shared FFI worker isolate pool when backed by
/// [TunnSshLibrary]; non-FFI test doubles execute directly.
Future<String> sshSftpOpOffUiThread(
  TunnSshBackend backend, {
  required int sftpId,
  required String opJson,
}) async {
  if (backend is TunnSshLibrary) {
    return TunnFfiWorkerPool.instance.run((native) {
      final ssh = native?.ssh;
      if (ssh == null) {
        return '{"error":"the tunn ssh engine is unavailable","code":"internal_error"}';
      }
      return ssh.sftpOp(sftpId, opJson);
    });
  }
  return backend.sftpOp(sftpId, opJson);
}

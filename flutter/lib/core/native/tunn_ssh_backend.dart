import 'dart:ffi';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_ffi_bindings.g.dart';

/// The inner-SSH, PTY, exec, `tunn.ctrl:0`, probe, and SFTP calls exposed by
/// the embedded Go `libtunn` engine (`tunn_ssh_*`). Abstracted behind an
/// interface so host `flutter test` can inject fakes without a compiled dylib.
abstract interface class TunnSshBackend {
  /// Starts a non-blocking inner-SSH (`mode: "terminal" | "sftp"`) or dial-only
  /// (`mode: "probe"`) session. Returns `{"id": N}` immediately on valid input
  /// or `{"error":"...","code":"..."}` on synchronous validation failure.
  String connect({
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Enqueues PTY stdin bytes for terminal session [sessionId] without blocking.
  /// Returns `0` on success, `-1` if unknown/closed, or `-2` if the bounded
  /// write buffer is full.
  int write(int sessionId, Uint8List data);

  /// Schedules a coalesced non-blocking `WindowChange` on terminal session
  /// [sessionId]. Returns `0` on success or `-1` if unknown/closed.
  int resize(
    int sessionId,
    int cols,
    int rows,
    int pixelWidth,
    int pixelHeight,
  );

  /// Triggers an immediate liveness probe of session [sessionId], or every live
  /// session when [sessionId] is `0`. Strictly non-blocking.
  void probe(int sessionId);

  /// Unregisters session [sessionId], cancels in-flight connect/transfers/ctrl/
  /// SFTP handles, and tears down asynchronously. Idempotent and non-blocking.
  void close(int sessionId);

  /// Executes [command] on live SSH session [sessionId] with [timeoutMs].
  /// BLOCKING — callers must offload real FFI calls via `TunnFfiWorkerPool`.
  String exec(int sessionId, String command, int timeoutMs);

  /// Opens a `direct-tcpip` channel to `tunn.ctrl:0` on [sessionId] streaming
  /// raw bytes (`Uint8List`) and `{"event":"closed"}` to [dartPort].
  /// BLOCKING — callers must offload real FFI calls via `TunnFfiWorkerPool`.
  String ctrlOpen({
    required int sessionId,
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Writes outbound bytes to `tunn.ctrl:0` channel [ctrlId] without blocking.
  /// Returns `0` on success, `-1` if unknown/closed, or `-2` if buffer full.
  int ctrlWrite(int ctrlId, Uint8List data);

  /// Closes `tunn.ctrl:0` channel [ctrlId] without blocking. Idempotent.
  void ctrlClose(int ctrlId);

  /// Opens an independent `*sftp.Client` handle on live SSH session [sessionId].
  /// Returns `{"sftp_id": K}` or `{"error":"...","code":"..."}`.
  /// BLOCKING — callers must offload real FFI calls via `TunnFfiWorkerPool`.
  String sftpOpen(int sessionId);

  /// Closes SFTP handle [sftpId] and cancels its in-flight transfers without
  /// affecting the parent SSH session or sibling SFTP handles. Non-blocking.
  void sftpClose(int sftpId);

  /// Runs one synchronous SFTP metadata or small-file op (`list`, `stat`,
  /// `resolve`, `read`, `mkdir`, `rename`, `delete`) on [sftpId].
  /// BLOCKING — callers must offload real FFI calls via `TunnFfiWorkerPool`.
  String sftpOp(int sftpId, String opJson);

  /// Starts a non-blocking disk-streaming SFTP transfer (`download_to_file` or
  /// `upload_from_file`) pushing `progress` / `done` / `error` JSON events to
  /// [progressPort]. Returns `{"transfer_id": M}` immediately or an error
  /// envelope on validation failure.
  String sftpTransfer({
    required int sftpId,
    required String requestJson,
    required int progressPort,
    required Pointer<Void> dartApi,
  });

  /// Cancels an in-flight SFTP transfer [transferId]. Idempotent, non-blocking.
  void sftpCancel(int transferId);
}

const String _emptySshReplyError =
    '{"error":"the tunn ssh engine returned nothing","code":"internal_error"}';

/// Concrete [TunnSshBackend] bound to `cmd/libtunn`'s `tunn_ssh_*` C exports.
class TunnSshLibrary implements TunnSshBackend {
  TunnSshLibrary._(
    this._connect,
    this._write,
    this._resize,
    this._probe,
    this._close,
    this._exec,
    this._ctrlOpen,
    this._ctrlWrite,
    this._ctrlClose,
    this._sftpOpen,
    this._sftpClose,
    this._sftpOp,
    this._sftpTransfer,
    this._sftpCancel,
    this._free,
  );

  final TunnSshConnectDart _connect;
  final TunnSshWriteDart _write;
  final TunnSshResizeDart _resize;
  final TunnSshProbeDart _probe;
  final TunnSshCloseDart _close;
  final TunnSshExecDart _exec;
  final TunnSshCtrlOpenDart _ctrlOpen;
  final TunnSshCtrlWriteDart _ctrlWrite;
  final TunnSshCtrlCloseDart _ctrlClose;
  final TunnSshSftpOpenDart _sftpOpen;
  final TunnSshSftpCloseDart _sftpClose;
  final TunnSshSftpOpDart _sftpOp;
  final TunnSshSftpTransferDart _sftpTransfer;
  final TunnSshSftpCancelDart _sftpCancel;
  final TunnFreeDart _free;

  /// Binds every `tunn_ssh_*` symbol from an already-opened [lib] using the
  /// shared [free] (`tunn_dial_free`) function pointer. Returns null when any
  /// required symbol is missing.
  static TunnSshLibrary? tryBind(DynamicLibrary lib, TunnFreeDart free) {
    try {
      final bindings = TunnFfiBindings(lib);
      return TunnSshLibrary._(
        bindings.lookupTunnSshConnect(),
        bindings.lookupTunnSshWrite(),
        bindings.lookupTunnSshResize(),
        bindings.lookupTunnSshProbe(),
        bindings.lookupTunnSshClose(),
        bindings.lookupTunnSshExec(),
        bindings.lookupTunnSshCtrlOpen(),
        bindings.lookupTunnSshCtrlWrite(),
        bindings.lookupTunnSshCtrlClose(),
        bindings.lookupTunnSshSftpOpen(),
        bindings.lookupTunnSshSftpClose(),
        bindings.lookupTunnSshSftpOp(),
        bindings.lookupTunnSshSftpTransfer(),
        bindings.lookupTunnSshSftpCancel(),
        free,
      );
    } catch (_) {
      return null;
    }
  }

  static TunnSshLibrary? tryLoad({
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
  String connect({
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final reqC = requestJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _connect(reqC, dartPort, dartApi),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

  @override
  int write(int sessionId, Uint8List data) => _writeBytes(_write, sessionId, data);

  @override
  int resize(
    int sessionId,
    int cols,
    int rows,
    int pixelWidth,
    int pixelHeight,
  ) => _resize(sessionId, cols, rows, pixelWidth, pixelHeight);

  @override
  void probe(int sessionId) => _probe(sessionId);

  @override
  void close(int sessionId) => _close(sessionId);

  @override
  String exec(int sessionId, String command, int timeoutMs) {
    return using((Arena arena) {
      final cmdC = command.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _exec(sessionId, cmdC, timeoutMs),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

  @override
  String ctrlOpen({
    required int sessionId,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    return consumeNativeUtf8(
      _ctrlOpen(sessionId, dartPort, dartApi),
      _free,
      emptyError: _emptySshReplyError,
    );
  }

  @override
  int ctrlWrite(int ctrlId, Uint8List data) =>
      _writeBytes(_ctrlWrite, ctrlId, data);

  @override
  void ctrlClose(int ctrlId) => _ctrlClose(ctrlId);

  @override
  String sftpOpen(int sessionId) {
    return consumeNativeUtf8(
      _sftpOpen(sessionId),
      _free,
      emptyError: _emptySshReplyError,
    );
  }

  @override
  void sftpClose(int sftpId) => _sftpClose(sftpId);

  @override
  String sftpOp(int sftpId, String opJson) {
    return using((Arena arena) {
      final opC = opJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _sftpOp(sftpId, opC),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

  @override
  String sftpTransfer({
    required int sftpId,
    required String requestJson,
    required int progressPort,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final reqC = requestJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _sftpTransfer(sftpId, reqC, progressPort, dartApi),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

  @override
  void sftpCancel(int transferId) => _sftpCancel(transferId);

  int _writeBytes(
    int Function(int, Pointer<Uint8>, int) fn,
    int id,
    Uint8List data,
  ) {
    Pointer<Uint8> buf = nullptr;
    try {
      if (data.isNotEmpty) {
        buf = malloc.allocate<Uint8>(data.length);
        buf.asTypedList(data.length).setAll(0, data);
      }
      return fn(id, buf, data.length);
    } finally {
      if (buf != nullptr) {
        malloc.free(buf);
      }
    }
  }
}

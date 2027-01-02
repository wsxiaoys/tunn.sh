import 'dart:ffi';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:tunn_app/core/native/tunn_dylib_loader.dart';
import 'package:tunn_app/core/native/tunn_ffi_bindings.g.dart';

/// The inner-SSH, PTY, Unix-socket HTTP, per-PTY request, probe, and SFTP calls
/// exposed by the embedded Go `libtunn` engine (`tunn_ssh_*`). Abstracted
/// behind an interface so host `flutter test` can inject fakes without a
/// compiled dylib.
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

  /// Unregisters and asynchronously closes session [sessionId]. Strictly
  /// non-blocking and idempotent.
  void close(int sessionId);

  /// Executes a non-blocking HTTP request over the live SSH session's
  /// `direct-streamlocal@openssh.com` Keep-Alive pool (defaulting to
  /// `daemon.sock`). Returns `{"ok":true}` immediately on launch or
  /// `{"error":"...","code":"..."}` on synchronous validation failure, and
  /// posts exactly one completion JSON envelope to [dartPort] via
  /// `Dart_PostCObject`.
  String unixHttp({
    required int sessionId,
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Dispatches a non-blocking RFC 4254 SSH session channel request
  /// (`select@tunn.sh`, `focus@tunn.sh`, `blur@tunn.sh`, `release-size@tunn.sh`)
  /// on live terminal PTY session [sessionId]. Returns `{"ok":true}`
  /// immediately on launch or `{"error":"...","code":"..."}` on synchronous
  /// validation failure, and posts one completion JSON envelope to [dartPort]
  /// via `Dart_PostCObject`.
  String ptyRequest({
    required int sessionId,
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  });

  /// Opens a fresh independent SFTP subsystem handle on live SSH session
  /// [sessionId]. Blocking during subsystem open; callers should invoke off the
  /// UI thread. Returns `{"sftp_id": K}` or `{"error":"...","code":"..."}`.
  String sftpOpen(int sessionId);

  /// Unregisters and asynchronously closes SFTP handle [sftpId]. Strictly
  /// non-blocking and idempotent.
  void sftpClose(int sftpId);

  /// Runs one metadata or small-file SFTP operation (`opJson`) on [sftpId].
  /// Blocking; callers should invoke off the UI thread.
  String sftpOp(int sftpId, String opJson);

  /// Launches a streaming SFTP file download or upload on [sftpId], posting
  /// JSON `progress`, `done`, and `error` events to [progressPort]. Non-blocking;
  /// returns `{"transfer_id": T}` or `{"error":"...","code":"..."}`.
  String sftpTransfer({
    required int sftpId,
    required String requestJson,
    required int progressPort,
    required Pointer<Void> dartApi,
  });

  /// Cancels an active SFTP transfer [transferId]. Non-blocking and idempotent.
  void sftpCancel(int transferId);
}

const String _emptySshReplyError =
    '{"error":"empty reply from tunn ssh engine","code":"internal_error"}';

/// FFI bindings to the `tunn_ssh_*` inner-SSH exports in `libtunn`.
class TunnSshLibrary implements TunnSshBackend {
  TunnSshLibrary._(
    this._connect,
    this._write,
    this._resize,
    this._probe,
    this._close,
    this._unixHttp,
    this._ptyRequest,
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
  final TunnSshUnixHttpDart _unixHttp;
  final TunnSshPtyRequestDart _ptyRequest;
  final TunnSshSftpOpenDart _sftpOpen;
  final TunnSshSftpCloseDart _sftpClose;
  final TunnSshSftpOpDart _sftpOp;
  final TunnSshSftpTransferDart _sftpTransfer;
  final TunnSshSftpCancelDart _sftpCancel;
  final TunnDialFreeDart _free;

  /// Binds every `tunn_ssh_*` symbol from an already-opened [DynamicLibrary]
  /// sharing [free], or returns null if any symbol is missing.
  static TunnSshLibrary? tryBind(DynamicLibrary lib, TunnDialFreeDart free) {
    try {
      final bindings = TunnFfiBindings(lib);
      return TunnSshLibrary._(
        bindings.lookupTunnSshConnect(),
        bindings.lookupTunnSshWrite(),
        bindings.lookupTunnSshResize(),
        bindings.lookupTunnSshProbe(),
        bindings.lookupTunnSshClose(),
        bindings.lookupTunnSshUnixHttp(),
        bindings.lookupTunnSshPtyRequest(),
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
  int write(int sessionId, Uint8List data) =>
      _writeBytes(_write, sessionId, data);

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
  String unixHttp({
    required int sessionId,
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final reqC = requestJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _unixHttp(sessionId, reqC, dartPort, dartApi),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

  @override
  String ptyRequest({
    required int sessionId,
    required String requestJson,
    required int dartPort,
    required Pointer<Void> dartApi,
  }) {
    return using((Arena arena) {
      final reqC = requestJson.toNativeUtf8(allocator: arena);
      return consumeNativeUtf8(
        _ptyRequest(sessionId, reqC, dartPort, dartApi),
        _free,
        emptyError: _emptySshReplyError,
      );
    });
  }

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

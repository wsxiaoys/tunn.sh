import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:io';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_ffi_isolate_ops.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

/// [SftpRepository] backed by `cmd/libtunn`'s Go `pkg/sftp` subsystem.
class NativeSshSftpRepository implements SftpRepository {
  NativeSshSftpRepository(
    this._backend, {
    this.resolveRelayHost,
    Pointer<Void>? dartApi,
    @visibleForTesting ReceivePort Function()? createReceivePort,
    @visibleForTesting Duration? connectTimeoutSafetyBuffer,
    @visibleForTesting Directory Function()? tempDirectoryProvider,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new,
       _connectTimeoutSafetyBuffer =
           connectTimeoutSafetyBuffer ?? const Duration(seconds: 2),
       _tempDirectoryProvider =
           tempDirectoryProvider ?? (() => Directory.systemTemp);

  final TunnSshBackend? _backend;
  final RelayHostResolver? resolveRelayHost;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;
  final Duration _connectTimeoutSafetyBuffer;
  final Directory Function() _tempDirectoryProvider;

  @override
  Future<SftpSession> connect(RoomTarget host) async {
    final backend = _backend;
    if (backend == null) {
      throw AppFailure(
        'Could not open files on ${host.host}:${host.port}.',
        'The embedded tunn SSH engine is unavailable.',
      );
    }

    final req = buildSshConnectRequest(
      host,
      mode: 'sftp',
      resolveRelayHost: resolveRelayHost,
    );
    if (req.keySpec.trim().isEmpty) {
      throw AppFailure(
        'Could not open files on ${host.host}:${host.port}.',
        'No tunn.sh identity key is available to dial with.',
      );
    }

    final receivePort = _createReceivePort();
    int? sessionId;
    final readyCompleter = Completer<int>();
    StreamSubscription<dynamic>? portSub;

    portSub = receivePort.listen((message) {
      if (message is! String) return;
      final event = parseTunnSshEvent(message);
      switch (event) {
        case TunnSshReadyEvent(:final sftpId):
          if (!readyCompleter.isCompleted) {
            if (sftpId != null && sftpId > 0) {
              readyCompleter.complete(sftpId);
            } else {
              readyCompleter.completeError(
                const AppFailure('SFTP session ready event omitted sftp_id.'),
              );
            }
          }
        case TunnSshClosedEvent(:final error, :final code):
          if (!readyCompleter.isCompleted) {
            readyCompleter.completeError(
              TunnSshException(
                code: code ?? 'transport_closed',
                message: error ?? 'SFTP session closed before becoming ready.',
              ),
            );
          }
          final sub = portSub;
          portSub = null;
          if (sub != null) {
            unawaited(sub.cancel());
          }
          receivePort.close();
        default:
          break;
      }
    });

    try {
      final reply = backend.connect(
        requestJson: req.toJsonString(),
        dartPort: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
      sessionId = parseTunnSshConnect(reply);

      final dartTimeout =
          Duration(seconds: host.connectionTimeoutSeconds) +
          _connectTimeoutSafetyBuffer;
      final sftpId = await readyCompleter.future.timeout(
        dartTimeout,
        onTimeout: () {
          throw const TunnSshException(
            code: 'timeout',
            message: 'Timed out waiting for SFTP session to become ready.',
          );
        },
      );

      return NativeSshSftpSession(
        backend: backend,
        sftpId: sftpId,
        ownedSessionId: sessionId,
        sessionPort: receivePort,
        sessionPortSub: portSub,
        dartApi: _dartApi,
        createReceivePort: _createReceivePort,
        tempDirectoryProvider: _tempDirectoryProvider,
      );
    } catch (error) {
      if (sessionId != null) {
        try {
          backend.close(sessionId);
        } catch (_) {}
      }
      final sub = portSub;
      portSub = null;
      if (sub != null) {
        unawaited(sub.cancel());
      }
      receivePort.close();
      throw AppFailure(
        'Could not open files on ${host.host}:${host.port}.',
        describeSshConnectionError(error),
      );
    }
  }

  /// Opens an independent `*sftp.Client` handle on an existing live SSH
  /// session [sessionId] without taking ownership of [sessionId] (closing the
  /// returned session calls `tunn_ssh_sftp_close` only).
  Future<SftpSession> openShared(int sessionId) async {
    final backend = _backend;
    if (backend == null) {
      throw const AppFailure(
        'Could not open shared files session.',
        'The embedded tunn SSH engine is unavailable.',
      );
    }
    final reply = await sshSftpOpenOffUiThread(backend, sessionId);
    final sftpId = parseTunnSshSftpOpen(reply);
    return NativeSshSftpSession(
      backend: backend,
      sftpId: sftpId,
      dartApi: _dartApi,
      createReceivePort: _createReceivePort,
      tempDirectoryProvider: _tempDirectoryProvider,
    );
  }
}

/// [SftpSession] backed by one independent `sftpId` handle in `cmd/libtunn`.
class NativeSshSftpSession implements LocalFileUploadSftpSession {
  NativeSshSftpSession({
    required this._backend,
    required this._sftpId,
    this._ownedSessionId,
    this._sessionPort,
    this._sessionPortSub,
    Pointer<Void>? dartApi,
    ReceivePort Function()? createReceivePort,
    Directory Function()? tempDirectoryProvider,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new,
       _tempDirectoryProvider =
           tempDirectoryProvider ?? (() => Directory.systemTemp);

  final TunnSshBackend _backend;
  final int _sftpId;
  final int? _ownedSessionId;
  final ReceivePort? _sessionPort;
  StreamSubscription<dynamic>? _sessionPortSub;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;
  final Directory Function() _tempDirectoryProvider;

  final Set<int> _activeTransfers = <int>{};
  bool _closed = false;

  static int _tempFileSeq = 0;

  @override
  Future<List<SftpEntry>> list(String path) async {
    final reply = await _runOp({'op': 'list', 'path': path});
    final rawEntries = reply['entries'];
    if (rawEntries is! List) {
      throw const AppFailure('SFTP list returned malformed entries.');
    }
    return [
      for (final item in rawEntries)
        if (item is Map) parseSftpEntry(item),
    ];
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    try {
      final reply = await _runOp({'op': 'stat', 'path': path});
      final raw = reply['entry'];
      if (raw is! Map) {
        return null;
      }
      return parseSftpEntry(raw);
    } on TunnSshException catch (error) {
      if (error.code == 'no_such_file' ||
          error.code == 'permission_denied' ||
          error.code == 'sftp_failure') {
        return null;
      }
      rethrow;
    }
  }

  @override
  Future<String> resolve(String path) async {
    final reply = await _runOp({'op': 'resolve', 'path': path});
    final resolved = reply['path'];
    if (resolved is! String) {
      throw const AppFailure('SFTP resolve returned malformed path.');
    }
    return resolved;
  }

  @override
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    try {
      final reply = await _runOp(<String, Object?>{
        'op': 'read',
        'path': path,
        'max_bytes': ?maxBytes,
      });
      final b64 = reply['data_b64'];
      if (b64 is! String) {
        throw const AppFailure('SFTP read returned malformed payload.');
      }
      final bytes = base64Decode(b64);
      onProgress?.call(bytes.length, bytes.length);
      return bytes;
    } on TunnSshException catch (error) {
      if (error.code == 'too_large') {
        throw SftpFileTooLargeException(
          bytesRead: error.bytesRead ?? 0,
          maxBytes: error.maxBytes ?? maxBytes ?? 0,
        );
      }
      rethrow;
    }
  }

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    bool Function()? isCancelled,
  }) async {
    if (isCancelled?.call() == true) {
      throw const SftpDownloadCancelledException();
    }
    return _runTransfer(
      request: <String, Object?>{
        'op': 'download_to_file',
        'remote_path': path,
        'local_path': localPath,
        'max_bytes': ?maxBytes,
      },
      maxBytes: maxBytes,
      onProgress: onProgress,
      isCancelled: isCancelled,
    );
  }

  @override
  Future<void> writeFile(
    String path,
    String localPath,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    await _runTransfer(
      request: <String, Object?>{
        'op': 'upload_from_file',
        'remote_path': path,
        'local_path': localPath,
      },
      onProgress: onProgress == null
          ? null
          : (bytes, _) => onProgress(bytes),
    );
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    final tempDir = _tempDirectoryProvider();
    final seq = ++_tempFileSeq;
    final tempFile = File(
      '${tempDir.path}${Platform.pathSeparator}tunn_sftp_upload_${pid}_$seq.tmp',
    );
    IOSink? sink;
    try {
      sink = tempFile.openWrite();
      await for (final chunk in data) {
        if (_closed) {
          throw const TunnSshException(
            code: 'session_closed',
            message: 'SFTP session closed during upload.',
          );
        }
        sink.add(chunk);
      }
      await sink.flush();
      await sink.close();
      sink = null;
      await writeFile(path, tempFile.path, length, onProgress: onProgress);
    } finally {
      if (sink != null) {
        try {
          await sink.close();
        } catch (_) {}
      }
      try {
        if (tempFile.existsSync()) {
          tempFile.deleteSync();
        }
      } catch (_) {}
    }
  }

  @override
  Future<void> makeDirectory(String path) async {
    await _runOp({'op': 'mkdir', 'path': path});
  }

  @override
  Future<void> rename(String from, String to) async {
    await _runOp({'op': 'rename', 'from': from, 'to': to});
  }

  @override
  Future<void> delete(SftpEntry entry) async {
    await _runOp({
      'op': 'delete',
      'path': entry.path,
      'is_dir': entry.isDirectory,
    });
  }

  @override
  Future<void> close() async {
    if (_closed) return;
    _closed = true;
    for (final transferId in _activeTransfers.toList(growable: false)) {
      try {
        _backend.sftpCancel(transferId);
      } catch (_) {}
    }
    _activeTransfers.clear();
    _backend.sftpClose(_sftpId);
    final owned = _ownedSessionId;
    if (owned != null) {
      final sub = _sessionPortSub;
      _sessionPortSub = null;
      if (sub != null) {
        unawaited(sub.cancel());
      }
      _sessionPort?.close();
      _backend.close(owned);
    }
  }

  Future<Map<String, Object?>> _runOp(Map<String, Object?> op) async {
    if (_closed) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'SFTP session is closed.',
      );
    }
    final raw = await sshSftpOpOffUiThread(
      _backend,
      sftpId: _sftpId,
      opJson: jsonEncode(op),
    );
    return parseTunnSshSftpOp(raw);
  }

  Future<int> _runTransfer({
    required Map<String, Object?> request,
    int? maxBytes,
    void Function(int bytes, int? total)? onProgress,
    bool Function()? isCancelled,
  }) async {
    if (_closed) {
      throw const TunnSshException(
        code: 'session_closed',
        message: 'SFTP session is closed.',
      );
    }
    final progressPort = _createReceivePort();
    final completer = Completer<int>();
    int? transferId;
    var cancelSent = false;
    Timer? cancelPollTimer;
    StreamSubscription<dynamic>? sub;

    void maybeCancel() {
      if (cancelSent || transferId == null) return;
      if (isCancelled?.call() == true) {
        cancelSent = true;
        _backend.sftpCancel(transferId);
      }
    }

    sub = progressPort.listen((message) {
      if (message is! String || completer.isCompleted) return;
      final event = parseTunnSshSftpTransferEvent(message);
      switch (event) {
        case TunnSshSftpTransferProgressEvent(:final bytes, :final total):
          maybeCancel();
          onProgress?.call(bytes, total);
        case TunnSshSftpTransferDoneEvent(:final bytes):
          completer.complete(bytes);
        case TunnSshSftpTransferErrorEvent(
          :final code,
          :final error,
          :final bytesRead,
          maxBytes: final eventMaxBytes,
        ):
          if (code == 'cancelled') {
            completer.completeError(const SftpDownloadCancelledException());
          } else if (code == 'too_large') {
            completer.completeError(
              SftpFileTooLargeException(
                bytesRead: bytesRead ?? 0,
                maxBytes: eventMaxBytes ?? maxBytes ?? 0,
              ),
            );
          } else {
            completer.completeError(
              TunnSshException(
                code: code,
                message: error,
                bytesRead: bytesRead,
                maxBytes: eventMaxBytes,
              ),
            );
          }
        case null:
          break;
      }
    });

    try {
      final reply = _backend.sftpTransfer(
        sftpId: _sftpId,
        requestJson: jsonEncode(request),
        progressPort: progressPort.sendPort.nativePort,
        dartApi: _dartApi,
      );
      transferId = parseTunnSshSftpTransferStart(reply);
      _activeTransfers.add(transferId);

      if (isCancelled != null) {
        maybeCancel();
        if (!cancelSent) {
          cancelPollTimer = Timer.periodic(
            const Duration(milliseconds: 50),
            (_) => maybeCancel(),
          );
        }
      }

      return await completer.future;
    } finally {
      cancelPollTimer?.cancel();
      if (transferId != null) {
        _activeTransfers.remove(transferId);
      }
      await sub.cancel();
      progressPort.close();
    }
  }

  /// Parses one Go `sshSftpEntry` JSON map into a domain [SftpEntry].
  static SftpEntry parseSftpEntry(Map<Object?, Object?> raw) {
    final name = raw['name'] is String ? raw['name']! as String : '';
    final path = raw['path'] is String ? raw['path']! as String : '';
    final kind = switch (raw['kind']) {
      'directory' => SftpEntryKind.directory,
      'file' => SftpEntryKind.file,
      'symlink' => SftpEntryKind.symlink,
      _ => SftpEntryKind.other,
    };
    final rawSize = raw['size'];
    final rawMod = raw['modified_ms'];
    final rawPerm = raw['permissions'];
    return SftpEntry(
      name: name,
      path: path,
      kind: kind,
      size: rawSize is int ? rawSize : null,
      modifiedAt: rawMod is int
          ? DateTime.fromMillisecondsSinceEpoch(rawMod)
          : null,
      permissions: rawPerm is int ? rawPerm & 0xFFF : null,
    );
  }
}

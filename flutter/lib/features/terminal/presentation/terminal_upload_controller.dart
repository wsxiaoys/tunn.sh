import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart'
    show SftpUploadFile;
import 'package:tunn_app/features/sftp/domain/upload_path.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

enum TerminalUploadPhase {
  confirming,
  connecting,
  uploading,
  success,
  failed,
  cancelled,
}

/// Progress and result for one file within an upload batch.
class TerminalUploadItem {
  TerminalUploadItem(this.file);

  final SftpUploadFile file;
  String? remotePath;
  int bytesSent = 0;
  bool done = false;

  double? get fraction {
    if (file.size <= 0) {
      return done ? 1 : null;
    }
    return (bytesSent / file.size).clamp(0.0, 1.0);
  }
}

/// Uploads one batch of picked phone files to a host over SFTP.
///
/// Prefers opening an SFTP channel on an active terminal's SSH connection via
/// [openSftp] when provided, falling back to opening a dedicated SFTP session
/// via [repository] if the terminal session is disconnected or does not
/// support SFTP. Always closes the SFTP channel when the batch ends, creates
/// the remote upload directory, and resolves filename collisions before
/// writing each file.
class TerminalUploadController extends ChangeNotifier {
  TerminalUploadController({
    required this.host,
    required this._repository,
    this._openSftp,
    DateTime Function()? now,
  }) : _now = now ?? DateTime.now;

  final RoomTarget host;
  final SftpRepository _repository;
  final Future<SftpSession> Function()? _openSftp;
  final DateTime Function() _now;

  TerminalUploadPhase _phase = TerminalUploadPhase.confirming;
  List<TerminalUploadItem> _items = const [];
  String? _destination;
  String? _home;
  String? _error;
  SftpSession? _session;
  bool _cancelRequested = false;
  bool _disposed = false;

  TerminalUploadPhase get phase => _phase;
  List<TerminalUploadItem> get items => List.unmodifiable(_items);
  String? get destination => _destination;
  String? get error => _error;

  /// Remote paths of the files that finished uploading.
  List<String> get uploadedPaths => [
    for (final item in _items)
      if (item.done && item.remotePath != null) item.remotePath!,
  ];

  /// The uploaded paths, individually shell-quoted and space-separated,
  /// ready to insert into a terminal command line.
  String get quotedPathsForInsertion {
    if (isWindowsPlatform(host.platform)) {
      return uploadedPaths.map(windowsShellQuotePath).join(' ');
    }
    final home = _home;
    return uploadedPaths
        .map((path) {
          final display = home != null ? tildePath(path, home) : path;
          return posixShellQuotePath(display);
        })
        .join(' ');
  }

  void prepare(List<SftpUploadFile> files) {
    _items = [for (final file in files) TerminalUploadItem(file)];
    _phase = TerminalUploadPhase.confirming;
    _error = null;
    _notify();
  }

  /// Requests cancellation of an in-flight batch. The phase flips to
  /// [TerminalUploadPhase.cancelled] and listeners are notified before
  /// anything is awaited, so the sheet responds at once; the session is then
  /// closed so the active transfer aborts promptly instead of draining.
  Future<void> cancel() async {
    if (_phase != TerminalUploadPhase.uploading &&
        _phase != TerminalUploadPhase.connecting) {
      return;
    }
    _cancelRequested = true;
    _phase = TerminalUploadPhase.cancelled;
    _notify();
    final session = _session;
    _session = null;
    if (session != null) {
      try {
        await session.close();
      } catch (_) {
        // The session may already be broken; cancellation still applies.
      }
    }
  }

  Future<void> uploadAll() async {
    if (_phase == TerminalUploadPhase.uploading ||
        _phase == TerminalUploadPhase.connecting ||
        _items.isEmpty) {
      return;
    }
    _cancelRequested = false;
    _error = null;
    _phase = TerminalUploadPhase.connecting;
    _notify();
    SftpSession? session;
    try {
      final openSftp = _openSftp;
      if (openSftp != null) {
        try {
          session = await openSftp();
          _session = session;
        } catch (_) {
          if (_cancelRequested) {
            _phase = TerminalUploadPhase.cancelled;
            _notify();
            return;
          }
        }
      }
      if (_cancelRequested) {
        _phase = TerminalUploadPhase.cancelled;
        _notify();
        return;
      }
      if (session == null) {
        session = await _repository.connect(host);
        _session = session;
        if (_cancelRequested) {
          _phase = TerminalUploadPhase.cancelled;
          _notify();
          return;
        }
      }
      final home = await session.resolve('.');
      _home = home;
      final directory = resolveUploadDirectory(
        home: home,
        now: _now(),
        custom: host.uploadDirectory,
        isWindows: isWindowsPlatform(host.platform),
      );
      _destination = directory;
      await _ensureDirectory(session, directory);
      final existing = <String>{
        for (final entry in await session.list(directory)) entry.name,
      };
      if (_cancelRequested) {
        // Cancel already flipped the phase; never step back to uploading.
        _phase = TerminalUploadPhase.cancelled;
        _notify();
        return;
      }
      _phase = TerminalUploadPhase.uploading;
      _notify();

      for (final item in _items) {
        if (_cancelRequested) {
          break;
        }
        final name = resolveUploadCollision(
          sanitizeUploadFileName(item.file.name),
          existing,
          _now(),
        );
        existing.add(name);
        final remotePath = joinPath(directory, name);
        final localPath = item.file.localPath;
        if (localPath != null && session is LocalFileUploadSftpSession) {
          await session.writeFile(
            remotePath,
            localPath,
            item.file.size,
            onProgress: (bytesSent) {
              item.bytesSent = bytesSent;
              _notify();
            },
          );
        } else {
          await session.write(
            remotePath,
            item.file.openRead(),
            item.file.size,
            onProgress: (bytesSent) {
              item.bytesSent = bytesSent;
              _notify();
            },
          );
        }
        item.remotePath = remotePath;
        item.done = true;
        _notify();
      }

      if (_cancelRequested) {
        _phase = TerminalUploadPhase.cancelled;
      } else {
        _phase = TerminalUploadPhase.success;
      }
      _notify();
    } catch (error) {
      if (_cancelRequested) {
        _phase = TerminalUploadPhase.cancelled;
      } else {
        _phase = TerminalUploadPhase.failed;
        _error = error.toString();
      }
      _notify();
    } finally {
      final open = _session;
      _session = null;
      if (open != null) {
        try {
          await open.close();
        } catch (_) {
          // Closing a torn-down session is best-effort.
        }
      }
    }
  }

  /// Creates the target directory (and its parents) if missing. Individual
  /// mkdir failures are tolerated — components usually already exist — and
  /// the directory is verified afterwards by listing it.
  Future<void> _ensureDirectory(SftpSession session, String directory) async {
    final segments = directory.split('/').where((s) => s.isNotEmpty).toList();
    var path = '';
    for (final segment in segments) {
      path = '$path/$segment';
      if (isRootPath(path)) {
        continue;
      }
      try {
        await session.makeDirectory(path);
      } catch (_) {
        // Most likely "already exists"; a real failure surfaces below.
      }
    }
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    _cancelRequested = true;
    final open = _session;
    _session = null;
    if (open != null) {
      unawaited(open.close().catchError((_) {}));
    }
    super.dispose();
  }
}

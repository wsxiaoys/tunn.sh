import 'dart:async';
import 'dart:io';
import 'dart:typed_data';

import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

SftpEntry entry(SftpEntryKind kind) =>
    SftpEntry(name: 'x', path: '/x', kind: kind);

class NoNetworkSftpRepository implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) {
    throw StateError('This test does not open SFTP connections.');
  }
}

class FakeSftpRepository implements SftpRepository {
  FakeSftpRepository(SftpSession this.session) : _onConnect = null;

  FakeSftpRepository.callback(
    FutureOr<SftpSession> Function(RoomTarget host) onConnect,
  ) : session = null,
      _onConnect = onConnect;

  FakeSftpRepository.pending([Future<SftpSession>? future])
    : session = null,
      _onConnect = ((_) => future ?? Completer<SftpSession>().future);

  final SftpSession? session;
  final FutureOr<SftpSession> Function(RoomTarget host)? _onConnect;
  int connectCalls = 0;

  @override
  Future<SftpSession> connect(RoomTarget host) async {
    connectCalls += 1;
    if (_onConnect != null) {
      return _onConnect(host);
    }
    return session!;
  }
}

class ThrowingSftpRepository implements SftpRepository {
  @override
  Future<SftpSession> connect(RoomTarget host) async => throw StateError('boom');
}

class FakeSftpSession implements SftpSession {
  FakeSftpSession({
    required this.home,
    Map<String, List<SftpEntry>>? tree,
    this.files = const {},
    this.onStat,
    this.onRead,
    this.onReadToFile,
    this.writeError,
    this.failWriteAtIndex,
    this.listGate,
    this.readGate,
    this.hangRead = false,
    this.hangWrite = false,
    this.hangWriteProgressFraction,
    this.listMissingAsEmpty = false,
    this.throwOnMissingFile = false,
    this.addCreatedDirsToParent = false,
  }) : tree = tree == null
           ? <String, List<SftpEntry>>{}
           : addCreatedDirsToParent
           ? {for (final e in tree.entries) e.key: List.of(e.value)}
           : tree;

  final String home;
  final Map<String, List<SftpEntry>> tree;
  final Map<String, Uint8List> files;
  final Future<SftpEntry?> Function(String path)? onStat;
  final Future<Uint8List> Function(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  })?
  onRead;
  final Future<int> Function(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  })?
  onReadToFile;
  final Completer<List<SftpEntry>>? listGate;
  Completer<Uint8List>? readGate;
  final bool hangRead;
  final bool hangWrite;
  final double? hangWriteProgressFraction;
  final bool listMissingAsEmpty;
  final bool throwOnMissingFile;
  final bool addCreatedDirsToParent;
  final List<String> madeDirectories = [];
  final Map<String, List<int>> writtenFiles = {};
  final List<String> listed = [];
  final Map<String, int> listCalls = {};
  final List<String> statCalls = [];
  final List<({String path, int? maxBytes})> readCalls = [];
  final List<String> deletedPaths = [];
  int closeCount = 0;

  /// When set, every write throws this error after draining nothing.
  final Object? writeError;

  /// When set, only the write with this zero-based index throws.
  final int? failWriteAtIndex;
  int _writeCount = 0;

  @override
  Future<List<SftpEntry>> list(String path) async {
    listed.add(path);
    listCalls[path] = (listCalls[path] ?? 0) + 1;
    final gate = listGate;
    if (gate != null && !gate.isCompleted) {
      return gate.future;
    }
    final entries = tree[path];
    if (entries == null) {
      if (listMissingAsEmpty) {
        return const <SftpEntry>[];
      }
      throw StateError('No such directory: $path');
    }
    return List.of(entries);
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    statCalls.add(path);
    final custom = onStat;
    if (custom != null) {
      return custom(path);
    }
    if (tree.containsKey(path)) {
      return SftpEntry(
        name: baseName(path),
        path: path,
        kind: SftpEntryKind.directory,
      );
    }
    for (final entries in tree.values) {
      for (final entry in entries) {
        if (entry.path == path) {
          return entry;
        }
      }
    }
    final bytes = files[path];
    if (bytes != null) {
      return SftpEntry(
        name: baseName(path),
        path: path,
        kind: SftpEntryKind.file,
        size: bytes.length,
      );
    }
    return null;
  }

  @override
  Future<String> resolve(String path) async => path == '.' ? home : path;

  @override
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    readCalls.add((path: path, maxBytes: maxBytes));
    final custom = onRead;
    if (custom != null) {
      return custom(path, maxBytes: maxBytes, onProgress: onProgress);
    }
    final gate = readGate;
    if (gate != null) {
      readGate = null;
      return gate.future;
    }
    if (hangRead) {
      return Completer<Uint8List>().future;
    }
    final bytes = files[path];
    if (bytes == null) {
      if (throwOnMissingFile) {
        throw StateError('No such file: $path');
      }
      final fallback = Uint8List.fromList([1, 2, 3]);
      if (maxBytes != null && fallback.length > maxBytes) {
        throw SftpFileTooLargeException(
          bytesRead: fallback.length,
          maxBytes: maxBytes,
        );
      }
      onProgress?.call(fallback.length, fallback.length);
      return fallback;
    }
    if (maxBytes != null && bytes.length > maxBytes) {
      throw SftpFileTooLargeException(
        bytesRead: bytes.length,
        maxBytes: maxBytes,
      );
    }
    onProgress?.call(bytes.length, bytes.length);
    return bytes;
  }

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  }) async {
    final custom = onReadToFile;
    if (custom != null) {
      return custom(
        path,
        localPath,
        maxBytes: maxBytes,
        onProgress: onProgress,
        cancel: cancel,
      );
    }
    if (hangRead) {
      return Completer<int>().future;
    }
    if (cancel != null) {
      var cancelled = false;
      unawaited(
        cancel
            .whenComplete(() => cancelled = true)
            .catchError((Object _, StackTrace _) {}),
      );
      await Future<void>.microtask(() {});
      if (cancelled) {
        throw const SftpDownloadCancelledException();
      }
    }
    final bytes = files[path] ??
        (throwOnMissingFile
            ? throw StateError('No such file: $path')
            : Uint8List.fromList([1, 2, 3]));
    if (maxBytes != null && bytes.length > maxBytes) {
      throw SftpFileTooLargeException(
        bytesRead: bytes.length,
        maxBytes: maxBytes,
      );
    }
    final localFile = File(localPath);
    localFile.parent.createSync(recursive: true);
    localFile.writeAsBytesSync(bytes, flush: true);
    onProgress?.call(bytes.length, bytes.length);
    return bytes.length;
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    if (hangWrite) {
      if (hangWriteProgressFraction != null) {
        onProgress?.call((length * hangWriteProgressFraction!).round());
      }
      return Completer<void>().future;
    }
    final index = _writeCount;
    _writeCount += 1;
    final error = writeError;
    if (error != null || index == failWriteAtIndex) {
      throw error ?? StateError('write $index failed');
    }
    final bytes = <int>[];
    await for (final chunk in data) {
      bytes.addAll(chunk);
      onProgress?.call(bytes.length);
    }
    writtenFiles[path] = bytes;
  }

  @override
  Future<void> makeDirectory(String path) async {
    madeDirectories.add(path);
    tree.putIfAbsent(path, () => <SftpEntry>[]);
    if (addCreatedDirsToParent) {
      final parent = parentPath(path);
      final name = baseName(path);
      tree
          .putIfAbsent(parent, () => <SftpEntry>[])
          .add(SftpEntry(name: name, path: path, kind: SftpEntryKind.directory));
    }
  }

  @override
  Future<void> rename(String from, String to) async {}

  @override
  Future<void> delete(SftpEntry entry) async {
    deletedPaths.add(entry.path);
  }

  @override
  Future<void> close() async {
    closeCount += 1;
  }
}

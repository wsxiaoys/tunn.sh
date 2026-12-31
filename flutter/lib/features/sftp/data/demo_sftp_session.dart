import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/demo_mode.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

/// One node of the demo tree: a directory, or a file with its bytes.
class _DemoNode {
  const _DemoNode.directory() : bytes = null;

  const _DemoNode.file(this.bytes);

  final Uint8List? bytes;

  bool get isDirectory => bytes == null;
}

/// The demo's in-memory SFTP tree.
///
/// It stands in for a real SFTP session so the client's file browser, file
/// viewer and upload paths are reachable with no node to connect to. Reads come
/// from a hard-coded tree; every write mutates that tree in memory and nothing
/// else. `list('/')` is the whole tree: `README`, the `notes/` folder (with
/// `notes/todo.md`) and one small binary file the viewer cannot render as text.
class DemoSftpSession implements SftpSession {
  DemoSftpSession() : _nodes = _seed();

  static final DateTime _modifiedAt = DateTime.utc(2026, 1, 1, 12);

  /// path → node. Directories are leaves that merely exist; a file's children,
  /// if any, are the keys nested beneath its path.
  final Map<String, _DemoNode> _nodes;

  static Map<String, _DemoNode> _seed() {
    return <String, _DemoNode>{
      '/': const _DemoNode.directory(),
      '/README': _DemoNode.file(Uint8List.fromList(utf8.encode(demoReadme))),
      '/notes': const _DemoNode.directory(),
      '/notes/todo.md': _DemoNode.file(
        Uint8List.fromList(utf8.encode('# Demo todo\n\n- try the terminal\n- open a file\n')),
      ),
      // Not text: the viewer must offer a download instead of rendering it.
      '/demo.bin': _DemoNode.file(
        Uint8List.fromList(<int>[
          0x89, 0x50, 0x4E, 0x47, 0x0D, 0x0A, 0x1A, 0x0A, //
          0x00, 0x01, 0x02, 0x03, 0xFF, 0xFE, 0x00, 0x80,
        ]),
      ),
    };
  }

  @override
  Future<List<SftpEntry>> list(String path) async {
    final directory = _normalize(path);
    final node = _nodes[directory];
    if (node == null) {
      throw AppFailure('The demo has no folder at $path.');
    }
    if (!node.isDirectory) {
      throw AppFailure('$path is a file, not a folder.');
    }
    final entries = <SftpEntry>[
      for (final entry in _nodes.entries)
        if (entry.key != directory && _parentOf(entry.key) == directory)
          _entryFor(entry.key, entry.value),
    ];
    entries.sort((a, b) {
      if (a.isDirectory != b.isDirectory) {
        return a.isDirectory ? -1 : 1;
      }
      return a.name.compareTo(b.name);
    });
    return entries;
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    final target = _normalize(path);
    final node = _nodes[target];
    if (node == null) {
      return null;
    }
    return _entryFor(target, node);
  }

  @override
  Future<String> resolve(String path) async => _normalize(path);

  @override
  Future<Uint8List> read(
    String path, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    final target = _normalize(path);
    final bytes = _nodes[target]?.bytes;
    if (bytes == null) {
      throw AppFailure('The demo has no file at $path.');
    }
    if (maxBytes != null && bytes.length > maxBytes) {
      throw SftpFileTooLargeException(
        bytesRead: bytes.length,
        maxBytes: maxBytes,
      );
    }
    onProgress?.call(bytes.length, bytes.length);
    return Uint8List.fromList(bytes);
  }

  @override
  Future<int> readToFile(
    String path,
    String localPath, {
    int? maxBytes,
    void Function(int bytesRead, int? total)? onProgress,
    Future<void>? cancel,
  }) async {
    var cancelled = false;
    if (cancel != null) {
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
    final target = _normalize(path);
    final bytes = _nodes[target]?.bytes;
    if (bytes == null) {
      throw AppFailure('The demo has no file at $path.');
    }
    if (maxBytes != null && bytes.length > maxBytes) {
      throw SftpFileTooLargeException(
        bytesRead: bytes.length,
        maxBytes: maxBytes,
      );
    }
    final localFile = File(localPath);
    await localFile.parent.create(recursive: true);
    await localFile.writeAsBytes(bytes, flush: true);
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
    final target = _normalize(path);
    final parent = _parentOf(target);
    if (target == '/' || _nodes[parent]?.isDirectory != true) {
      throw AppFailure('The demo has no folder at $parent.');
    }
    final builder = BytesBuilder(copy: false);
    await for (final chunk in data) {
      builder.add(chunk);
      onProgress?.call(builder.length);
    }
    _nodes[target] = _DemoNode.file(builder.takeBytes());
  }

  @override
  Future<void> makeDirectory(String path) async {
    final target = _normalize(path);
    final parent = _parentOf(target);
    if (target != '/' && _nodes[parent]?.isDirectory != true) {
      throw AppFailure('The demo has no folder at $parent.');
    }
    _nodes.putIfAbsent(target, _DemoNode.directory);
  }

  @override
  Future<void> rename(String from, String to) async {
    final source = _normalize(from);
    final target = _normalize(to);
    final node = _nodes[source];
    if (node == null) {
      throw AppFailure('The demo has nothing at $from.');
    }
    if (target == '/' || _nodes[_parentOf(target)]?.isDirectory != true) {
      throw AppFailure('The demo has no folder at ${_parentOf(target)}.');
    }
    // Move the node, and for a folder everything nested beneath it.
    final moved = <String, _DemoNode>{
      for (final entry in _nodes.entries)
        if (_isSameOrChild(entry.key, source))
          '$target${entry.key.substring(source.length)}': entry.value,
    };
    _removeAll(source);
    _nodes.addAll(moved);
  }

  @override
  Future<void> delete(SftpEntry entry) async {
    final target = _normalize(entry.path);
    if (target == '/') {
      throw const AppFailure('The demo cannot delete its root folder.');
    }
    if (_nodes[target] == null) {
      throw AppFailure('The demo has nothing at ${entry.path}.');
    }
    _removeAll(target);
  }

  @override
  Future<void> close() async {}

  /// Removes [path] and everything nested beneath it.
  void _removeAll(String path) {
    final doomed = <String>[
      for (final key in _nodes.keys)
        if (_isSameOrChild(key, path)) key,
    ];
    for (final key in doomed) {
      _nodes.remove(key);
    }
  }

  static bool _isSameOrChild(String path, String parent) =>
      path == parent || path.startsWith('$parent/');

  SftpEntry _entryFor(String path, _DemoNode node) {
    return SftpEntry(
      name: path == '/' ? '/' : path.substring(path.lastIndexOf('/') + 1),
      path: path,
      kind: node.isDirectory ? SftpEntryKind.directory : SftpEntryKind.file,
      size: node.bytes?.length,
      modifiedAt: _modifiedAt,
      // 0755 for folders, 0644 for files.
      permissions: node.isDirectory ? 0x1ED : 0x1A4,
    );
  }

  /// The folder holding [path]; `/` is the root's own parent.
  static String _parentOf(String path) {
    final index = path.lastIndexOf('/');
    return index <= 0 ? '/' : path.substring(0, index);
  }

  /// An absolute, `/`-rooted, `.`/`..`-resolved form of [path]. `.` and an
  /// empty path resolve to the demo root.
  static String _normalize(String path) {
    final absolute = path.trim().startsWith('/') ? path.trim() : '/${path.trim()}';
    final parts = <String>[];
    for (final part in absolute.split('/')) {
      if (part.isEmpty || part == '.') {
        continue;
      }
      if (part == '..') {
        if (parts.isNotEmpty) {
          parts.removeLast();
        }
        continue;
      }
      parts.add(part);
    }
    return '/${parts.join('/')}';
  }
}

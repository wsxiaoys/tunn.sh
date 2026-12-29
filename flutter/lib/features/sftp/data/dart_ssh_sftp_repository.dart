import 'dart:io';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/paths/posix_paths.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

class DartSshSftpRepository implements SftpRepository {
  DartSshSftpRepository({
    this.resolveBastionHost,
    this.tunnDial,
    this.hardwareKeyService,
    SshClientFactory? clientFactory,
  }) : _clientFactory =
           clientFactory ??
           SshClientFactory(
             resolveBastionHost: resolveBastionHost,
             tunnDial: tunnDial,
             hardwareKeyService: hardwareKeyService,
           );

  final BastionHostResolver? resolveBastionHost;
  final TunnDial? tunnDial;
  final HardwareKeyService? hardwareKeyService;
  final SshClientFactory _clientFactory;

  @override
  Future<SftpSession> connect(RoomTarget host) async {
    SSHClient? client;
    try {
      client = await _clientFactory.connect(host);

      final sftp = await client.sftp();
      return DartSshSftpSession(client: client, sftp: sftp);
    } catch (error) {
      client?.close();
      throw AppFailure(
        'Could not open files on ${host.host}:${host.port}.',
        describeSshConnectionError(error),
      );
    }
  }

  /// Opens an SFTP subsystem channel on an existing [SSHClient] without taking
  /// ownership of [client]'s lifecycle (closing the returned session leaves
  /// [client] connected).
  Future<SftpSession> openShared(SSHClient client) async {
    final sftp = await client.sftp();
    return DartSshSftpSession(client: client, sftp: sftp, closeClient: false);
  }
}

class DartSshSftpSession implements SftpSession {
  DartSshSftpSession({
    required this.client,
    required this.sftp,
    this.closeClient = true,
  });

  final SSHClient client;
  final SftpClient sftp;

  /// Whether [close] also tears down [client]. A standalone SFTP session owns
  /// its client and closes it; a files session sharing a live terminal's
  /// client only closes the sftp channel and leaves the terminal connected.
  final bool closeClient;
  bool _closed = false;

  @override
  Future<List<SftpEntry>> list(String path) async {
    final names = await sftp.listdir(path);
    final entries = <SftpEntry>[];
    for (final name in names) {
      if (name.filename == '.' || name.filename == '..') {
        continue;
      }
      entries.add(_toEntry(path, name));
    }
    entries.sort((a, b) {
      if (a.isDirectory != b.isDirectory) {
        return a.isDirectory ? -1 : 1;
      }
      return a.name.toLowerCase().compareTo(b.name.toLowerCase());
    });
    return entries;
  }

  @override
  Future<SftpEntry?> stat(String path) async {
    final SftpFileAttrs attr;
    try {
      // Follows symlinks by default (`followLink: true`).
      attr = await sftp.stat(path);
    } on SftpStatusError catch (error) {
      if (error.code == SftpStatusCode.noSuchFile ||
          error.code == SftpStatusCode.permissionDenied ||
          error.code == SftpStatusCode.failure) {
        return null;
      }
      rethrow;
    }
    return _entryFromAttrs(name: baseName(path), path: path, attr: attr);
  }

  @override
  Future<String> resolve(String path) => sftp.absolute(path);

  @override
  Future<Uint8List> read(
    String path, {
    void Function(int bytesRead, int? total)? onProgress,
  }) async {
    final file = await sftp.open(path);
    try {
      int? total;
      try {
        total = (await file.stat()).size;
      } catch (_) {
        total = null;
      }
      final builder = BytesBuilder(copy: false);
      await for (final chunk in file.read(
        onProgress: (read) => onProgress?.call(read, total),
      )) {
        builder.add(chunk);
      }
      return builder.takeBytes();
    } finally {
      await file.close();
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
    final remoteFile = await sftp.open(path);
    final localFile = File(localPath);
    RandomAccessFile? raf;
    var written = 0;
    var completed = false;
    try {
      int? total;
      try {
        total = (await remoteFile.stat()).size;
      } catch (_) {
        total = null;
      }
      if (isCancelled?.call() == true) {
        throw const SftpDownloadCancelledException();
      }
      if (maxBytes != null && total != null && total > maxBytes) {
        throw SftpFileTooLargeException(bytesRead: total, maxBytes: maxBytes);
      }
      await localFile.parent.create(recursive: true);
      raf = await localFile.open(mode: FileMode.write);
      await for (final chunk in remoteFile.read()) {
        if (isCancelled?.call() == true) {
          throw const SftpDownloadCancelledException();
        }
        written += chunk.length;
        if (maxBytes != null && written > maxBytes) {
          throw SftpFileTooLargeException(
            bytesRead: written,
            maxBytes: maxBytes,
          );
        }
        await raf.writeFrom(chunk);
        onProgress?.call(written, total);
      }
      await raf.close();
      raf = null;
      completed = true;
      return written;
    } finally {
      if (raf != null) {
        try {
          await raf.close();
        } catch (_) {}
      }
      try {
        await remoteFile.close();
      } catch (_) {}
      if (!completed) {
        try {
          if (localFile.existsSync()) {
            localFile.deleteSync();
          }
        } catch (_) {}
      }
    }
  }

  @override
  Future<void> write(
    String path,
    Stream<Uint8List> data,
    int length, {
    void Function(int bytesSent)? onProgress,
  }) async {
    final file = await sftp.open(
      path,
      mode:
          SftpFileOpenMode.create |
          SftpFileOpenMode.write |
          SftpFileOpenMode.truncate,
    );
    try {
      var bytesSent = 0;
      await for (final chunk in data) {
        await file.writeBytes(chunk, offset: bytesSent);
        bytesSent += chunk.length;
        onProgress?.call(bytesSent);
      }
    } finally {
      await file.close();
    }
  }

  @override
  Future<void> makeDirectory(String path) => sftp.mkdir(path);

  @override
  Future<void> rename(String from, String to) => sftp.rename(from, to);

  @override
  Future<void> delete(SftpEntry entry) {
    return entry.isDirectory ? sftp.rmdir(entry.path) : sftp.remove(entry.path);
  }

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }
    _closed = true;
    sftp.close();
    if (!closeClient) {
      return;
    }
    client.close();
    await client.done;
  }

  SftpEntry _toEntry(String parent, SftpName name) {
    return _entryFromAttrs(
      name: name.filename,
      path: _join(parent, name.filename),
      attr: name.attr,
    );
  }

  SftpEntry _entryFromAttrs({
    required String name,
    required String path,
    required SftpFileAttrs attr,
  }) {
    final kind = switch (attr.type) {
      SftpFileType.directory => SftpEntryKind.directory,
      SftpFileType.regularFile => SftpEntryKind.file,
      SftpFileType.symbolicLink => SftpEntryKind.symlink,
      _ => SftpEntryKind.other,
    };
    final modifyTime = attr.modifyTime;
    return SftpEntry(
      name: name,
      path: path,
      kind: kind,
      size: attr.size,
      modifiedAt: modifyTime == null
          ? null
          : DateTime.fromMillisecondsSinceEpoch(modifyTime * 1000),
      permissions: attr.mode == null ? null : attr.mode!.value & 0xFFF,
    );
  }

  String _join(String parent, String name) {
    if (parent == '/') {
      return '/$name';
    }
    return '$parent/$name';
  }
}

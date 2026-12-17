import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/features/sftp/data/dart_ssh_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';

const int _modeDir755 = 0x41ED; // 0040755
const int _modeFile644 = 0x81A4; // 0100644
const int _modeSymlink777 = 0xA1FF; // 0120777
const int _modeSocket660 = 0xC1B0; // 0140660

void main() {
  group('DartSshSftpRepository.connect', () {
    const target = RoomTarget(
      id: 'node-1',
      name: 'gpu',
      host: 'gpu.tunn',
      port: 2222,
    );

    test('connects SSH client, opens SFTP subsystem, and returns DartSshSftpSession', () async {
      final sftp = _FakeSftpClient();
      final client = _FakeSshClient(sftpClient: sftp);
      final factory = _FakeSshClientFactory(client: client);
      final repo = DartSshSftpRepository(clientFactory: factory);

      final session = await repo.connect(target);

      expect(factory.connectedTargets, [target]);
      expect(session, isA<DartSshSftpSession>());
      final dartSession = session as DartSshSftpSession;
      expect(dartSession.client, same(client));
      expect(dartSession.sftp, same(sftp));
      expect(dartSession.closeClient, isTrue);

      await session.close();
      expect(sftp.closeCalls, 1);
      expect(client.closeCalls, 1);
    });

    test('wraps clientFactory.connect errors in AppFailure using describeSshConnectionError', () async {
      final factory = _FakeSshClientFactory(
        connectError: SSHAuthFailError('rejected'),
      );
      final repo = DartSshSftpRepository(clientFactory: factory);

      await expectLater(
        repo.connect(target),
        throwsA(
          isA<AppFailure>()
              .having(
                (e) => e.message,
                'message',
                'Could not open files on gpu.tunn:2222.',
              )
              .having(
                (e) => e.cause,
                'cause',
                'SSH server rejected the configured credentials.',
              ),
        ),
      );
    });

    test('closes SSHClient and wraps error when client.sftp() fails', () async {
      final client = _FakeSshClient(
        sftpError: SSHHandshakeError('subsystem denied'),
      );
      final factory = _FakeSshClientFactory(client: client);
      final repo = DartSshSftpRepository(clientFactory: factory);

      await expectLater(
        repo.connect(target),
        throwsA(
          isA<AppFailure>()
              .having(
                (e) => e.message,
                'message',
                'Could not open files on gpu.tunn:2222.',
              )
              .having(
                (e) => e.cause,
                'cause',
                'SSH handshake failed: subsystem denied',
              ),
        ),
      );
      expect(client.closeCalls, 1);
    });
  });

  group('DartSshSftpSession.list', () {
    test('filters dot entries, classifies kinds, maps metadata, and sorts dirs before files case-insensitively', () async {
      final sftp = _FakeSftpClient(
        listHandler: (_) async => [
          _sftpName('.', _modeDir755),
          _sftpName('..', _modeDir755),
          _sftpName('zeta.txt', _modeFile644, size: 120, modifyTime: 1700000000),
          _sftpName('Beta', _modeDir755, modifyTime: 1700000100),
          _sftpName('alpha', _modeDir755),
          _sftpName('Alpha.md', _modeFile644, size: 42),
          _sftpName('current', _modeSymlink777, size: 10),
          _sftpName('agent.sock', _modeSocket660),
          SftpName(
            filename: 'unknown',
            longname: 'unknown',
            attr: SftpFileAttrs(),
          ),
        ],
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final entries = await session.list('/home/dev');

      expect(
        entries.map((e) => e.name).toList(),
        [
          'alpha',
          'Beta',
          'agent.sock',
          'Alpha.md',
          'current',
          'unknown',
          'zeta.txt',
        ],
      );

      final beta = entries[1];
      expect(beta.path, '/home/dev/Beta');
      expect(beta.kind, SftpEntryKind.directory);
      expect(beta.permissions, 0x1ED);
      expect(beta.permissionString, 'rwxr-xr-x');
      expect(
        beta.modifiedAt,
        DateTime.fromMillisecondsSinceEpoch(1700000100 * 1000),
      );

      final sock = entries[2];
      expect(sock.kind, SftpEntryKind.other);
      expect(sock.permissions, 0x1B0);

      final symlink = entries[4];
      expect(symlink.kind, SftpEntryKind.symlink);
      expect(symlink.size, 10);

      final unknown = entries[5];
      expect(unknown.kind, SftpEntryKind.other);
      expect(unknown.size, isNull);
      expect(unknown.modifiedAt, isNull);
      expect(unknown.permissions, isNull);

      final zeta = entries[6];
      expect(zeta.kind, SftpEntryKind.file);
      expect(zeta.size, 120);
      expect(zeta.permissions, 0x1A4);
      expect(zeta.permissionString, 'rw-r--r--');
    });

    test('joins root directory paths without double leading slash', () async {
      final sftp = _FakeSftpClient(
        listHandler: (_) async => [_sftpName('etc', _modeDir755)],
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final entries = await session.list('/');
      expect(entries.single.path, '/etc');
    });

    test('propagates listdir errors', () async {
      final sftp = _FakeSftpClient(
        listHandler: (_) async =>
            throw SftpStatusError(SftpStatusCode.permissionDenied, 'denied'),
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      await expectLater(
        session.list('/root'),
        throwsA(isA<SftpStatusError>()),
      );
    });
  });

  group('DartSshSftpSession.stat and resolve', () {
    test('stat returns mapped SftpEntry with baseName and follows symlinks', () async {
      bool? capturedFollowLink;
      final sftp = _FakeSftpClient(
        statHandler: (path, {bool followLink = true}) async {
          capturedFollowLink = followLink;
          return SftpFileAttrs(
            size: 512,
            mode: const SftpFileMode.value(_modeFile644),
            modifyTime: 1700000000,
          );
        },
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final entry = await session.stat('/var/log/app.log');

      expect(capturedFollowLink, isTrue);
      expect(entry, isNotNull);
      expect(entry!.name, 'app.log');
      expect(entry.path, '/var/log/app.log');
      expect(entry.kind, SftpEntryKind.file);
      expect(entry.size, 512);
      expect(entry.permissions, 0x1A4);
    });

    test('stat returns null for noSuchFile, permissionDenied, and failure status codes', () async {
      for (final code in [
        SftpStatusCode.noSuchFile,
        SftpStatusCode.permissionDenied,
        SftpStatusCode.failure,
      ]) {
        final sftp = _FakeSftpClient(
          statHandler: (_, {bool followLink = true}) async =>
              throw SftpStatusError(code, 'status $code'),
        );
        final session = DartSshSftpSession(
          client: _FakeSshClient(),
          sftp: sftp,
        );

        expect(await session.stat('/missing'), isNull);
      }
    });

    test('stat rethrows unexpected SftpStatusError codes and non-status errors', () async {
      final sftpConnLost = _FakeSftpClient(
        statHandler: (_, {bool followLink = true}) async =>
            throw SftpStatusError(SftpStatusCode.connectionLost, 'lost'),
      );
      final session1 = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftpConnLost,
      );
      await expectLater(
        session1.stat('/a'),
        throwsA(
          isA<SftpStatusError>().having(
            (e) => e.code,
            'code',
            SftpStatusCode.connectionLost,
          ),
        ),
      );

      final sftpAbort = _FakeSftpClient(
        statHandler: (_, {bool followLink = true}) async =>
            throw SftpAbortError('closed'),
      );
      final session2 = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftpAbort,
      );
      await expectLater(
        session2.stat('/a'),
        throwsA(isA<SftpAbortError>()),
      );
    });

    test('resolve delegates to sftp.absolute', () async {
      final sftp = _FakeSftpClient(
        absoluteHandler: (path) async => '/home/dev/$path',
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      expect(await session.resolve('docs'), '/home/dev/docs');
    });
  });

  group('DartSshSftpSession.read', () {
    test('reads chunks, reports progress with total size, and closes remote file', () async {
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 11),
        chunks: [
          Uint8List.fromList(utf8.encode('hello ')),
          Uint8List.fromList(utf8.encode('world')),
        ],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final progress = <(int, int?)>[];
      final bytes = await session.read(
        '/tmp/greeting.txt',
        onProgress: (read, total) => progress.add((read, total)),
      );

      expect(utf8.decode(bytes), 'hello world');
      expect(progress, [(6, 11), (11, 11)]);
      expect(remoteFile.closeCalls, 1);
    });

    test('still reads when file.stat() fails and passes null total to onProgress', () async {
      final remoteFile = _FakeSftpFile(
        statError: SftpStatusError(SftpStatusCode.opUnsupported, 'no fstat'),
        chunks: [Uint8List.fromList([1, 2, 3])],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final progress = <(int, int?)>[];
      final bytes = await session.read(
        '/proc/version',
        onProgress: (read, total) => progress.add((read, total)),
      );

      expect(bytes, Uint8List.fromList([1, 2, 3]));
      expect(progress, [(3, null)]);
      expect(remoteFile.closeCalls, 1);
    });

    test('closes remote file even when read stream throws', () async {
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 10),
        chunks: [Uint8List.fromList([1, 2])],
        readErrorAfterChunks: SftpAbortError('disconnected'),
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      await expectLater(
        session.read('/tmp/broken'),
        throwsA(isA<SftpAbortError>()),
      );
      expect(remoteFile.closeCalls, 1);
    });
  });

  group('DartSshSftpSession.readToFile', () {
    late Directory tempDir;

    setUp(() {
      tempDir = Directory.systemTemp.createTempSync('sftp_repo_test_');
    });

    tearDown(() {
      if (tempDir.existsSync()) {
        tempDir.deleteSync(recursive: true);
      }
    });

    test('creates parent directories, streams file to disk, reports progress, and returns bytes written', () async {
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 10),
        chunks: [
          Uint8List.fromList(utf8.encode('12345')),
          Uint8List.fromList(utf8.encode('67890')),
        ],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final localPath = '${tempDir.path}/nested/dir/out.txt';
      final progress = <(int, int?)>[];
      final written = await session.readToFile(
        '/remote/out.txt',
        localPath,
        maxBytes: 10,
        onProgress: (bytesRead, total) => progress.add((bytesRead, total)),
      );

      expect(written, 10);
      expect(progress, [(5, 10), (10, 10)]);
      expect(File(localPath).readAsStringSync(), '1234567890');
      expect(remoteFile.closeCalls, 1);
    });

    test('throws SftpDownloadCancelledException before opening when already cancelled', () async {
      var opened = false;
      final sftp = _FakeSftpClient(
        openHandler: (_, _) async {
          opened = true;
          return _FakeSftpFile();
        },
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/never_created.bin';

      await expectLater(
        session.readToFile(
          '/remote/a.bin',
          localPath,
          isCancelled: () => true,
        ),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(opened, isFalse);
      expect(File(localPath).existsSync(), isFalse);
    });

    test('throws SftpDownloadCancelledException after stat and closes remote file', () async {
      var checks = 0;
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 5),
        chunks: [Uint8List.fromList([1, 2, 3, 4, 5])],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/after_stat.bin';

      await expectLater(
        session.readToFile(
          '/remote/a.bin',
          localPath,
          isCancelled: () {
            checks += 1;
            return checks >= 2;
          },
        ),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(remoteFile.closeCalls, 1);
      expect(File(localPath).existsSync(), isFalse);
    });

    test('throws SftpDownloadCancelledException mid-stream and deletes partial local file', () async {
      var cancelled = false;
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 10),
        chunks: [
          Uint8List.fromList([1, 2, 3, 4]),
          Uint8List.fromList([5, 6, 7, 8, 9, 10]),
        ],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/partial_cancel.bin';

      await expectLater(
        session.readToFile(
          '/remote/a.bin',
          localPath,
          onProgress: (_, _) => cancelled = true,
          isCancelled: () => cancelled,
        ),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(remoteFile.closeCalls, 1);
      expect(File(localPath).existsSync(), isFalse);
    });

    test('throws SftpFileTooLargeException upfront when stat size exceeds maxBytes', () async {
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 2048),
        chunks: [Uint8List(2048)],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/too_large_stat.bin';

      await expectLater(
        session.readToFile('/remote/big.bin', localPath, maxBytes: 1024),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', 2048)
              .having((e) => e.maxBytes, 'maxBytes', 1024),
        ),
      );
      expect(remoteFile.closeCalls, 1);
      expect(File(localPath).existsSync(), isFalse);
    });

    test('throws SftpFileTooLargeException mid-stream when stat fails and cleans up partial file', () async {
      final remoteFile = _FakeSftpFile(
        statError: SftpStatusError(SftpStatusCode.opUnsupported, 'no fstat'),
        chunks: [
          Uint8List.fromList([1, 2, 3, 4]),
          Uint8List.fromList([5, 6, 7, 8]),
        ],
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/too_large_stream.bin';

      await expectLater(
        session.readToFile('/remote/growing.bin', localPath, maxBytes: 6),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', 8)
              .having((e) => e.maxBytes, 'maxBytes', 6),
        ),
      );
      expect(remoteFile.closeCalls, 1);
      expect(File(localPath).existsSync(), isFalse);
    });

    test('deletes partial local file and closes remote file when read stream fails', () async {
      final remoteFile = _FakeSftpFile(
        statAttrs: SftpFileAttrs(size: 10),
        chunks: [Uint8List.fromList([1, 2, 3])],
        readErrorAfterChunks: SftpAbortError('stream broken'),
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );
      final localPath = '${tempDir.path}/partial_error.bin';

      await expectLater(
        session.readToFile('/remote/err.bin', localPath),
        throwsA(isA<SftpAbortError>()),
      );
      expect(remoteFile.closeCalls, 1);
      expect(File(localPath).existsSync(), isFalse);
    });
  });

  group('DartSshSftpSession.write', () {
    test('opens with create|write|truncate, writes chunks at running offsets, reports progress, and closes file', () async {
      final remoteFile = _FakeSftpFile();
      String? openedPath;
      SftpFileOpenMode? openedMode;
      final sftp = _FakeSftpClient(
        openHandler: (path, mode) async {
          openedPath = path;
          openedMode = mode;
          return remoteFile;
        },
      );
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      final progress = <int>[];
      await session.write(
        '/tmp/upload.bin',
        Stream<Uint8List>.fromIterable([
          Uint8List.fromList(utf8.encode('abc')),
          Uint8List.fromList(utf8.encode('defgh')),
        ]),
        8,
        onProgress: progress.add,
      );

      expect(openedPath, '/tmp/upload.bin');
      expect(
        openedMode?.flag,
        (SftpFileOpenMode.create |
                SftpFileOpenMode.write |
                SftpFileOpenMode.truncate)
            .flag,
      );
      expect(remoteFile.writes.length, 2);
      expect(remoteFile.writes[0].offset, 0);
      expect(utf8.decode(remoteFile.writes[0].data), 'abc');
      expect(remoteFile.writes[1].offset, 3);
      expect(utf8.decode(remoteFile.writes[1].data), 'defgh');
      expect(progress, [3, 8]);
      expect(remoteFile.closeCalls, 1);
    });

    test('closes remote file even when writeBytes throws', () async {
      final remoteFile = _FakeSftpFile(
        writeError: SftpStatusError(SftpStatusCode.failure, 'disk full'),
      );
      final sftp = _FakeSftpClient(openHandler: (_, _) async => remoteFile);
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      await expectLater(
        session.write(
          '/tmp/full.bin',
          Stream<Uint8List>.value(Uint8List.fromList([1, 2, 3])),
          3,
        ),
        throwsA(isA<SftpStatusError>()),
      );
      expect(remoteFile.closeCalls, 1);
    });
  });

  group('DartSshSftpSession mutations and close', () {
    test('makeDirectory, rename, and delete route to mkdir, rename, rmdir, and remove', () async {
      final sftp = _FakeSftpClient();
      final session = DartSshSftpSession(
        client: _FakeSshClient(),
        sftp: sftp,
      );

      await session.makeDirectory('/tmp/newdir');
      await session.rename('/tmp/a', '/tmp/b');
      await session.delete(
        const SftpEntry(
          name: 'dir',
          path: '/tmp/dir',
          kind: SftpEntryKind.directory,
        ),
      );
      await session.delete(
        const SftpEntry(
          name: 'file.txt',
          path: '/tmp/file.txt',
          kind: SftpEntryKind.file,
        ),
      );
      await session.delete(
        const SftpEntry(
          name: 'link',
          path: '/tmp/link',
          kind: SftpEntryKind.symlink,
        ),
      );

      expect(sftp.mkdirPaths, ['/tmp/newdir']);
      expect(sftp.renames, [('/tmp/a', '/tmp/b')]);
      expect(sftp.rmdirPaths, ['/tmp/dir']);
      expect(sftp.removedPaths, ['/tmp/file.txt', '/tmp/link']);
    });

    test('close tears down sftp and client when closeClient is true and is idempotent', () async {
      final client = _FakeSshClient();
      final sftp = _FakeSftpClient();
      final session = DartSshSftpSession(
        client: client,
        sftp: sftp,
      );

      await session.close();
      expect(sftp.closeCalls, 1);
      expect(client.closeCalls, 1);

      await session.close();
      expect(sftp.closeCalls, 1);
      expect(client.closeCalls, 1);
    });

    test('close only closes sftp when closeClient is false', () async {
      final client = _FakeSshClient();
      final sftp = _FakeSftpClient();
      final session = DartSshSftpSession(
        client: client,
        sftp: sftp,
        closeClient: false,
      );

      await session.close();
      expect(sftp.closeCalls, 1);
      expect(client.closeCalls, 0);
    });
  });
}

SftpName _sftpName(
  String filename,
  int modeValue, {
  int? size,
  int? modifyTime,
}) {
  return SftpName(
    filename: filename,
    longname: filename,
    attr: SftpFileAttrs(
      size: size,
      mode: SftpFileMode.value(modeValue),
      modifyTime: modifyTime,
    ),
  );
}

class _FakeSshClientFactory extends SshClientFactory {
  _FakeSshClientFactory({this.client, this.connectError});

  final SSHClient? client;
  final Object? connectError;
  final List<RoomTarget> connectedTargets = <RoomTarget>[];

  @override
  Future<SSHClient> connect(RoomTarget host) async {
    connectedTargets.add(host);
    if (connectError != null) {
      throw connectError!;
    }
    return client!;
  }
}

class _FakeSshClient implements SSHClient {
  _FakeSshClient({this.sftpClient, this.sftpError});

  final SftpClient? sftpClient;
  final Object? sftpError;
  final Completer<void> _done = Completer<void>();
  int closeCalls = 0;

  @override
  Future<SftpClient> sftp() async {
    if (sftpError != null) {
      throw sftpError!;
    }
    return sftpClient!;
  }

  @override
  Future<void> get done => _done.future;

  @override
  void close() {
    closeCalls += 1;
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _FakeSftpClient implements SftpClient {
  _FakeSftpClient({
    this.listHandler,
    this.statHandler,
    this.absoluteHandler,
    this.openHandler,
  });

  final Future<List<SftpName>> Function(String path)? listHandler;
  final Future<SftpFileAttrs> Function(String path, {bool followLink})?
  statHandler;
  final Future<String> Function(String path)? absoluteHandler;
  final Future<SftpFile> Function(String path, SftpFileOpenMode mode)?
  openHandler;

  final List<String> mkdirPaths = <String>[];
  final List<(String, String)> renames = <(String, String)>[];
  final List<String> rmdirPaths = <String>[];
  final List<String> removedPaths = <String>[];
  int closeCalls = 0;

  @override
  Future<List<SftpName>> listdir(String path) async {
    return listHandler?.call(path) ?? const <SftpName>[];
  }

  @override
  Future<SftpFileAttrs> stat(String path, {bool followLink = true}) async {
    return statHandler?.call(path, followLink: followLink) ?? SftpFileAttrs();
  }

  @override
  Future<String> absolute(String path) async {
    return absoluteHandler?.call(path) ?? path;
  }

  @override
  Future<SftpFile> open(
    String path, {
    SftpFileOpenMode mode = SftpFileOpenMode.read,
  }) async {
    return openHandler?.call(path, mode) ?? _FakeSftpFile();
  }

  @override
  Future<void> mkdir(String path, [SftpFileAttrs? attrs]) async {
    mkdirPaths.add(path);
  }

  @override
  Future<void> rename(String oldPath, String newPath) async {
    renames.add((oldPath, newPath));
  }

  @override
  Future<void> rmdir(String dirname) async {
    rmdirPaths.add(dirname);
  }

  @override
  Future<void> remove(String filename) async {
    removedPaths.add(filename);
  }

  @override
  void close() {
    closeCalls += 1;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _FakeSftpFile implements SftpFile {
  _FakeSftpFile({
    this.statAttrs,
    this.statError,
    this.chunks = const <Uint8List>[],
    this.readErrorAfterChunks,
    this.writeError,
  });

  final SftpFileAttrs? statAttrs;
  final Object? statError;
  final List<Uint8List> chunks;
  final Object? readErrorAfterChunks;
  final Object? writeError;

  final List<({int offset, Uint8List data})> writes =
      <({int offset, Uint8List data})>[];
  int closeCalls = 0;

  @override
  Future<SftpFileAttrs> stat() async {
    if (statError != null) {
      throw statError!;
    }
    return statAttrs ?? SftpFileAttrs();
  }

  @override
  Stream<Uint8List> read({
    int? length,
    int offset = 0,
    void Function(int bytesRead)? onProgress,
    int chunkSize = 16384,
    int maxPendingRequests = 64,
  }) async* {
    var totalRead = 0;
    for (final chunk in chunks) {
      yield chunk;
      totalRead += chunk.length;
      onProgress?.call(totalRead);
    }
    if (readErrorAfterChunks != null) {
      throw readErrorAfterChunks!;
    }
  }

  @override
  Future<void> writeBytes(Uint8List data, {int offset = 0}) async {
    if (writeError != null) {
      throw writeError!;
    }
    writes.add((offset: offset, data: Uint8List.fromList(data)));
  }

  @override
  Future<void> close() async {
    closeCalls += 1;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

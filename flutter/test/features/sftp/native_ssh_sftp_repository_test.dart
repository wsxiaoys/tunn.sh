import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:io';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/features/sftp/data/native_ssh_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_session.dart';
import 'package:tunn_app/features/sftp/domain/sftp_upload_file.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_upload_controller.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

void main() {
  const nodeTarget = RoomTarget(
    id: 'node-1',
    name: 'workstation-a',
    host: 'workstation-a.tunn',
    port: 22,
    privateKey: testEd25519PrivateKeyPem,
    relayHost: 'relay.example.com',
    relayPort: 2222,
    relayHostKey: testEd25519PublicKeyOpenSsh,
    hostKey: testEd25519PublicKeyOpenSsh,
    roomId: 'calm-otter-42',
  );

  group('NativeSshSftpRepository', () {
    test('standalone connect uses mode=sftp, forwards host_keys, and close tears down both sftpId and sessionId', () async {
      late ReceivePort port;
      final backend = FakeTunnSshBackend(
        onConnect: (req, dartPort, dartApi) {
          scheduleMicrotask(() {
            port.sendPort.send('{"event":"ready","sftp_id":42}');
          });
          return '{"id":7}';
        },
      );
      final repo = NativeSshSftpRepository(
        backend,
        dartApi: nullptr,
        createReceivePort: () => port = ReceivePort(),
      );

      final session = await repo.connect(nodeTarget);
      final req = backend.connectCalls.single.request;
      expect(req['mode'], 'sftp');
      expect(req['relay'], 'relay.example.com:2222');
      expect(req['target'], 'workstation-a.tunn');
      expect(req['host_keys'], [testEd25519PublicKeyOpenSsh]);
      expect(req['relay_host_key'], testEd25519PublicKeyOpenSsh);

      await session.close();
      expect(backend.sftpCloses, [42]);
      expect(backend.closes, [7]);

      // Idempotent second close.
      await session.close();
      expect(backend.sftpCloses, [42]);
      expect(backend.closes, [7]);
    });

    test('openShared opens independent sftpId and close never closes parent terminal session', () async {
      var nextSftp = 10;
      final backend = FakeTunnSshBackend(
        onSftpOpen: (sessId) => '{"sftp_id":${++nextSftp}}',
      );
      final repo = NativeSshSftpRepository(backend, dartApi: nullptr);

      final s1 = await repo.openShared(99);
      final s2 = await repo.openShared(99);
      expect(backend.sftpOpens, [99, 99]);

      await s1.close();
      expect(backend.sftpCloses, [11]);
      expect(backend.closes, isEmpty);

      await s2.close();
      expect(backend.sftpCloses, [11, 12]);
      expect(backend.closes, isEmpty);
    });

    test('connect surfaces host_key_mismatch as AppFailure and cleans up session', () async {
      late ReceivePort port;
      final backend = FakeTunnSshBackend(
        onConnect: (req, dartPort, dartApi) {
          scheduleMicrotask(() {
            port.sendPort.send(
              '{"event":"closed","code":"host_key_mismatch","error":"ssh: host key mismatch"}',
            );
          });
          return '{"id":5}';
        },
      );
      final repo = NativeSshSftpRepository(
        backend,
        dartApi: nullptr,
        createReceivePort: () => port = ReceivePort(),
      );

      await expectLater(
        repo.connect(nodeTarget),
        throwsA(
          isA<AppFailure>().having(
            (e) => '${e.cause}',
            'cause',
            contains('host key mismatch'),
          ),
        ),
      );
      expect(backend.closes, [5]);
    });
  });

  group('NativeSshSftpSession ops & transfers', () {
    test('list, stat (including null on missing/denied/failure), resolve, read, mkdir, rename, delete', () async {
      final backend = FakeTunnSshBackend(
        onSftpOp: (sftpId, op) {
          switch (op['op']) {
            case 'list':
              return jsonEncode({
                'entries': [
                  {
                    'name': 'dir',
                    'path': '/home/dev/dir',
                    'kind': 'directory',
                    'size': 4096,
                    'modified_ms': 1700000000000,
                    'permissions': 0x1ed,
                  },
                  {
                    'name': 'a.txt',
                    'path': '/home/dev/a.txt',
                    'kind': 'file',
                    'size': 5,
                    'permissions': 0x1a4,
                  },
                ],
              });
            case 'stat':
              final path = op['path'];
              if (path == '/missing') {
                return '{"error":"no such file","code":"no_such_file"}';
              }
              if (path == '/denied') {
                return '{"error":"permission denied","code":"permission_denied"}';
              }
              if (path == '/broken') {
                return '{"error":"failure","code":"sftp_failure"}';
              }
              if (path == '/boom') {
                return '{"error":"closed","code":"session_closed"}';
              }
              return jsonEncode({
                'entry': {
                  'name': 'a.txt',
                  'path': '/home/dev/a.txt',
                  'kind': 'file',
                  'size': 5,
                  'permissions': 0x1a4,
                },
              });
            case 'resolve':
              return '{"path":"/home/dev"}';
            case 'read':
              return jsonEncode({'data_b64': base64Encode(utf8.encode('hello'))});
            default:
              return '{"ok":true}';
          }
        },
      );
      final session = NativeSshSftpSession(
        backend: backend,
        sftpId: 15,
        dartApi: nullptr,
      );
      addTearDown(session.close);

      final entries = await session.list('/home/dev');
      expect(entries, hasLength(2));
      expect(entries[0].isDirectory, isTrue);
      expect(entries[0].permissions, 0x1ed);
      expect(entries[1].name, 'a.txt');

      expect((await session.stat('/home/dev/a.txt'))?.size, 5);
      expect(await session.stat('/missing'), isNull);
      expect(await session.stat('/denied'), isNull);
      expect(await session.stat('/broken'), isNull);
      await expectLater(
        session.stat('/boom'),
        throwsA(isA<TunnSshException>().having((e) => e.code, 'code', 'session_closed')),
      );

      expect(await session.resolve('.'), '/home/dev');

      int? progressRead;
      final content = await session.read(
        '/home/dev/a.txt',
        onProgress: (r, _) => progressRead = r,
      );
      expect(utf8.decode(content), 'hello');
      expect(progressRead, 5);

      await session.makeDirectory('/home/dev/new');
      await session.rename('/a', '/b');
      await session.delete(entries[0]);
      await session.delete(entries[1]);

      expect(
        backend.sftpOps.where((c) => c.op['op'] == 'delete').map((c) => c.op['is_dir']),
        [true, false],
      );
    });

    test('read sends max_bytes only when non-null and maps too_large to SftpFileTooLargeException', () async {
      final backend = FakeTunnSshBackend(
        onSftpOp: (sftpId, op) {
          if (op['op'] == 'read') {
            switch (op['path']) {
              case '/too-large.bin':
                return '{"error":"file exceeds max_bytes","code":"too_large","bytes_read":2048,"max_bytes":1024}';
              case '/too-large-no-max.bin':
                return '{"error":"file exceeds max_bytes","code":"too_large","bytes_read":512}';
              default:
                return jsonEncode({'data_b64': base64Encode(utf8.encode('ok'))});
            }
          }
          return '{"ok":true}';
        },
      );
      final session = NativeSshSftpSession(
        backend: backend,
        sftpId: 16,
        dartApi: nullptr,
      );
      addTearDown(session.close);

      // Omitted maxBytes -> no max_bytes key in payload.
      expect(utf8.decode(await session.read('/unbounded.txt')), 'ok');
      final unboundedOp = backend.sftpOps.last.op;
      expect(unboundedOp, {'op': 'read', 'path': '/unbounded.txt'});
      expect(unboundedOp.containsKey('max_bytes'), isFalse);

      // Non-null maxBytes -> max_bytes included in payload.
      expect(
        utf8.decode(await session.read('/bounded.txt', maxBytes: 1024)),
        'ok',
      );
      expect(backend.sftpOps.last.op, {
        'op': 'read',
        'path': '/bounded.txt',
        'max_bytes': 1024,
      });

      // too_large error -> SftpFileTooLargeException with bytesRead & maxBytes.
      await expectLater(
        session.read('/too-large.bin', maxBytes: 1024),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', 2048)
              .having((e) => e.maxBytes, 'maxBytes', 1024),
        ),
      );
      expect(backend.sftpOps.last.op, {
        'op': 'read',
        'path': '/too-large.bin',
        'max_bytes': 1024,
      });

      // Fallback to caller maxBytes when error reply omits max_bytes.
      await expectLater(
        session.read('/too-large-no-max.bin', maxBytes: 256),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', 512)
              .having((e) => e.maxBytes, 'maxBytes', 256),
        ),
      );
    });

    test('readToFile streams progress, handles too_large and cancellation', () async {
      late ReceivePort progressPort;
      var nextTransfer = 0;
      var mode = 'ok';
      final backend = FakeTunnSshBackend(
        onSftpTransfer: (sftpId, req, portId, dartApi) {
          final tid = ++nextTransfer;
          scheduleMicrotask(() {
            if (mode == 'ok') {
              progressPort.sendPort.send('{"event":"progress","bytes":100,"total":200}');
              progressPort.sendPort.send('{"event":"done","bytes":200}');
            } else if (mode == 'too_large') {
              progressPort.sendPort.send(
                '{"event":"error","code":"too_large","error":"too big","bytes_read":300,"max_bytes":256}',
              );
            } else if (mode == 'cancel_mid') {
              progressPort.sendPort.send('{"event":"progress","bytes":50,"total":200}');
            }
          });
          return '{"transfer_id":$tid}';
        },
        onSftpCancel: (tid) {
          scheduleMicrotask(() {
            progressPort.sendPort.send(
              '{"event":"error","code":"cancelled","error":"canceled"}',
            );
          });
        },
      );
      final session = NativeSshSftpSession(
        backend: backend,
        sftpId: 20,
        dartApi: nullptr,
        createReceivePort: () => progressPort = ReceivePort(),
      );
      addTearDown(session.close);

      final progress = <(int, int?)>[];
      final lateCancel = Completer<void>();
      final bytes = await session.readToFile(
        '/remote.bin',
        '/tmp/local.bin',
        maxBytes: 1024,
        onProgress: (b, t) => progress.add((b, t)),
        cancel: lateCancel.future,
      );
      expect(bytes, 200);
      expect(progress, [(100, 200)]);
      expect(backend.sftpTransfers.last.request['op'], 'download_to_file');
      expect(backend.sftpTransfers.last.request['max_bytes'], 1024);

      // Completing cancel after transfer finishes must not call sftpCancel.
      lateCancel.complete();
      await pumpEventQueue();
      expect(backend.sftpCancels, isEmpty);

      mode = 'too_large';
      await expectLater(
        session.readToFile('/big.bin', '/tmp/big.bin', maxBytes: 256),
        throwsA(
          isA<SftpFileTooLargeException>()
              .having((e) => e.bytesRead, 'bytesRead', 300)
              .having((e) => e.maxBytes, 'maxBytes', 256),
        ),
      );

      // Mid-transfer cancel invokes sftpCancel immediately.
      mode = 'cancel_mid';
      final midCancel = Completer<void>();
      await expectLater(
        session.readToFile(
          '/slow.bin',
          '/tmp/slow.bin',
          onProgress: (_, _) {
            if (!midCancel.isCompleted) midCancel.complete();
          },
          cancel: midCancel.future,
        ),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(backend.sftpCancels, [3]);

      // Pre-cancelled Future invokes sftpCancel immediately without waiting for progress.
      mode = 'cancel_pre';
      final preCancel = Completer<void>()..complete();
      await expectLater(
        session.readToFile(
          '/already-cancelled.bin',
          '/tmp/already-cancelled.bin',
          cancel: preCancel.future,
        ),
        throwsA(isA<SftpDownloadCancelledException>()),
      );
      expect(backend.sftpCancels, [3, 4]);
    });

    test('writeFile uploads local path zero-copy; write spills non-local stream to temp file and cleans up', () async {
      final tempDir = Directory.systemTemp.createTempSync('native_sftp_upload_test_');
      addTearDown(() {
        if (tempDir.existsSync()) tempDir.deleteSync(recursive: true);
      });

      late ReceivePort progressPort;
      String? capturedSpillPath;
      String? capturedSpillContent;
      final backend = FakeTunnSshBackend(
        onSftpTransfer: (sftpId, req, portId, dartApi) {
          final localPath = req['local_path']! as String;
          if (req['remote_path'] == '/remote/stream.txt') {
            capturedSpillPath = localPath;
            capturedSpillContent = File(localPath).readAsStringSync();
          }
          scheduleMicrotask(() {
            progressPort.sendPort.send('{"event":"progress","bytes":11,"total":11}');
            progressPort.sendPort.send('{"event":"done","bytes":11}');
          });
          return '{"transfer_id":1}';
        },
      );
      final session = NativeSshSftpSession(
        backend: backend,
        sftpId: 30,
        dartApi: nullptr,
        createReceivePort: () => progressPort = ReceivePort(),
        tempDirectoryProvider: () => tempDir,
      );
      addTearDown(session.close);

      // 1. Direct writeFile fast path uses exact local path.
      final sent1 = <int>[];
      await session.writeFile(
        '/remote/direct.png',
        '/var/mobile/photo.png',
        11,
        onProgress: sent1.add,
      );
      expect(backend.sftpTransfers.last.request, {
        'op': 'upload_from_file',
        'remote_path': '/remote/direct.png',
        'local_path': '/var/mobile/photo.png',
      });
      expect(sent1, [11]);

      // 2. Non-local stream spills to temp file, uploads, then deletes temp file.
      await session.write(
        '/remote/stream.txt',
        Stream.fromIterable([
          Uint8List.fromList(utf8.encode('hello ')),
          Uint8List.fromList(utf8.encode('world')),
        ]),
        11,
      );
      expect(capturedSpillPath, isNotNull);
      expect(capturedSpillContent, 'hello world');
      expect(File(capturedSpillPath!).existsSync(), isFalse);
    });

    test('TerminalUploadController uses writeFile for SftpUploadFile.local and write for non-local streams', () async {
      final localFile = File('${Directory.systemTemp.path}/tunn_upload_local_$pid.txt')
        ..writeAsStringSync('local-bytes');
      addTearDown(() {
        if (localFile.existsSync()) localFile.deleteSync();
      });

      final tempDir = Directory.systemTemp.createTempSync('tunn_upload_ctrl_test_');
      addTearDown(() {
        if (tempDir.existsSync()) tempDir.deleteSync(recursive: true);
      });

      late ReceivePort progressPort;
      final uploadedLocalPaths = <String>[];
      final backend = FakeTunnSshBackend(
        onSftpOp: (sftpId, op) {
          switch (op['op']) {
            case 'resolve':
              return '{"path":"/home/dev"}';
            case 'list':
              return '{"entries":[]}';
            default:
              return '{"ok":true}';
          }
        },
        onSftpTransfer: (sftpId, req, portId, dartApi) {
          uploadedLocalPaths.add(req['local_path']! as String);
          scheduleMicrotask(() {
            progressPort.sendPort.send('{"event":"done","bytes":11}');
          });
          return '{"transfer_id":1}';
        },
      );
      final repo = NativeSshSftpRepository(
        backend,
        dartApi: nullptr,
        createReceivePort: () => progressPort = ReceivePort(),
        tempDirectoryProvider: () => tempDir,
      );
      final ctrl = TerminalUploadController(
        host: nodeTarget,
        repository: repo,
        openSftp: () => repo.openShared(100),
      );
      addTearDown(ctrl.dispose);

      ctrl.prepare([
        SftpUploadFile.local(
          localPath: localFile.path,
          name: 'local.txt',
          size: 11,
        ),
        SftpUploadFile(
          source: () => Stream.value(utf8.encode('stream-data')),
          name: 'stream.txt',
          size: 11,
        ),
      ]);
      await ctrl.uploadAll();

      expect(ctrl.phase, TerminalUploadPhase.success);
      expect(uploadedLocalPaths, hasLength(2));
      expect(uploadedLocalPaths[0], localFile.path);
      expect(uploadedLocalPaths[1], startsWith(tempDir.path));
      expect(File(uploadedLocalPaths[1]).existsSync(), isFalse);
      // Shared SFTP closed cleanly without closing parent session 100.
      expect(backend.sftpCloses, [1]);
      expect(backend.closes, isEmpty);
    });
  });
}

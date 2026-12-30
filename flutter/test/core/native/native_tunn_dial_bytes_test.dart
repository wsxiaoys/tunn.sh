import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/terminal/data/native_ssh_terminal_repository.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

void main() {
  const host = RoomTarget(
    id: 'gpu',
    name: 'gpu',
    host: 'gpu.tunn',
    port: 22,
    privateKey: testEd25519PrivateKeyPem,
    hostKey: testEd25519PublicKeyOpenSsh,
  );

  group('NativeSshTerminalRepository ReceivePort byte path', () {
    test(
      'yields non-empty Uint8List stdout chunks in order, skips empty chunks, and decodes stderr',
      () async {
        late ReceivePort port;
        final backend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              port.sendPort.send('{"event":"ready","initial_tab_accepted":false}');
            });
            return '{"id":1}';
          },
        );
        final repo = NativeSshTerminalRepository(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final session = await repo.connect(host, columns: 80, rows: 24);
        addTearDown(session.close);

        final received = <Uint8List>[];
        final twoChunks = Completer<void>();
        final sub = session.stdout.listen((chunk) {
          received.add(Uint8List.fromList(chunk));
          if (received.length == 2 && !twoChunks.isCompleted) {
            twoChunks.complete();
          }
        });
        addTearDown(sub.cancel);

        final stderrChunks = <String>[];
        final gotStderr = Completer<void>();
        final errSub = session.stderr.listen((chunk) {
          stderrChunks.add(utf8.decode(chunk));
          if (!gotStderr.isCompleted) gotStderr.complete();
        });
        addTearDown(errSub.cancel);

        final first = Uint8List.fromList([0x00, 0x01, 0x7f, 0xff]);
        final empty = Uint8List(0);
        final second = Uint8List.fromList([0x10, 0x20, 0x30]);

        port.sendPort.send(first);
        port.sendPort.send(empty);
        port.sendPort.send(second);
        port.sendPort.send(
          jsonEncode({
            'event': 'stderr',
            'data_b64': base64Encode(utf8.encode('warn\n')),
          }),
        );

        await twoChunks.future.timeout(const Duration(seconds: 2));
        await gotStderr.future.timeout(const Duration(seconds: 2));
        await Future<void>.delayed(const Duration(milliseconds: 20));
        await pumpEventQueue();

        expect(received, [first, second]);
        expect(stderrChunks, ['warn\n']);
      },
    );

    test(
      'drops Uint8List chunks pushed after the session closes remotely',
      () async {
        late ReceivePort port;
        final backend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              port.sendPort.send('{"event":"ready"}');
            });
            return '{"id":2}';
          },
        );
        final repo = NativeSshTerminalRepository(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final session = await repo.connect(host, columns: 80, rows: 24);
        addTearDown(session.close);

        final received = <Uint8List>[];
        final streamDone = Completer<void>();
        final sub = session.stdout.listen(
          (chunk) => received.add(Uint8List.fromList(chunk)),
          onDone: () {
            if (!streamDone.isCompleted) streamDone.complete();
          },
        );
        addTearDown(sub.cancel);

        final beforeClose = Uint8List.fromList([0x01, 0x02, 0x03]);
        final afterClose = Uint8List.fromList([0xde, 0xad, 0xbe, 0xef]);

        port.sendPort.send(beforeClose);
        port.sendPort.send('{"event":"closed"}');
        port.sendPort.send(afterClose);

        await session.done.timeout(const Duration(seconds: 2));
        await streamDone.future.timeout(const Duration(seconds: 2));
        await Future<void>.delayed(const Duration(milliseconds: 20));
        await pumpEventQueue();

        expect(received, [beforeClose]);
      },
    );

    test(
      'drops Uint8List chunks pushed after local close',
      () async {
        late ReceivePort port;
        final backend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              port.sendPort.send('{"event":"ready"}');
            });
            return '{"id":3}';
          },
        );
        final repo = NativeSshTerminalRepository(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final session = await repo.connect(host, columns: 80, rows: 24);

        final received = <Uint8List>[];
        final gotFirst = Completer<void>();
        final sub = session.stdout.listen((chunk) {
          received.add(Uint8List.fromList(chunk));
          if (!gotFirst.isCompleted) gotFirst.complete();
        });
        addTearDown(sub.cancel);

        final beforeClose = Uint8List.fromList([0xaa, 0xbb]);
        port.sendPort.send(beforeClose);
        await gotFirst.future.timeout(const Duration(seconds: 2));

        await session.close();
        port.sendPort.send(Uint8List.fromList([0xcc, 0xdd]));

        await Future<void>.delayed(const Duration(milliseconds: 20));
        await pumpEventQueue();

        expect(received, [beforeClose]);
        expect(backend.closes, [3]);
      },
    );
  });
}

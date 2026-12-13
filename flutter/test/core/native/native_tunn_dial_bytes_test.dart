import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';

import '../../support/core_doubles.dart';

void main() {
  const target = TunnDialTarget(
    relay: 'tunn.sh',
    relayPort: 22,
    target: 'gpu.tunn',
  );

  group('NativeTunnDial ReceivePort byte path', () {
    test(
      'yields non-empty Uint8List chunks in order and skips empty chunks',
      () async {
        late ReceivePort port;
        final backend = FakeTunnDialBackend('{"id":1}');
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket = await dial.connect(
          target,
          keyPem: 'KEY',
          timeout: const Duration(seconds: 5),
        );
        addTearDown(socket.close);

        final received = <Uint8List>[];
        final twoChunks = Completer<void>();
        final sub = socket.stream.listen((chunk) {
          received.add(chunk);
          if (received.length == 2 && !twoChunks.isCompleted) {
            twoChunks.complete();
          }
        });
        addTearDown(sub.cancel);

        final first = Uint8List.fromList([0x00, 0x01, 0x7f, 0xff]);
        final empty = Uint8List(0);
        final second = Uint8List.fromList([0x10, 0x20, 0x30]);

        port.sendPort.send(first);
        port.sendPort.send(empty);
        port.sendPort.send(second);

        await twoChunks.future.timeout(const Duration(seconds: 2));
        // Flush the real event loop so any stray empty chunk would surface.
        await Future<void>.delayed(const Duration(milliseconds: 20));
        await pumpEventQueue();

        expect(received, [first, second]);
      },
    );

    test(
      'drops Uint8List chunks pushed after the session closes remotely',
      () async {
        late ReceivePort port;
        final backend = FakeTunnDialBackend('{"id":2}');
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket = await dial.connect(
          target,
          keyPem: 'KEY',
          timeout: const Duration(seconds: 5),
        );
        addTearDown(socket.close);

        final received = <Uint8List>[];
        final streamDone = Completer<void>();
        final sub = socket.stream.listen(
          received.add,
          onDone: () {
            if (!streamDone.isCompleted) {
              streamDone.complete();
            }
          },
        );
        addTearDown(sub.cancel);

        final beforeClose = Uint8List.fromList([0x01, 0x02, 0x03]);
        final afterClose = Uint8List.fromList([0xde, 0xad, 0xbe, 0xef]);

        port.sendPort.send(beforeClose);
        port.sendPort.send('{"event":"closed"}');
        port.sendPort.send(afterClose);

        await socket.done.timeout(const Duration(seconds: 2));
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
        final backend = FakeTunnDialBackend('{"id":3}');
        final dial = NativeTunnDial(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            port = ReceivePort();
            return port;
          },
        );

        final socket = await dial.connect(
          target,
          keyPem: 'KEY',
          timeout: const Duration(seconds: 5),
        );

        final received = <Uint8List>[];
        final gotFirst = Completer<void>();
        final sub = socket.stream.listen((chunk) {
          received.add(chunk);
          if (!gotFirst.isCompleted) {
            gotFirst.complete();
          }
        });
        addTearDown(sub.cancel);

        final beforeClose = Uint8List.fromList([0xaa, 0xbb]);
        port.sendPort.send(beforeClose);
        await gotFirst.future.timeout(const Duration(seconds: 2));

        await socket.close();
        port.sendPort.send(Uint8List.fromList([0xcc, 0xdd]));

        await Future<void>.delayed(const Duration(milliseconds: 20));
        await pumpEventQueue();

        expect(received, [beforeClose]);
        expect(backend.stops, [3]);
      },
    );
  });
}

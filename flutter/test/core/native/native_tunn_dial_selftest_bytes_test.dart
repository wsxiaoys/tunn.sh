import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:flutter_test/flutter_test.dart';

import '../../support/native_test_helpers.dart';

typedef _SelftestPostBytesNative =
    Int Function(
      Pointer<Void> dartApi,
      Int64 port,
      Pointer<Uint8> data,
      IntPtr length,
    );
typedef _SelftestPostBytesDart =
    int Function(
      Pointer<Void> dartApi,
      int port,
      Pointer<Uint8> data,
      int length,
    );

void main() {
  _SelftestPostBytesDart? openSelftestPostBytes() {
    final libPath = requireOrSkipBuiltLibtunnSelftest();
    if (libPath == null) {
      return null;
    }
    final lib = DynamicLibrary.open(libPath);
    return lib.lookupFunction<_SelftestPostBytesNative, _SelftestPostBytesDart>(
      'tunn_dart_selftest_post_bytes',
    );
  }

  Future<void> postAndVerify(
    _SelftestPostBytesDart postBytes,
    Uint8List payload,
  ) async {
    final receivePort = ReceivePort();
    addTearDown(receivePort.close);

    final firstMessage = Completer<Object?>();
    final sub = receivePort.listen((message) {
      if (!firstMessage.isCompleted) {
        firstMessage.complete(message);
      }
    });
    addTearDown(sub.cancel);

    final nativeBuf = calloc<Uint8>(payload.length);
    try {
      nativeBuf.asTypedList(payload.length).setAll(0, payload);
      final rc = postBytes(
        NativeApi.initializeApiDLData,
        receivePort.sendPort.nativePort,
        nativeBuf,
        payload.length,
      );
      // Poison the caller buffer immediately so any non-copying post fails.
      nativeBuf.asTypedList(payload.length).fillRange(0, payload.length, 0xa5);
      expect(rc, 1);
    } finally {
      calloc.free(nativeBuf);
    }

    final received = await firstMessage.future.timeout(
      const Duration(seconds: 5),
    );

    // Induce GC churn and wait before comparing so a Dart_PostCObject call that
    // failed to copy synchronously would show corruption rather than passing by
    // luck.
    final churn = <Uint8List>[
      for (var i = 0; i < 64; i++)
        Uint8List(64 * 1024)..fillRange(0, 64 * 1024, i & 0xff),
    ];
    expect(churn.length, 64);
    await Future<void>.delayed(const Duration(milliseconds: 50));
    await pumpEventQueue();

    expect(received, isA<Uint8List>());
    expect(received as Uint8List, orderedEquals(payload));
  }

  group('libtunn Dart DL selftest byte path', () {
    test('posts a short payload as Uint8List to a real ReceivePort', () async {
      final postBytes = openSelftestPostBytes();
      if (postBytes == null) {
        return;
      }

      final payload = Uint8List.fromList('hello tunn.sh'.codeUnits);
      await postAndVerify(postBytes, payload);
    });

    test(
      'posts a >64 KiB payload as Uint8List to a real ReceivePort',
      () async {
        final postBytes = openSelftestPostBytes();
        if (postBytes == null) {
          return;
        }

        const size = 70 * 1024 + 13;
        final payload = Uint8List(size);
        for (var i = 0; i < size; i++) {
          payload[i] = ((i * 31) ^ (i >> 8)) & 0xff;
        }
        await postAndVerify(postBytes, payload);
      },
    );

    test(
      'posts a payload containing 0x00 and 0xFF as Uint8List to a real ReceivePort',
      () async {
        final postBytes = openSelftestPostBytes();
        if (postBytes == null) {
          return;
        }

        final payload = Uint8List.fromList(<int>[
          0x00,
          0xff,
          0x00,
          0x01,
          0x7f,
          0x80,
          0xfe,
          0xff,
          0x00,
          0x42,
          0xff,
          0x00,
        ]);
        await postAndVerify(postBytes, payload);
      },
    );
  });
}

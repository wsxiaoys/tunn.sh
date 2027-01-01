import 'dart:ffi';
import 'dart:io';
import 'dart:typed_data';

import 'package:ffi/ffi.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/features/room/data/native_dial_probe.dart';

import '../../support/native_test_helpers.dart';
import '../../support/test_ssh_key.dart';

void main() {
  group('consumeNativeUtf8', () {
    test('returns emptyError without calling free when ptr is nullptr', () {
      var freed = false;
      final result = consumeNativeUtf8(
        nullptr,
        (_) => freed = true,
        emptyError: '{"error":"empty"}',
      );
      expect(result, '{"error":"empty"}');
      expect(freed, isFalse);
    });

    test('copies UTF-8 string and frees the pointer', () {
      final ptr = '{"ok":true}'.toNativeUtf8();
      Pointer<Utf8>? freedPtr;
      final result = consumeNativeUtf8(
        ptr,
        (p) {
          freedPtr = p;
          malloc.free(p);
        },
        emptyError: '{"error":"empty"}',
      );
      expect(result, '{"ok":true}');
      expect(freedPtr, ptr);
    });

    test('still frees the pointer when toDartString throws FormatException',
        () {
      // Invalid UTF-8 sequence (0xFF 0xFE) terminated by NUL.
      final raw = malloc.allocate<Uint8>(3);
      raw[0] = 0xFF;
      raw[1] = 0xFE;
      raw[2] = 0x00;
      final ptr = raw.cast<Utf8>();
      Pointer<Utf8>? freedPtr;

      expect(
        () => consumeNativeUtf8(
          ptr,
          (p) {
            freedPtr = p;
            malloc.free(p);
          },
          emptyError: '{"error":"empty"}',
        ),
        throwsA(isA<FormatException>()),
      );
      expect(freedPtr, ptr);
    });
  });

  group('TunnNativeLibrary.tryLoad', () {
    test('iOS consults processLibrary exactly once and returns null when '
        'symbols are absent', () {
      var calls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () {
          calls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(calls, 1);
      expect(native, isNull);
    });

    test('iOS returns null when processLibrary throws', () {
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        environment: const {},
        processLibrary: () => throw StateError('no process image'),
      );
      expect(native, isNull);
    });

    test('iOS falls through a missing overridePath to processLibrary', () {
      var calls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        overridePath: '/nonexistent/libtunn.dylib',
        environment: const {},
        openLibrary: (_) => throw ArgumentError('missing dylib'),
        processLibrary: () {
          calls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(calls, 1);
      expect(native, isNull);
    });

    test('non-iOS host does not consult processLibrary', () {
      var processCalls = 0;
      final attemptedPaths = <String>[];
      final native = TunnNativeLibrary.tryLoad(
        isIOS: false,
        overridePath: '/nonexistent/libtunn.dylib',
        environment: const {},
        openLibrary: (path) {
          attemptedPaths.add(path);
          throw ArgumentError('missing dylib: $path');
        },
        processLibrary: () {
          processCalls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(native, isNull);
      expect(processCalls, 0);
      expect(attemptedPaths.first, '/nonexistent/libtunn.dylib');
    });

    test('explicit overridePath takes precedence over iOS processLibrary when '
        'valid', () {
      final existingDylib = requireOrSkipBuiltLibtunnDylib();
      if (existingDylib == null) {
        return;
      }

      var processCalls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        overridePath: existingDylib,
        environment: const {},
        processLibrary: () {
          processCalls++;
          return DynamicLibrary.process();
        },
      );
      expect(native, isNotNull);
      expect(native!.dial, isNotNull);
      expect(native.ssh, isNotNull);
      expect(native.socks, isNotNull);
      expect(processCalls, 0);
      expect(native.dial!.resetRelay(), contains('"ok":true'));
      expect(
        native.dial!.setNetworkInterfaces(
          '[{"name":"rmnet0","addrs":["2001:db8:c0de::1/64"],"is_default":true,"is_up":true,"is_loopback":false,"is_point_to_point":false}]',
        ),
        isTrue,
      );
      expect(native.dial!.setNetworkNat64Prefix('64:ff9b::/96'), isTrue);
      expect(native.dial!.setNetworkNat64Prefix(null), isTrue);
      expect(native.dial!.setNetworkNat64Prefix(''), isTrue);
      expect(native.dial!.setNetworkNat64Prefix('not-a-valid-prefix'), isFalse);
      expect(native.dial!.setNetworkInterfaces(''), isTrue);
      // Probe is void and strictly non-blocking for both 0 (all) and unknown IDs.
      native.ssh!.probe(0);
      native.ssh!.probe(999999);
      expect(
        native.ssh!.write(999999, Uint8List.fromList([1, 2, 3])),
        -1,
      );
      expect(
        native.ssh!.connect(
          requestJson: '{}',
          dartPort: 0,
          dartApi: NativeApi.initializeApiDLData,
        ),
        contains('"error"'),
      );
      expect(native.socks!.reset('127.0.0.1:0'), contains('"error"'));
    });

    test(
      'NativeDialProbe pushes closed event over real Dart_PostCObject when dialing an unreachable loopback relay',
      () async {
        final existingDylib = requireOrSkipBuiltLibtunnDylib();
        if (existingDylib == null) {
          return;
        }

        final native = TunnNativeLibrary.tryLoad(
          isIOS: false,
          overridePath: existingDylib,
          environment: const {},
        );
        expect(native, isNotNull);
        expect(native!.ssh, isNotNull);

        final keyPem = const TestSshKeyService().generateEd25519().privateKeyPem;
        final probe = NativeDialProbe(native.ssh!);
        final session = await probe.connect(
          relayHost: '127.0.0.1',
          relayPort: 1,
          targetNode: 'gpu.tunn',
          keyPem: keyPem,
          timeout: const Duration(seconds: 5),
        );
        addTearDown(session.close);

        await session.done.timeout(const Duration(seconds: 10));
        expect(session.closeError, isNotNull);
        expect(session.closeError, isNotEmpty);
      },
    );
  });

  group('openTunnDylib', () {
    test('probes overridePath, then TUNN_DIAL_LIB, then iOS processLibrary',
        () {
      final attempted = <String>[];
      var processCalls = 0;
      final result = openTunnDylib<Object>(
        (lib, free) => Object(),
        overridePath: '/explicit/override.dylib',
        environment: const {'TUNN_DIAL_LIB': '/env/libtunn.dylib'},
        isIOS: true,
        openLibrary: (path) {
          attempted.add(path);
          throw ArgumentError('missing: $path');
        },
        processLibrary: () {
          processCalls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(result, isNull);
      expect(attempted, ['/explicit/override.dylib', '/env/libtunn.dylib']);
      expect(processCalls, 1);
    });

    test('ignores empty overridePath and empty TUNN_DIAL_LIB', () {
      final attempted = <String>[];
      var processCalls = 0;
      final result = openTunnDylib<Object>(
        (lib, free) => Object(),
        overridePath: '',
        environment: const {'TUNN_DIAL_LIB': ''},
        isIOS: true,
        openLibrary: (path) {
          attempted.add(path);
          throw ArgumentError('missing: $path');
        },
        processLibrary: () {
          processCalls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(result, isNull);
      expect(attempted, isEmpty);
      expect(processCalls, 1);
    });

    test('Android probes libtunn.so and skips macOS dylib candidates', () {
      final attempted = <String>[];
      var processCalls = 0;
      final result = openTunnDylib<Object>(
        (lib, free) => Object(),
        environment: const {},
        isIOS: false,
        isAndroid: true,
        openLibrary: (path) {
          attempted.add(path);
          throw ArgumentError('missing: $path');
        },
        processLibrary: () {
          processCalls++;
          return libraryWithoutTunnSymbols();
        },
      );
      expect(result, isNull);
      expect(attempted, ['libtunn.so']);
      expect(processCalls, 0);
    });

    test('returns null when bind returns null for every candidate and falls '
        'through when an earlier candidate declines', () {
      final existingDylib = requireOrSkipBuiltLibtunnDylib();
      if (existingDylib == null) {
        return;
      }

      var nullBindCalls = 0;
      final allNull = openTunnDylib<String>(
        (lib, free) {
          nullBindCalls++;
          return null;
        },
        overridePath: existingDylib,
        environment: const {},
        isIOS: true,
        processLibrary: libraryWithoutTunnSymbols,
      );
      expect(allNull, isNull);
      expect(nullBindCalls, 1);

      var fallthroughBindCalls = 0;
      final secondWins = openTunnDylib<String>(
        (lib, free) {
          fallthroughBindCalls++;
          return fallthroughBindCalls == 1 ? null : 'bound-on-second';
        },
        overridePath: existingDylib,
        environment: {'TUNN_DIAL_LIB': existingDylib},
        isIOS: true,
        processLibrary: libraryWithoutTunnSymbols,
      );
      expect(fallthroughBindCalls, 2);
      expect(secondWins, 'bound-on-second');
    });

    test('logs diagnostic messages for failed candidates while falling through '
        'to subsequent candidates', () {
      final logs = <String>[];
      final attempted = <String>[];
      var processCalls = 0;

      final result = openTunnDylib<Object>(
        (lib, free) => Object(),
        overridePath: '/bad/override.dylib',
        environment: const {'TUNN_DIAL_LIB': '/bad/env.dylib'},
        isIOS: true,
        openLibrary: (path) {
          attempted.add(path);
          throw ArgumentError('cannot open $path');
        },
        processLibrary: () {
          processCalls++;
          return libraryWithoutTunnSymbols();
        },
        onLog: logs.add,
      );

      expect(result, isNull);
      expect(attempted, ['/bad/override.dylib', '/bad/env.dylib']);
      expect(processCalls, 1);
      expect(logs, hasLength(3));
      expect(logs[0], contains('/bad/override.dylib'));
      expect(logs[0], contains('cannot open /bad/override.dylib'));
      expect(logs[1], contains('/bad/env.dylib'));
      expect(logs[1], contains('cannot open /bad/env.dylib'));
      expect(logs[2], contains('DynamicLibrary.process'));
    });

    test(
      'macOS probes TUNN_DIAL_LIB, @rpath, ../Frameworks, then cwd/macos/Frameworks (matching Swift)',
      () {
        final attempted = <String>[];
        final result = openTunnDylib<Object>(
          (lib, free) => Object(),
          environment: const {'TUNN_DIAL_LIB': '/env/libtunn.dylib'},
          isIOS: false,
          isAndroid: false,
          openLibrary: (path) {
            attempted.add(path);
            throw ArgumentError('missing: $path');
          },
        );
        final execDir = File(Platform.resolvedExecutable).parent.path;
        expect(result, isNull);
        expect(attempted, [
          '/env/libtunn.dylib',
          '@rpath/libtunn.dylib',
          '$execDir/../Frameworks/libtunn.dylib',
          '${Directory.current.path}/macos/Frameworks/libtunn.dylib',
        ]);
      },
    );
  });
}

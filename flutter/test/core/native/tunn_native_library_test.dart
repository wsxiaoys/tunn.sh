import 'dart:ffi';
import 'dart:io';

import 'package:conduit/core/native/tunn_native_library.dart';
import 'package:ffi/ffi.dart';
import 'package:flutter_test/flutter_test.dart';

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
  });

  group('TunnNativeLibrary.tryLoad', () {
    test('iOS consults processLibrary exactly once and returns null when '
        'symbols are absent', () {
      var calls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        processLibrary: () {
          calls++;
          return DynamicLibrary.process();
        },
      );
      expect(calls, 1);
      expect(native, isNull);
    });

    test('iOS returns null when processLibrary throws', () {
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        processLibrary: () => throw StateError('no process image'),
      );
      expect(native, isNull);
    });

    test('iOS falls through a missing overridePath to processLibrary', () {
      var calls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        overridePath: '/nonexistent/libtunn.dylib',
        processLibrary: () {
          calls++;
          return DynamicLibrary.process();
        },
      );
      expect(calls, 1);
      expect(native, isNull);
    });

    test('non-iOS host does not consult processLibrary', () {
      var calls = 0;
      TunnNativeLibrary.tryLoad(
        isIOS: false,
        overridePath: '/nonexistent/libtunn.dylib',
        processLibrary: () {
          calls++;
          return DynamicLibrary.process();
        },
      );
      expect(calls, 0);
    });

    test('explicit overridePath takes precedence over iOS processLibrary when '
        'valid', () {
      final candidates = <String>[
        if (Platform.environment['TUNN_DIAL_LIB'] case final env?
            when env.isNotEmpty)
          env,
        '${Directory.current.path}/macos/Frameworks/libtunn.dylib',
      ];
      String? existingDylib;
      for (final path in candidates) {
        if (File(path).existsSync()) {
          existingDylib = path;
          break;
        }
      }
      if (existingDylib == null) {
        return;
      }

      var processCalls = 0;
      final native = TunnNativeLibrary.tryLoad(
        isIOS: true,
        overridePath: existingDylib,
        processLibrary: () {
          processCalls++;
          return DynamicLibrary.process();
        },
      );
      expect(native, isNotNull);
      expect(native!.dial, isNotNull);
      expect(native.socks, isNotNull);
      expect(processCalls, 0);
      expect(native.dial!.resetRelay(), contains('"ok":true'));
      expect(native.socks!.reset('127.0.0.1:0'), contains('"error"'));
    });
  });

  group('openTunnDylib', () {
    test('returns null when bind returns null for every candidate', () {
      var processCalls = 0;
      final result = openTunnDylib<Object>(
        (lib, free) => null,
        isIOS: true,
        processLibrary: () {
          processCalls++;
          return DynamicLibrary.process();
        },
      );
      expect(processCalls, 1);
      expect(result, isNull);
    });
  });
}

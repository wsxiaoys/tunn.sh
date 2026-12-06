import 'dart:ffi';
import 'dart:io';

import 'package:conduit/core/native/tunn_native_library.dart';
import 'package:ffi/ffi.dart';
import 'package:flutter_test/flutter_test.dart';

/// Returns a [DynamicLibrary] handle guaranteed not to export `tunn_*` symbols,
/// even if another test in the same process already `dlopen`ed `libtunn.dylib`
/// into the global symbol namespace.
DynamicLibrary _libraryWithoutTunnSymbols() {
  if (Platform.isMacOS) {
    return DynamicLibrary.open('/usr/lib/libSystem.B.dylib');
  }
  if (Platform.isLinux) {
    return DynamicLibrary.open('libc.so.6');
  }
  return DynamicLibrary.executable();
}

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
        environment: const {},
        processLibrary: () {
          calls++;
          return _libraryWithoutTunnSymbols();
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
          return _libraryWithoutTunnSymbols();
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
          return _libraryWithoutTunnSymbols();
        },
      );
      expect(native, isNull);
      expect(processCalls, 0);
      expect(attemptedPaths.first, '/nonexistent/libtunn.dylib');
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
        environment: const {},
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
        environment: const {},
        processLibrary: () {
          processCalls++;
          return _libraryWithoutTunnSymbols();
        },
      );
      expect(processCalls, 1);
      expect(result, isNull);
    });
  });
}

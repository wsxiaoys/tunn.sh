import 'dart:ffi';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';

/// Returns a [DynamicLibrary] handle guaranteed not to export `tunn_*` symbols,
/// even if another test in the same process already `dlopen`ed `libtunn.dylib`
/// into the global symbol namespace.
DynamicLibrary libraryWithoutTunnSymbols() {
  if (Platform.isMacOS) {
    return DynamicLibrary.open('/usr/lib/libSystem.B.dylib');
  }
  if (Platform.isLinux) {
    try {
      return DynamicLibrary.open('libc.so.6');
    } catch (_) {
      return DynamicLibrary.executable();
    }
  }
  return DynamicLibrary.executable();
}

List<String> _libtunnDylibCandidates() => <String>[
  if (Platform.environment['TUNN_DIAL_LIB'] case final env?
      when env.isNotEmpty)
    env,
  '${Directory.current.path}/macos/Frameworks/libtunn.dylib',
];

/// Locates an existing built `libtunn` shared library on disk (from
/// `TUNN_DIAL_LIB` or the local macOS Frameworks build output), or returns
/// `null` when absent.
String? findBuiltLibtunnDylib() {
  for (final path in _libtunnDylibCandidates()) {
    if (File(path).existsSync()) {
      return path;
    }
  }
  return null;
}

/// Returns the path to a built `libtunn` shared library on disk, or handles its
/// absence: when `TUNN_REQUIRE_NATIVE_LIB=1` is set, fails the test with a
/// message listing the searched candidates; otherwise marks the test skipped
/// and returns `null`.
String? requireOrSkipBuiltLibtunnDylib() {
  final existing = findBuiltLibtunnDylib();
  if (existing != null) {
    return existing;
  }
  if (Platform.environment['TUNN_REQUIRE_NATIVE_LIB'] == '1') {
    final candidates = _libtunnDylibCandidates().join(', ');
    fail(
      'TUNN_REQUIRE_NATIVE_LIB=1 is set, but no built libtunn shared library '
      'was found (checked: $candidates).',
    );
  }
  markTestSkipped('libtunn is not built in this environment');
  return null;
}

List<String> _libtunnSelftestCandidates() => <String>[
  if (Platform.environment['TUNN_DIAL_SELFTEST_LIB'] case final env?
      when env.isNotEmpty)
    env,
  '${Directory.current.path}/../bin/libtunn_selftest.so',
];

/// Locates an existing built test-only `libtunn_selftest.so` shared library on
/// disk (from `TUNN_DIAL_SELFTEST_LIB` or `../bin/libtunn_selftest.so`), or
/// returns `null` when absent.
String? findBuiltLibtunnSelftest() {
  for (final path in _libtunnSelftestCandidates()) {
    if (File(path).existsSync()) {
      return path;
    }
  }
  return null;
}

/// Returns the path to a built test-only `libtunn_selftest.so` shared library
/// on disk, or handles its absence: when `TUNN_REQUIRE_NATIVE_LIB=1` is set,
/// fails the test with a message listing the searched candidates; otherwise
/// marks the test skipped and returns `null`.
String? requireOrSkipBuiltLibtunnSelftest() {
  final existing = findBuiltLibtunnSelftest();
  if (existing != null) {
    return existing;
  }
  if (Platform.environment['TUNN_REQUIRE_NATIVE_LIB'] == '1') {
    final candidates = _libtunnSelftestCandidates().join(', ');
    fail(
      'TUNN_REQUIRE_NATIVE_LIB=1 is set, but no built libtunn_selftest shared '
      'library was found (checked: $candidates).',
    );
  }
  markTestSkipped('libtunn_selftest is not built in this environment');
  return null;
}

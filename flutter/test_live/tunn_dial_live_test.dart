import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';
import 'package:tunn_app/features/room/data/native_dial_probe.dart';

/// An opt-in end-to-end check that the embedded Go `libtunn` engine, driven
/// through dart:ffi, establishes a probe transport session to a real room node.
///
/// Run it on a machine that both (a) has `libtunn` built (`make dial-lib`) and
/// (b) holds an SSH key enrolled in the room:
///
///   TUNN_DIAL_LIVE=1 flutter test test_live/tunn_dial_live_test.dart
void main() {
  final enabled = Platform.environment['TUNN_DIAL_LIVE'] == '1';

  test(
    'dials a real tunn.sh node through the embedded Go engine',
    () async {
      final home = Platform.environment['HOME'] ?? '';
      final keyPath =
          Platform.environment['TUNN_DIAL_KEY'] ?? '$home/.ssh/id_rsa';
      final relay = Platform.environment['TUNN_DIAL_RELAY'] ?? 'tunn.sh';
      final node = Platform.environment['TUNN_DIAL_NODE'] ?? 'tinybox';
      final keyPem = File(keyPath).readAsStringSync();

      final library = TunnNativeLibrary.tryLoad(
        overridePath: Platform.environment['TUNN_DIAL_LIB'],
      );
      expect(library?.ssh, isNotNull, reason: 'libtunn ssh symbols not found');

      final probe = NativeDialProbe(library!.ssh!);
      final session = await probe.connect(
        relayHost: relay,
        relayPort: 22,
        targetNode: node,
        keyPem: keyPem,
        timeout: const Duration(seconds: 20),
      );
      try {
        final deadline = DateTime.now().add(const Duration(seconds: 20));
        while (session.route?.value == null &&
            DateTime.now().isBefore(deadline)) {
          await Future<void>.delayed(const Duration(milliseconds: 50));
        }
        expect(session.route?.value, isNotNull);
      } finally {
        await session.close();
      }
    },
    skip: enabled ? false : 'set TUNN_DIAL_LIVE=1 to run',
  );
}

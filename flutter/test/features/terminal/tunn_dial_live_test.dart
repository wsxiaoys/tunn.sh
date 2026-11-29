import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:conduit/features/terminal/data/native_tunn_dial.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:flutter_test/flutter_test.dart';

/// An opt-in end-to-end check that the embedded Go `dial` engine, driven
/// through dart:ffi, carries a real session to a real room node.
///
/// Run it on a machine that both (a) has `libtunn.dylib` built (see
/// `make dial-lib`) and (b) holds an SSH key enrolled in the room:
///
///   TUNN_DIAL_LIVE=1 flutter test test/features/terminal/tunn_dial_live_test.dart
///
/// TUNN_DIAL_LIB / TUNN_DIAL_KEY / TUNN_DIAL_RELAY / TUNN_DIAL_NODE override the
/// defaults (the built dylib, `~/.ssh/id_rsa`, `tunn.sh`, `tinybox`).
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

      final library = TunnDialLibrary.tryLoad(
        overridePath: Platform.environment['TUNN_DIAL_LIB'],
      );
      expect(library, isNotNull, reason: 'libtunn.dylib was not found');

      final dial = NativeTunnDial(library!);
      final socket = await dial.connect(
        TunnDialTarget(relay: relay, relayPort: 22, target: '$relay+$node'),
        keyPem: keyPem,
        timeout: const Duration(seconds: 20),
      );

      // The node's inner sshd sends its version banner the moment the direct
      // link is up, so reading it proves the whole path: Dart → Go bridge →
      // relay signaling → LAN/WAN direct (or relay) → the node.
      final firstBytes = Completer<List<int>>();
      final collected = <int>[];
      final sub = socket.stream.listen((chunk) {
        collected.addAll(chunk);
        if (!firstBytes.isCompleted) {
          firstBytes.complete(List<int>.of(collected));
        }
      });
      final banner = await firstBytes.future.timeout(const Duration(seconds: 20));
      await sub.cancel();
      await socket.close();

      final text = utf8.decode(banner, allowMalformed: true);
      expect(text, startsWith('SSH-2.0'));
    },
    skip: enabled ? false : 'set TUNN_DIAL_LIVE=1 to run',
  );
}

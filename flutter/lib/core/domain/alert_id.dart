import 'dart:convert';

import 'package:crypto/crypto.dart';

/// Derives the opaque 32-char lowercase hex alert envelope ID matching Go's
/// `proto.AlertID`:
/// `hex(sha256(roomId + "\x00" + nodeName + "\x00" + tab + "\x00" + state + "\x00" + since)[0..16])`.
String computeAlertEnvelopeId({
  required String roomId,
  required String nodeName,
  required String tab,
  required String state,
  required String since,
}) {
  final input = utf8.encode('$roomId\x00$nodeName\x00$tab\x00$state\x00$since');
  final digest = sha256.convert(input).bytes;
  final buf = StringBuffer();
  for (var i = 0; i < 16; i++) {
    buf.write(digest[i].toRadixString(16).padLeft(2, '0'));
  }
  return buf.toString();
}

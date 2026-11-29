import 'dart:convert';
import 'dart:typed_data';

/// Renders the host-key fingerprint dartssh2 hands to `onVerifyHostKey`.
///
/// dartssh2 passes the raw MD5 digest bytes; an OpenSSH-style `SHA256:…` string
/// (some builds) is passed through unchanged. This is the single formatter both
/// the terminal/SFTP client factory and the room client use, so a host pinned
/// by one path is recognised by the other.
String formatSshFingerprint(Uint8List bytes) {
  final text = utf8.decode(bytes, allowMalformed: true);
  if (text.startsWith('SHA256:')) {
    return text;
  }
  final parts = bytes.map((byte) => byte.toRadixString(16).padLeft(2, '0'));
  return 'MD5:${parts.join(':')}';
}

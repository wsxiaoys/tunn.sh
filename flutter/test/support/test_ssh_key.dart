import 'dart:convert';
import 'dart:typed_data';

import 'package:tunn_app/features/room/domain/ssh_key.dart';

/// Pre-generated Ed25519 keypair for unit and widget tests ONLY (never used in
/// production). Generated with a throwaway Go program using `crypto/ed25519`
/// and `golang.org/x/crypto/ssh` (`ssh.MarshalPrivateKey`,
/// `ssh.MarshalAuthorizedKey`, `ssh.FingerprintSHA256`).
const String testEd25519PrivateKeyPem =
    '-----BEGIN OPENSSH PRIVATE KEY-----\n'
    'b3BlbnNzaC1rZXktdjEAAAAABG5vbmUAAAAEbm9uZQAAAAAAAAABAAAAMwAAAAtz\n'
    'c2gtZWQyNTUxOQAAACDaR3B77z63dbM9yV+voukGFXjOnFccSWdnrdfpPD22vgAA\n'
    'AIif3RO4n90TuAAAAAtzc2gtZWQyNTUxOQAAACDaR3B77z63dbM9yV+voukGFXjO\n'
    'nFccSWdnrdfpPD22vgAAAEAtBCKYKqomKtWC47FK++1q+vXyPHlS1eLTEBivhJnn\n'
    '2dpHcHvvPrd1sz3JX6+i6QYVeM6cVxxJZ2et1+k8Pba+AAAAAAECAwQF\n'
    '-----END OPENSSH PRIVATE KEY-----\n';

const String testEd25519PublicKeyOpenSsh =
    'ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAINpHcHvvPrd1sz3JX6+i6QYVeM6cVxxJZ2et1+k8Pba+';

const String testEd25519FingerprintSha256 =
    'SHA256:X29TwyLKnzA9BmhIffUNWDTOH82bBedf/sDjKzXrKxc';

/// Test double for [SshKeyService] backed by a fixed, real Ed25519 keypair so
/// Flutter tests do not require a built `libtunn` dynamic library.
class TestSshKeyService implements SshKeyService {
  const TestSshKeyService();

  @override
  GeneratedSshKey generateEd25519({
    String comment = '',
    String passphrase = '',
  }) {
    final publicKeyOpenSsh = comment.isEmpty
        ? testEd25519PublicKeyOpenSsh
        : '$testEd25519PublicKeyOpenSsh $comment';
    return GeneratedSshKey(
      privateKeyPem: testEd25519PrivateKeyPem,
      details: SshKeyDetails(
        fingerprintSha256: testEd25519FingerprintSha256,
        publicKeyOpenSsh: publicKeyOpenSsh,
        comment: comment,
      ),
    );
  }
}

/// Encodes a 32-byte Ed25519 seed and 32-byte public key as an unencrypted
/// OpenSSH private key PEM (`openssh-key-v1`) for pure-Dart host tests.
String encodeOpenSshEd25519Pem(
  Uint8List seed32,
  Uint8List pub32, {
  String comment = '',
}) {
  assert(seed32.length == 32 && pub32.length == 32);
  void writeStr(BytesBuilder b, List<int> data) {
    final hdr = ByteData(4)..setUint32(0, data.length);
    b
      ..add(hdr.buffer.asUint8List())
      ..add(data);
  }

  final pubBlob = BytesBuilder(copy: false);
  writeStr(pubBlob, ascii.encode('ssh-ed25519'));
  writeStr(pubBlob, pub32);
  final pubBlobBytes = pubBlob.takeBytes();

  final priv = BytesBuilder(copy: false);
  final check = ByteData(8)
    ..setUint32(0, 0x12345678)
    ..setUint32(4, 0x12345678);
  priv.add(check.buffer.asUint8List());
  writeStr(priv, ascii.encode('ssh-ed25519'));
  writeStr(priv, pub32);
  final secret64 = Uint8List(64)
    ..setRange(0, 32, seed32)
    ..setRange(32, 64, pub32);
  writeStr(priv, secret64);
  writeStr(priv, utf8.encode(comment));
  var pad = 1;
  while (priv.length % 8 != 0) {
    priv.addByte(pad++);
  }

  final out = BytesBuilder(copy: false);
  out.add(ascii.encode('openssh-key-v1\x00'));
  writeStr(out, ascii.encode('none'));
  writeStr(out, ascii.encode('none'));
  writeStr(out, const <int>[]);
  out.add((ByteData(4)..setUint32(0, 1)).buffer.asUint8List());
  writeStr(out, pubBlobBytes);
  writeStr(out, priv.takeBytes());

  final b64 = base64Encode(out.takeBytes());
  final lines = <String>['-----BEGIN OPENSSH PRIVATE KEY-----'];
  for (var i = 0; i < b64.length; i += 70) {
    lines.add(b64.substring(i, i + 70 > b64.length ? b64.length : i + 70));
  }
  lines.add('-----END OPENSSH PRIVATE KEY-----');
  return '${lines.join('\n')}\n';
}

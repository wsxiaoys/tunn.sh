import 'dart:convert';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:pinenacl/ed25519.dart' as ed25519;
import 'package:tunn_app/features/room/domain/ssh_key.dart';

/// Generates the Ed25519 identity the room enrolls as an access-only `app` key.
class Dartssh2SshKeyService implements SshKeyService {
  const Dartssh2SshKeyService();

  @override
  GeneratedSshKey generateEd25519({
    String comment = '',
    String passphrase = '',
  }) {
    final signingKey = ed25519.SigningKey.generate();
    final publicKey = Uint8List.fromList(signingKey.verifyKey.asTypedList);
    final privateKey = Uint8List.fromList(signingKey.asTypedList);
    final keyPair = OpenSSHEd25519KeyPair(publicKey, privateKey, comment);
    return GeneratedSshKey(
      privateKeyPem: keyPair.toEncryptedPem(passphrase),
      details: _detailsFor(keyPair),
    );
  }

  SshKeyDetails _detailsFor(OpenSSHEd25519KeyPair keyPair) {
    final encoded = keyPair.toPublicKey().encode();
    final comment = keyPair.comment;
    final base64Key = base64.encode(encoded);
    final publicKeyOpenSsh = comment.isEmpty
        ? 'ssh-ed25519 $base64Key'
        : 'ssh-ed25519 $base64Key $comment';
    return SshKeyDetails(
      fingerprintSha256: _fingerprint(encoded),
      publicKeyOpenSsh: publicKeyOpenSsh,
      comment: comment,
    );
  }

  String _fingerprint(Uint8List encoded) {
    final digest = sha256.convert(encoded).bytes;
    final base64Digest = base64.encode(digest).replaceAll('=', '');
    return 'SHA256:$base64Digest';
  }
}

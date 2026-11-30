import 'package:conduit/features/room/data/dartssh2_ssh_key_service.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';

void main() {
  const service = Dartssh2SshKeyService();

  group('generateEd25519', () {
    test('produces a parsable, unencrypted Ed25519 key', () {
      final generated = service.generateEd25519(comment: 'me@conduit');

      expect(generated.details.comment, 'me@conduit');
      expect(generated.details.fingerprintSha256, startsWith('SHA256:'));
      expect(generated.details.publicKeyOpenSsh, startsWith('ssh-ed25519 '));
      expect(generated.details.publicKeyOpenSsh, endsWith(' me@conduit'));

      expect(SSHKeyPair.isEncryptedPem(generated.privateKeyPem), isFalse);
      final pairs = SSHKeyPair.fromPem(generated.privateKeyPem);
      expect(pairs, isNotEmpty);
    });

    test('every generated key is unique', () {
      final a = service.generateEd25519();
      final b = service.generateEd25519();
      expect(a.details.fingerprintSha256, isNot(b.details.fingerprintSha256));
    });

    test('encrypts the key when a passphrase is given', () {
      final generated = service.generateEd25519(
        comment: 'locked@conduit',
        passphrase: 's3cret pass',
      );

      expect(SSHKeyPair.isEncryptedPem(generated.privateKeyPem), isTrue);

      final pairs = SSHKeyPair.fromPem(generated.privateKeyPem, 's3cret pass');
      expect(pairs, isNotEmpty);
      expect(pairs.first.toPublicKey().encode(), isNotEmpty);
    });
  });
}

import 'dart:convert';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';

import '../../support/test_ssh_key.dart';

// Note: key generation uniqueness and passphrase-encrypted PEM generation now
// happen in Go (`cmd/libtunn/keyapi.go`) and are covered by
// `cmd/libtunn/keyapi_test.go`. This suite tests `NativeSshKeyService`'s JSON
// request encoding, reply mapping, and failure handling via an injected stub.
void main() {
  String stubSuccessReply(String requestJson) {
    final req = jsonDecode(requestJson) as Map<String, Object?>;
    final comment = req['comment'] as String? ?? '';
    final publicKeyOpenSsh = comment.isEmpty
        ? testEd25519PublicKeyOpenSsh
        : '$testEd25519PublicKeyOpenSsh $comment';
    return jsonEncode(<String, String>{
      'private_key_pem': testEd25519PrivateKeyPem,
      'public_key_openssh': publicKeyOpenSsh,
      'fingerprint_sha256': testEd25519FingerprintSha256,
    });
  }

  group('NativeSshKeyService.generateEd25519', () {
    test('maps a real Ed25519 reply and verifies fixture consistency', () {
      String? capturedRequest;
      final service = NativeSshKeyService((requestJson) {
        capturedRequest = requestJson;
        return stubSuccessReply(requestJson);
      });

      final generated = service.generateEd25519(
        comment: 'me@tunn',
        passphrase: 's3cret',
      );

      expect(capturedRequest, isNotNull);
      expect(jsonDecode(capturedRequest!), <String, Object?>{
        'comment': 'me@tunn',
        'passphrase': 's3cret',
      });

      expect(generated.privateKeyPem, testEd25519PrivateKeyPem);
      expect(generated.details.comment, 'me@tunn');
      expect(
        generated.details.publicKeyOpenSsh,
        '$testEd25519PublicKeyOpenSsh me@tunn',
      );
      expect(
        generated.details.fingerprintSha256,
        testEd25519FingerprintSha256,
      );

      // Assert the embedded keypair fixture is internally consistent:
      // PEM parses with dartssh2, public key blob matches authorized_keys,
      // and SHA-256 fingerprint matches the encoded public key.
      expect(SSHKeyPair.isEncryptedPem(generated.privateKeyPem), isFalse);
      final pairs = SSHKeyPair.fromPem(generated.privateKeyPem);
      expect(pairs, hasLength(1));

      final encodedPub = pairs.first.toPublicKey().encode();
      final expectedBase64Key = base64.encode(encodedPub);
      expect(
        generated.details.publicKeyOpenSsh,
        'ssh-ed25519 $expectedBase64Key me@tunn',
      );

      final expectedFingerprint =
          'SHA256:${base64.encode(sha256.convert(encodedPub).bytes).replaceAll('=', '')}';
      expect(generated.details.fingerprintSha256, expectedFingerprint);
    });

    test('handles empty and non-empty comments', () {
      final service = NativeSshKeyService(stubSuccessReply);

      final withoutComment = service.generateEd25519();
      expect(withoutComment.details.comment, isEmpty);
      expect(
        withoutComment.details.publicKeyOpenSsh,
        testEd25519PublicKeyOpenSsh,
      );
      expect(withoutComment.details.publicKeyOpenSsh.split(' '), hasLength(2));

      final withComment = service.generateEd25519(comment: 'phone@tunn');
      expect(withComment.details.comment, 'phone@tunn');
      expect(
        withComment.details.publicKeyOpenSsh,
        '$testEd25519PublicKeyOpenSsh phone@tunn',
      );
    });

    test('throws AppFailure when native binding is null', () {
      const service = NativeSshKeyService(null);

      expect(
        service.generateEd25519,
        throwsA(
          isA<AppFailure>().having(
            (e) => e.message,
            'message',
            contains('engine is not loaded'),
          ),
        ),
      );
    });

    test('throws AppFailure when native reply contains an error', () {
      final service = NativeSshKeyService(
        (_) => jsonEncode(<String, String>{'error': 'rng failed'}),
      );

      expect(
        service.generateEd25519,
        throwsA(
          isA<AppFailure>()
              .having(
                (e) => e.message,
                'message',
                contains('could not generate the SSH identity'),
              )
              .having((e) => e.cause, 'cause', 'rng failed'),
        ),
      );
    });

    test('throws AppFailure on malformed or incomplete native replies', () {
      for (final badReply in <String>[
        'not json at all',
        '[]',
        '{}',
        jsonEncode(<String, String>{
          'private_key_pem': testEd25519PrivateKeyPem,
          'public_key_openssh': testEd25519PublicKeyOpenSsh,
        }),
        jsonEncode(<String, String>{
          'private_key_pem': '',
          'public_key_openssh': testEd25519PublicKeyOpenSsh,
          'fingerprint_sha256': testEd25519FingerprintSha256,
        }),
      ]) {
        final service = NativeSshKeyService((_) => badReply);
        expect(
          service.generateEd25519,
          throwsA(
            isA<AppFailure>().having(
              (e) => e.message,
              'message',
              contains('invalid SSH key reply'),
            ),
          ),
          reason: 'Expected AppFailure for reply: $badReply',
        );
      }
    });
  });
}

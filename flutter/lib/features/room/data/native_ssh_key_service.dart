import 'dart:convert';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/domain/ssh_key.dart';

/// Generates the Ed25519 identity the room enrolls as an access-only `app` key
/// via the embedded Go engine's `tunn_ed25519_generate` export.
class NativeSshKeyService implements SshKeyService {
  const NativeSshKeyService(this._generate);

  final String Function(String requestJson)? _generate;

  @override
  GeneratedSshKey generateEd25519({
    String comment = '',
    String passphrase = '',
  }) {
    final generate = _generate;
    if (generate == null) {
      throw const AppFailure(
        'The embedded engine is not loaded, so no SSH identity can be generated.',
      );
    }

    final request = jsonEncode(<String, String>{
      'comment': comment,
      'passphrase': passphrase,
    });
    final raw = generate(request);

    final Object? decoded;
    try {
      decoded = jsonDecode(raw);
    } on FormatException {
      throw const AppFailure(
        'The embedded engine returned an invalid SSH key reply.',
      );
    }
    if (decoded is! Map) {
      throw const AppFailure(
        'The embedded engine returned an invalid SSH key reply.',
      );
    }

    final error = decoded['error'];
    if (error is String && error.isNotEmpty) {
      throw AppFailure(
        'The embedded engine could not generate the SSH identity.',
        error,
      );
    }

    final privateKeyPem = decoded['private_key_pem'];
    final publicKeyOpenSsh = decoded['public_key_openssh'];
    final fingerprintSha256 = decoded['fingerprint_sha256'];
    if (privateKeyPem is! String ||
        privateKeyPem.isEmpty ||
        publicKeyOpenSsh is! String ||
        publicKeyOpenSsh.isEmpty ||
        fingerprintSha256 is! String ||
        fingerprintSha256.isEmpty) {
      throw const AppFailure(
        'The embedded engine returned an invalid SSH key reply.',
      );
    }

    return GeneratedSshKey(
      privateKeyPem: privateKeyPem,
      details: SshKeyDetails(
        fingerprintSha256: fingerprintSha256,
        publicKeyOpenSsh: publicKeyOpenSsh,
        comment: comment,
      ),
    );
  }
}

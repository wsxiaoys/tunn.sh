/// Details of an SSH keypair the app has generated.
class SshKeyDetails {
  const SshKeyDetails({
    required this.fingerprintSha256,
    required this.publicKeyOpenSsh,
    required this.comment,
  });

  final String fingerprintSha256;
  final String publicKeyOpenSsh;
  final String comment;
}

/// A freshly generated keypair: the private key PEM and its public details.
class GeneratedSshKey {
  const GeneratedSshKey({required this.privateKeyPem, required this.details});

  final String privateKeyPem;
  final SshKeyDetails details;
}

abstract class SshKeyService {
  GeneratedSshKey generateEd25519({
    String comment = '',
    String passphrase = '',
  });
}

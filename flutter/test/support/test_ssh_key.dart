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

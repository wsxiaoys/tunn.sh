import 'dart:async';
import 'dart:io';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';

void main() {
  group('describeSshConnectionError', () {
    test('maps structured TunnSshException codes cleanly', () {
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'auth_failed',
            message: 'ssh: unable to authenticate',
          ),
        ),
        'SSH server rejected the configured credentials.',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'host_key_mismatch',
            message: 'ssh: host key mismatch (got ssh-ed25519 SHA256:abc)',
          ),
        ),
        'ssh: host key mismatch (got ssh-ed25519 SHA256:abc)',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'host_key_mismatch',
            message: 'remote key rotated',
          ),
        ),
        'SSH host key mismatch: remote key rotated',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'timeout',
            message: 'context deadline exceeded',
          ),
        ),
        'SSH connection timed out: context deadline exceeded',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(code: 'cancelled', message: 'canceled'),
        ),
        'SSH connection was cancelled.',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(code: 'session_closed', message: 'closed'),
        ),
        'The SSH session is closed.',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'channel_rejected',
            message: 'prohibited',
          ),
        ),
        'SSH channel was rejected: prohibited',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'transport_closed',
            message: 'connection reset by peer',
          ),
        ),
        'connection reset by peer',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(
            code: 'invalid_request',
            message: 'host_keys must be non-empty',
          ),
        ),
        'host_keys must be non-empty',
      );
      expect(
        describeSshConnectionError(
          const TunnSshException(code: 'internal_error', message: ''),
        ),
        'SSH connection failed (internal_error).',
      );
    });

    test('maps TimeoutException, StateError, Exception, Error, and nested AppFailure', () {
      expect(
        describeSshConnectionError(TimeoutException('Timed out')),
        'SSH connection timed out: Timed out',
      );
      expect(
        describeSshConnectionError(StateError('socket already closed')),
        'socket already closed',
      );
      const socketError = SocketException('Connection refused');
      expect(describeSshConnectionError(socketError), '$socketError');

      const failure = AppFailure('Bastion unavailable.');
      expect(describeSshConnectionError(failure), 'Bastion unavailable.');

      const nested = AppFailure(
        'outer',
        AppFailure(
          'middle',
          const TunnSshException(code: 'auth_failed', message: 'denied'),
        ),
      );
      expect(
        describeSshConnectionError(nested),
        'SSH server rejected the configured credentials.',
      );

      const nestedLeaf = AppFailure(
        'outer',
        AppFailure('innermost failure without cause'),
      );
      expect(
        describeSshConnectionError(nestedLeaf),
        'innermost failure without cause',
      );

      const custom = _CustomDiagnostic('eof');
      expect(describeSshConnectionError(custom), 'CustomDiagnostic(eof)');
    });
  });
}

class _CustomDiagnostic {
  const _CustomDiagnostic(this.detail);

  final String detail;

  @override
  String toString() => 'CustomDiagnostic($detail)';
}

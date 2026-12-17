import 'dart:async';
import 'dart:io';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';

void main() {
  group('describeSshConnectionError', () {
    test('maps SSHAuthFailError to friendly credentials message', () {
      expect(
        describeSshConnectionError(SSHAuthFailError('publickey rejected')),
        'SSH server rejected the configured credentials.',
      );
    });

    test('maps SSHAuthAbortError without reason to auth stopped message', () {
      expect(
        describeSshConnectionError(SSHAuthAbortError('aborted')),
        'SSH authentication stopped before it completed.',
      );
    });

    test('unwraps SSHAuthAbortError when reason is present', () {
      final error = SSHAuthAbortError(
        'auth aborted',
        SSHHandshakeError('host key rejected'),
      );
      expect(
        describeSshConnectionError(error),
        'SSH handshake failed: host key rejected',
      );
    });

    test('maps SSHHandshakeError with its message', () {
      expect(
        describeSshConnectionError(SSHHandshakeError('protocol mismatch')),
        'SSH handshake failed: protocol mismatch',
      );
    });

    test('maps StateError to its message', () {
      expect(
        describeSshConnectionError(StateError('socket already closed')),
        'socket already closed',
      );
    });

    test('formats generic Exception via string interpolation', () {
      const socketError = SocketException('Connection refused');
      expect(
        describeSshConnectionError(socketError),
        '$socketError',
      );

      final timeoutError = TimeoutException('Timed out');
      expect(
        describeSshConnectionError(timeoutError),
        '$timeoutError',
      );
    });

    test('formats AppFailure without cause as Exception string', () {
      const failure = AppFailure('Bastion unavailable.');
      expect(
        describeSshConnectionError(failure),
        'Bastion unavailable.',
      );
    });

    test('formats generic Error via string interpolation', () {
      final argError = ArgumentError('bad port');
      expect(
        describeSshConnectionError(argError),
        '$argError',
      );
    });

    test('formats non-Exception non-Error objects via toString', () {
      expect(
        describeSshConnectionError('plain string error'),
        'plain string error',
      );

      final packetError = SSHPacketError('corrupt frame');
      expect(
        describeSshConnectionError(packetError),
        packetError.toString(),
      );

      const custom = _CustomDiagnostic('eof');
      expect(describeSshConnectionError(custom), 'CustomDiagnostic(eof)');
    });

    test('unwraps SSHInternalError to underlying error', () {
      expect(
        describeSshConnectionError(
          SSHInternalError(StateError('unexpected EOF')),
        ),
        'unexpected EOF',
      );
      expect(
        describeSshConnectionError(
          SSHInternalError(SSHAuthFailError('denied')),
        ),
        'SSH server rejected the configured credentials.',
      );
    });

    test('unwraps deeply nested AppFailure, SSHAuthAbortError, and SSHInternalError', () {
      final nested = AppFailure(
        'outer',
        AppFailure(
          'middle',
          SSHAuthAbortError(
            'aborted',
            SSHInternalError(SSHHandshakeError('bad kex')),
          ),
        ),
      );
      expect(
        describeSshConnectionError(nested),
        'SSH handshake failed: bad kex',
      );
    });

    test('stops unwrapping at innermost AppFailure when its cause is null', () {
      const nested = AppFailure(
        'outer',
        AppFailure('innermost failure without cause'),
      );
      expect(
        describeSshConnectionError(nested),
        'innermost failure without cause',
      );
    });
  });
}

class _CustomDiagnostic {
  const _CustomDiagnostic(this.detail);

  final String detail;

  @override
  String toString() => 'CustomDiagnostic($detail)';
}

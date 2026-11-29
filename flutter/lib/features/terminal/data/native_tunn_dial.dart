import 'dart:async';
import 'dart:typed_data';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/terminal/data/tcp_ssh_socket.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';

/// The embedded-transport [TunnDial]: it asks the Go bridge to start a loopback
/// dial proxy for one target and connects `dartssh2` to it, so the connection
/// gets LAN direct / WAN hole punching / relay fallback from the Go engine with
/// no VPN and no stock `ssh`.
class NativeTunnDial implements TunnDial {
  NativeTunnDial(this._backend, {this.user = 'tunn.sh'});

  final TunnDialBackend _backend;

  /// The ssh username the relay expects; tunn.sh authorizes by public key and
  /// ignores it, but the client wants a non-empty one.
  final String user;

  @override
  Future<SSHSocket> connect(
    TunnDialTarget target, {
    required String keyPem,
    required Duration timeout,
  }) async {
    if (keyPem.trim().isEmpty) {
      throw const AppFailure('No tunn.sh identity key is available to dial with.');
    }
    final reply = _backend.start(
      relay: target.relayAddress,
      target: target.target,
      port: '${target.port}',
      user: user,
      keyPem: keyPem,
      relayHostKey: '',
    );
    final endpoint = parseTunnDialStart(reply);
    final uri = Uri.parse('tcp://$endpoint');
    try {
      final inner = await TcpSshSocket.connect(
        uri.host,
        uri.port,
        timeout: timeout,
      );
      return TunnDialSocket(inner: inner, stop: () => _backend.stop(endpoint));
    } catch (error) {
      _backend.stop(endpoint);
      throw AppFailure(
        'Could not open the tunn.sh direct link to ${target.target}.',
        error,
      );
    }
  }
}

/// A socket the Go dial proxy backs: closing or destroying it also stops the
/// proxy, so a loopback listener never leaks per session.
class TunnDialSocket implements SSHSocket {
  TunnDialSocket({required this.inner, required this.stop});

  final SSHSocket inner;
  final void Function() stop;

  bool _closed = false;

  @override
  Stream<Uint8List> get stream => inner.stream;

  @override
  StreamSink<List<int>> get sink => inner.sink;

  @override
  Future<void> get done => inner.done;

  @override
  Future<void> close() async {
    if (_closed) {
      return;
    }
    _closed = true;
    try {
      await inner.close();
    } finally {
      stop();
    }
  }

  @override
  void destroy() {
    if (_closed) {
      return;
    }
    _closed = true;
    inner.destroy();
    stop();
  }
}

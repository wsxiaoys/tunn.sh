import 'dart:async';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/terminal/data/tcp_ssh_socket.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';

/// The embedded-transport [TunnDial]: it asks the Go bridge to start a loopback
/// dial proxy for one target and connects `dartssh2` to it, so the connection
/// gets LAN direct / WAN hole punching / relay fallback from the Go engine with
/// no VPN and no stock `ssh`.
class NativeTunnDial implements TunnDial {
  NativeTunnDial(
    this._backend, {
    this.user = 'tunn.sh',
    this.routePollInterval = const Duration(seconds: 1),
  });

  final TunnDialBackend _backend;

  /// The ssh username the relay expects; tunn.sh authorizes by public key and
  /// ignores it, but the client wants a non-empty one.
  final String user;

  /// How often the live route is polled while a socket is open. The poll is an
  /// in-process map lookup on the Go side, so it is cheap; the interval is
  /// injectable so a test does not wait a full second per sample.
  final Duration routePollInterval;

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
      relayHostKey: target.relayHostKey,
    );
    final endpoint = parseTunnDialStart(reply);
    final uri = Uri.parse('tcp://$endpoint');
    final route = ValueNotifier<TunnelRoute?>(null);
    Timer? poll;
    try {
      final inner = await TcpSshSocket.connect(
        uri.host,
        uri.port,
        timeout: timeout,
      );
      _pollRoute(endpoint, route);
      poll = Timer.periodic(
        routePollInterval,
        (_) => _pollRoute(endpoint, route),
      );
      return TunnDialSocket(
        inner: inner,
        stop: () => _backend.stop(endpoint),
        route: route,
        onClose: () => poll?.cancel(),
      );
    } catch (error) {
      poll?.cancel();
      _backend.stop(endpoint);
      throw AppFailure(
        'Could not open the tunn.sh direct link to ${target.target}.',
        error,
      );
    }
  }

  /// Samples the bridge's route for one proxy and publishes it when it changes.
  /// A pending/error reply (no route yet, or the proxy is gone) leaves the last
  /// value in place rather than clearing the badge.
  void _pollRoute(String endpoint, ValueNotifier<TunnelRoute?> route) {
    final parsed = parseTunnDialStatus(_backend.status(endpoint));
    if (parsed != null && parsed != route.value) {
      route.value = parsed;
    }
  }
}

/// A socket the Go dial proxy backs: closing or destroying it also stops the
/// proxy, so a loopback listener never leaks per session.
class TunnDialSocket implements SSHSocket {
  TunnDialSocket({
    required this.inner,
    required this.stop,
    required this.route,
    this.onClose,
  });

  final SSHSocket inner;
  final void Function() stop;

  /// The live route the Go engine settled on, sampled while the socket is open;
  /// it changes in place when a background upgrade swaps the session onto a
  /// faster path. Null until the race picks its first winner.
  final ValueListenable<TunnelRoute?> route;

  /// Called once when the socket is torn down, so the route poll stops.
  final void Function()? onClose;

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
      onClose?.call();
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
    onClose?.call();
  }
}

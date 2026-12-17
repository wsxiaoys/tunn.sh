import 'dart:async';

import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';

/// [DialProbe] backed by a [TunnDial] transport (the embedded Go dial engine).
class TunnDialProbe implements DialProbe {
  const TunnDialProbe(this._tunnDial);

  final TunnDial _tunnDial;

  @override
  Future<DialProbeSession> connect({
    required String relayHost,
    required int relayPort,
    required String targetNode,
    required String keyPem,
    String relayHostKey = '',
    Duration timeout = const Duration(seconds: 15),
  }) async {
    final target = TunnDialTarget(
      relay: relayHost,
      relayPort: relayPort,
      target: targetNode.endsWith('.tunn') ? targetNode : '$targetNode.tunn',
      relayHostKey: relayHostKey,
    );
    final socket = await _tunnDial.connect(
      target,
      keyPem: keyPem,
      timeout: timeout,
    );
    return _TunnDialProbeSession(socket);
  }
}

class _TunnDialProbeSession implements DialProbeSession {
  _TunnDialProbeSession(this._socket);

  final SSHSocket _socket;

  @override
  ValueListenable<TunnelRoute?>? get route {
    final socket = _socket;
    return socket is TunnDialSocket ? socket.route : null;
  }

  @override
  Future<void> get done => _socket.done;

  @override
  String? get closeError {
    final socket = _socket;
    return socket is TunnDialSocket ? socket.closeError : null;
  }

  @override
  Future<void> close() async {
    try {
      await _socket.close().catchError((_) {
        try {
          _socket.destroy();
        } catch (_) {}
      });
    } catch (_) {
      try {
        _socket.destroy();
      } catch (_) {}
    }
  }
}

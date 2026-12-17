import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';

/// A live dial session held during a network diagnostic pass.
abstract interface class DialProbeSession {
  /// Live tunnel route updates from the embedded dial bridge, or null if the
  /// transport does not report route transitions.
  ValueListenable<TunnelRoute?>? get route;

  /// Completes when the underlying transport closes.
  Future<void> get done;

  /// Optional error message reported by the bridge if the session closed early.
  String? get closeError;

  /// Closes the underlying transport session.
  Future<void> close();
}

/// Opens a lightweight dial session to a tunn.sh node for network diagnostics
/// without exposing SSH or FFI transport types to the presentation layer.
abstract interface class DialProbe {
  Future<DialProbeSession> connect({
    required String relayHost,
    required int relayPort,
    required String targetNode,
    required String keyPem,
    String relayHostKey = '',
    Duration timeout = const Duration(seconds: 15),
  });
}

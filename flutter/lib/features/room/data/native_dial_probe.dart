import 'dart:async';
import 'dart:ffi';
import 'dart:isolate';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_ssh_backend.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/room/domain/dial_probe.dart';

/// [DialProbe] backed by `cmd/libtunn`'s `tunn_ssh_connect(mode: "probe")`.
class NativeDialProbe implements DialProbe {
  NativeDialProbe(
    this._backend, {
    Pointer<Void>? dartApi,
    @visibleForTesting ReceivePort Function()? createReceivePort,
  }) : _dartApi = dartApi ?? NativeApi.initializeApiDLData,
       _createReceivePort = createReceivePort ?? ReceivePort.new;

  final TunnSshBackend _backend;
  final Pointer<Void> _dartApi;
  final ReceivePort Function() _createReceivePort;

  @override
  Future<DialProbeSession> connect({
    required String relayHost,
    required int relayPort,
    required String targetNode,
    required String keyPem,
    String relayHostKey = '',
    Duration timeout = const Duration(seconds: 15),
  }) async {
    if (keyPem.trim().isEmpty) {
      throw const AppFailure(
        'No tunn.sh identity key is available to dial with.',
      );
    }
    final target =
        targetNode.endsWith('.tunn') ? targetNode : '$targetNode.tunn';
    final req = TunnSshConnectRequest(
      mode: 'probe',
      relay: formatRelayAddress(relayHost, relayPort),
      target: target,
      keySpec: keyPem,
      relayHostKey: relayHostKey.trim(),
      timeoutMs: timeout.inMilliseconds,
    );
    final receivePort = _createReceivePort();
    final int sessionId;
    try {
      final reply = _backend.connect(
        requestJson: req.toJsonString(),
        dartPort: receivePort.sendPort.nativePort,
        dartApi: _dartApi,
      );
      sessionId = parseTunnSshConnect(reply);
    } catch (error) {
      receivePort.close();
      if (error is AppFailure) rethrow;
      throw AppFailure(
        'Could not open the tunn.sh direct link to $target.',
        error,
      );
    }
    return _NativeDialProbeSession(
      backend: _backend,
      sessionId: sessionId,
      receivePort: receivePort,
    );
  }
}

class _NativeDialProbeSession implements DialProbeSession {
  _NativeDialProbeSession({
    required this._backend,
    required this._sessionId,
    required this._receivePort,
  }) {
    _portSub = _receivePort.listen(_handleMessage);
  }

  final TunnSshBackend _backend;
  final int _sessionId;
  final ReceivePort _receivePort;
  final ValueNotifier<TunnelRoute?> _route = ValueNotifier<TunnelRoute?>(null);
  final Completer<void> _done = Completer<void>();
  StreamSubscription<dynamic>? _portSub;

  bool _closed = false;
  bool _remoteClosed = false;
  String? _closeError;

  void _handleMessage(dynamic message) {
    if (_closed || _remoteClosed) return;
    if (message is! String) return;
    final event = parseTunnSshEvent(message);
    switch (event) {
      case TunnSshStatusEvent(route: final nextRoute):
        if (nextRoute != null && nextRoute != _route.value) {
          _route.value = nextRoute;
        }
      case TunnSshClosedEvent(:final error):
        _closeError = error;
        _remoteClosed = true;
        _closePort();
      default:
        break;
    }
  }

  void _closePort() {
    final sub = _portSub;
    _portSub = null;
    if (sub != null) {
      unawaited(sub.cancel());
    }
    _receivePort.close();
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  ValueListenable<TunnelRoute?> get route => _route;

  @override
  Future<void> get done => _done.future;

  @override
  String? get closeError => _closeError;

  @override
  Future<void> close() async {
    if (_closed) return;
    _closed = true;
    _closePort();
    _backend.close(_sessionId);
    _route.dispose();
  }
}

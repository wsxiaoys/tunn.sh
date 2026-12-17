import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';

abstract interface class SshTerminalSession {
  Stream<List<int>> get stdout;

  Stream<List<int>> get stderr;

  Future<void> get done;

  /// Whether the session is still usable: the transport is open and the shell
  /// has not ended. On iOS the OS suspends sockets while backgrounded, so a
  /// session that was connected may have quietly died by the time the app
  /// resumes.
  bool get isAlive;

  /// The live tunnel route for this session when the transport reports one (the
  /// embedded tunn dial bridge); null for ordinary transports. The value
  /// updates in place when the engine's background upgrade swaps the session
  /// onto a faster path.
  ValueListenable<TunnelRoute?>? get tunnelRoute;

  Future<void> send(List<int> data);

  void resize(int columns, int rows, int pixelWidth, int pixelHeight);

  Future<void> close();
}

/// Optional capability implemented by SSH sessions that know whether the
/// remote server accepted a requested `TUNN_INITIAL_TAB` environment variable
/// during shell startup.
abstract interface class InitialTabAwareSession {
  /// Whether the remote server accepted the `TUNN_INITIAL_TAB` env request on
  /// this connection and attached directly to the requested tab.
  bool get initialTabAccepted;
}

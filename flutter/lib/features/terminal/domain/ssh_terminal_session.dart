abstract interface class SshTerminalSession {
  Stream<List<int>> get stdout;

  Stream<List<int>> get stderr;

  Future<void> get done;

  /// Whether the session is still usable: the transport is open and the shell
  /// has not ended. On iOS the OS suspends sockets while backgrounded, so a
  /// session that was connected may have quietly died by the time the app
  /// resumes.
  bool get isAlive;

  Future<void> send(List<int> data);

  void resize(int columns, int rows, int pixelWidth, int pixelHeight);

  Future<void> close();
}

/// Lifecycle state of a single SSH terminal session.
enum TerminalConnectionStatus {
  idle,
  connecting,
  connected,
  disconnected,
  failed,
}

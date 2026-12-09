import 'package:meta/meta.dart';

/// Transport-agnostic coordinator between the application's PTY resize
/// transport and `RenderTerminal`'s resize presentation hold.
///
/// Pass an instance to `TerminalView.resizeHoldController` so the app layer
/// can signal when a debounced remote PTY resize (`SIGWINCH` / SSH
/// `window-change`) is actually dispatched, and release the hold immediately on
/// user input, disconnect, tab switch, or when no live session is attached.
class TerminalResizeHoldController {
  Object? _owner;
  void Function()? _onRemoteResizeSent;
  void Function()? _onRelease;

  /// Attaches [owner] as the active render target.
  @internal
  void attach(
    Object owner, {
    required void Function() onRemoteResizeSent,
    required void Function() onRelease,
  }) {
    _owner = owner;
    _onRemoteResizeSent = onRemoteResizeSent;
    _onRelease = onRelease;
  }

  /// Detaches [owner] if it is still the active render target.
  @internal
  void detach(Object owner) {
    if (!identical(_owner, owner)) {
      return;
    }
    _owner = null;
    _onRemoteResizeSent = null;
    _onRelease = null;
  }

  /// Signals that the remote PTY resize has been dispatched over the transport,
  /// starting the remote-redraw quiet timeout and hard cap from this instant.
  void notifyRemoteResizeSent() {
    _onRemoteResizeSent?.call();
  }

  /// Immediately lifts any active resize presentation hold and paints the live
  /// terminal buffer.
  void releaseResizeHold() {
    _onRelease?.call();
  }
}

/// Whether the self-contained in-app demo ("Try the demo") is compiled into
/// this build.
///
/// It is on by default so the submitted App Store / TestFlight build carries a
/// path an App Review can exercise with no room, no key and no node (guideline
/// 4.2: the app must be demonstrable without an external account). Every value
/// in the demo — the terminal transcript and the file tree — is local, so the
/// demo works on a device in airplane mode.
///
/// Build without it with `--dart-define=TUNN_DEMO=false`; this is the only
/// place the flag is read, and nothing else in the app depends on it.
const bool tunnDemoEnabled = bool.fromEnvironment(
  'TUNN_DEMO',
  defaultValue: true,
);

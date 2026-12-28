import 'package:tunn_app/core/domain/room_target.dart';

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

/// The one [RoomTarget] the demo opens: a named stand-in so the terminal shows
/// a title and the session is keyed like any other.
const RoomTarget demoRoomTarget = RoomTarget(
  id: 'tunn.demo.session',
  name: 'demo',
  host: 'demo.tunn.sh',
  port: 22,
  username: 'demo',
);

/// The README the demo's file tree carries, also printed by the demo terminal's
/// `cat README`. Kept as one constant so the two cannot drift.
const String demoReadme = '''
Welcome to the tunn.sh demo.

This file lives in the app, not on a server: there is no network here.
The real client connects over SSH to machines you own and can reach.

Try the terminal's `help` command to see what this demo can do.
''';

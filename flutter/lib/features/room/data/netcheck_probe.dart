import 'dart:isolate';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/netcheck_result.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';

/// Runs the `tunn netcheck` probe for one relay. It is a seam so a test — or a
/// build without the embedded engine — can stand in for the real isolate probe.
abstract interface class NetcheckProbe {
  Future<NetcheckResult> run(String relay);
}

/// The real probe: it loads the embedded engine inside a background isolate and
/// calls `tunn_netcheck`, which blocks up to ~10s (a dual-STUN gather plus a
/// relay TCP probe). Running it in an isolate keeps the UI thread responsive;
/// the result is parsed on the main isolate.
class IsolateNetcheckProbe implements NetcheckProbe {
  const IsolateNetcheckProbe();

  @override
  Future<NetcheckResult> run(String relay) async {
    final raw = await Isolate.run(() {
      final library = TunnDialLibrary.tryLoad();
      if (library == null) {
        return '{"error":"the tunn dial bridge is unavailable"}';
      }
      return library.netcheck(relay);
    });
    final result = NetcheckResult.tryParse(raw);
    if (result == null) {
      throw const AppFailure('The network check returned no result.');
    }
    return result;
  }
}

import 'dart:isolate';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';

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

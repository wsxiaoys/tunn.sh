import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';

/// The real probe: it runs `tunn_netcheck` on the shared FFI worker isolate
/// pool, which blocks up to ~10s (a dual-STUN gather plus a relay TCP probe).
/// Running it in a background worker keeps the UI thread responsive; the result
/// is parsed on the main isolate.
class IsolateNetcheckProbe implements NetcheckProbe {
  const IsolateNetcheckProbe();

  @override
  Future<NetcheckResult> run(String relay) async {
    final raw = await _isolateNetcheck(relay);
    final result = NetcheckResult.tryParse(raw);
    if (result == null) {
      throw const AppFailure('The network check returned no result.');
    }
    return result;
  }
}

Future<String> _isolateNetcheck(String relay) {
  return TunnFfiWorkerPool.instance.run((native) {
    final dial = native?.dial;
    if (dial == null) {
      return '{"error":"the tunn dial bridge is unavailable"}';
    }
    return dial.netcheck(relay);
  });
}

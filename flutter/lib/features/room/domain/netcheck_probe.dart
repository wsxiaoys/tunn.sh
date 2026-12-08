import 'package:tunn_app/features/room/domain/netcheck_result.dart';

/// Runs the `tunn netcheck` probe for one relay. It is a seam so a test — or a
/// build without the embedded engine — can stand in for the real isolate probe.
abstract interface class NetcheckProbe {
  Future<NetcheckResult> run(String relay);
}

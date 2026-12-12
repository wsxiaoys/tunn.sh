import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/external_url_bridge.g.dart',
    swiftOut: 'shared/ExternalUrlBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'ExternalUrlBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/ExternalUrlBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'ExternalUrlBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
@HostApi()
abstract class TunnExternalUrlHostApi {
  @async
  bool open(String url);
}

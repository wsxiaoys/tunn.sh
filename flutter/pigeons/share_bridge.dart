import 'package:pigeon/pigeon.dart';

@ConfigurePigeon(
  PigeonOptions(
    dartOut: 'lib/core/platform/share_bridge.g.dart',
    swiftOut: 'ios/Runner/ShareBridge.g.swift',
    swiftOptions: SwiftOptions(errorClassName: 'ShareBridgeError'),
    kotlinOut: 'android/app/src/main/kotlin/sh/tunn/app/ShareBridge.g.kt',
    kotlinOptions: KotlinOptions(
      package: 'sh.tunn.app',
      errorClassName: 'ShareBridgeError',
    ),
    dartPackageName: 'tunn_app',
  ),
)
class BridgeSharedAttachment {
  const BridgeSharedAttachment({
    required this.id,
    required this.fileName,
    required this.localPath,
    required this.sizeBytes,
    this.mimeType,
    required this.isImage,
  });

  final String id;
  final String fileName;
  final String localPath;
  final int sizeBytes;
  final String? mimeType;
  final bool isImage;
}

class BridgeSharePayload {
  const BridgeSharePayload({
    required this.batchId,
    this.sharedText,
    this.sharedUrl,
    required this.attachments,
  });

  final String batchId;
  final String? sharedText;
  final String? sharedUrl;
  final List<BridgeSharedAttachment> attachments;
}

@HostApi()
abstract class TunnShareHostApi {
  BridgeSharePayload? takePendingShare();

  void cleanupShareBatch(String batchId);
}

@EventChannelApi(
  swiftOptions: SwiftEventChannelOptions(includeSharedClasses: false),
  kotlinOptions: KotlinEventChannelOptions(includeSharedClasses: false),
)
abstract class TunnShareEventApi {
  BridgeSharePayload incomingShares();
}

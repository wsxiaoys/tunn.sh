import 'dart:async';
import 'dart:io' show Platform;

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:tunn_app/core/platform/share_bridge.g.dart' as bridge;
import 'package:tunn_app/core/platform/share_bridge.g.dart'
    show BridgeSharePayload;

export 'package:tunn_app/core/platform/share_bridge.g.dart'
    show BridgeSharePayload, BridgeSharedAttachment;

/// Receives incoming OS share payloads (Android Share Intent / iOS Share
/// Extension) and cleans up staged temporary files after consumption.
abstract class ShareHandoffService {
  /// Returns and clears any share payload staged before Flutter attached.
  Future<BridgeSharePayload?> takePendingShare();

  /// Stream of share payloads arriving while the app is already running.
  Stream<BridgeSharePayload> get incomingShares;

  /// Deletes staged temporary files for [batchId] once no longer needed.
  Future<void> cleanupShareBatch(String batchId);
}

/// Platform-backed [ShareHandoffService] over Pigeon's `TunnShareHostApi` and
/// `TunnShareEventApi`. Gracefully no-ops on non-mobile platforms and whenever
/// the native handler is unavailable (e.g. unit tests, desktop).
class PlatformShareHandoffService implements ShareHandoffService {
  PlatformShareHandoffService({
    bridge.TunnShareHostApi? hostApi,
    Stream<BridgeSharePayload> Function()? incomingSharesFactory,
    bool? isSupportedPlatform,
  }) : _hostApi = hostApi ?? bridge.TunnShareHostApi(),
       _incomingSharesFactory = incomingSharesFactory ?? bridge.incomingShares,
       _isSupportedPlatform =
           isSupportedPlatform ?? _defaultIsSupportedPlatform();

  final bridge.TunnShareHostApi _hostApi;
  final Stream<BridgeSharePayload> Function() _incomingSharesFactory;
  final bool _isSupportedPlatform;

  Stream<BridgeSharePayload>? _cachedIncomingShares;

  static bool _defaultIsSupportedPlatform() {
    if (kIsWeb) {
      return false;
    }
    // `flutter test` sets FLUTTER_TEST and, in debug mode, forces
    // `defaultTargetPlatform` to an Android value (flutter's
    // `foundation/_platform_io.dart`). The pigeon EventChannel would then be
    // activated against a host with no registered handler, and
    // `EventChannel.receiveBroadcastStream` reports that activation failure
    // through `FlutterError.reportError` instead of the stream's error
    // channel — so neither the sync try/catch nor the onError guard in
    // `_createSafeIncomingStream` can contain it. There is no native share
    // handler on a test host, so take the documented no-op path.
    if (Platform.environment.containsKey('FLUTTER_TEST')) {
      return false;
    }
    return defaultTargetPlatform == TargetPlatform.android ||
        defaultTargetPlatform == TargetPlatform.iOS;
  }

  @override
  Future<BridgeSharePayload?> takePendingShare() async {
    if (!_isSupportedPlatform) return null;
    try {
      return await _hostApi.takePendingShare();
    } on MissingPluginException {
      return null;
    } on PlatformException {
      return null;
    }
  }

  @override
  Stream<BridgeSharePayload> get incomingShares {
    if (!_isSupportedPlatform) {
      return const Stream<BridgeSharePayload>.empty();
    }
    return _cachedIncomingShares ??= _createSafeIncomingStream();
  }

  Stream<BridgeSharePayload> _createSafeIncomingStream() {
    late final StreamController<BridgeSharePayload> controller;
    StreamSubscription<BridgeSharePayload>? subscription;

    controller = StreamController<BridgeSharePayload>.broadcast(
      onListen: () {
        if (subscription != null) return;
        try {
          subscription = _incomingSharesFactory().listen(
            controller.add,
            onError: (Object error, StackTrace stackTrace) {
              if (error is MissingPluginException ||
                  error is PlatformException) {
                return;
              }
              controller.addError(error, stackTrace);
            },
          );
        } on MissingPluginException {
          // No native event channel registered (tests / unsupported host).
        } on PlatformException {
          // Ignore platform channel registration failures.
        }
      },
      onCancel: () {
        final sub = subscription;
        subscription = null;
        if (sub != null) {
          unawaited(sub.cancel());
        }
      },
    );
    return controller.stream;
  }

  @override
  Future<void> cleanupShareBatch(String batchId) async {
    if (!_isSupportedPlatform || batchId.isEmpty) return;
    try {
      await _hostApi.cleanupShareBatch(batchId);
    } on MissingPluginException {
      // No-op when plugin is unavailable.
    } on PlatformException {
      // Best-effort cleanup.
    }
  }
}

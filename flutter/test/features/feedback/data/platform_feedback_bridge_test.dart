import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/feedback_bridge.g.dart';
import 'package:tunn_app/features/feedback/data/platform_feedback_bridge.dart';

class _FakeFeedbackHostApi implements TunnFeedbackHostApi {
  _FakeFeedbackHostApi(this._handler);

  final Future<BridgeFeedbackDeviceInfo> Function() _handler;

  @override
  BinaryMessenger? get pigeonVar_binaryMessenger => null;

  @override
  String get pigeonVar_messageChannelSuffix => '';

  @override
  Future<BridgeFeedbackDeviceInfo> getDeviceInfo() => _handler();
}

void main() {
  test('maps Pigeon BridgeFeedbackDeviceInfo into DeviceFeedbackInfo', () async {
    final bridge = PlatformFeedbackBridge(
      isSupportedOverride: true,
      hostApi: _FakeFeedbackHostApi(
        () async => BridgeFeedbackDeviceInfo(
          platform: 'ios',
          appVersion: '1.2.3',
          buildNumber: '42',
          osVersion: '18.1',
          deviceModel: 'iPhone16,2',
        ),
      ),
    );

    final info = await bridge.getDeviceInfo();
    expect(info.platform, 'ios');
    expect(info.appVersion, '1.2.3');
    expect(info.buildNumber, '42');
    expect(info.osVersion, '18.1');
    expect(info.deviceModel, 'iPhone16,2');
  });

  test('falls back cleanly on unsupported platforms and channel errors', () async {
    final unsupported = PlatformFeedbackBridge(
      isSupportedOverride: false,
      hostApi: _FakeFeedbackHostApi(() => throw StateError('should not call')),
    );
    final fallback = await unsupported.getDeviceInfo();
    expect(fallback.platform, defaultTargetPlatform.name);
    expect(await unsupported.onScreenshot.isEmpty, isTrue);

    final missingPlugin = PlatformFeedbackBridge(
      isSupportedOverride: true,
      hostApi: _FakeFeedbackHostApi(
        () => Future.error(MissingPluginException('missing')),
      ),
    );
    expect((await missingPlugin.getDeviceInfo()).platform, defaultTargetPlatform.name);

    final platformErr = PlatformFeedbackBridge(
      isSupportedOverride: true,
      hostApi: _FakeFeedbackHostApi(
        () => Future.error(PlatformException(code: 'err')),
      ),
    );
    expect((await platformErr.getDeviceInfo()).platform, defaultTargetPlatform.name);
  });

  test('forwards screenshot events and suppresses stream errors', () async {
    final controller = StreamController<bool>();
    final bridge = PlatformFeedbackBridge(
      isSupportedOverride: true,
      screenshotStreamFactory: () => controller.stream,
    );

    var count = 0;
    final sub = bridge.onScreenshot.listen((_) => count++);
    controller.add(true);
    controller.addError(MissingPluginException('missing'));
    controller.add(true);
    await Future<void>.delayed(Duration.zero);

    expect(count, 2);
    await sub.cancel();
    await controller.close();
  });
}

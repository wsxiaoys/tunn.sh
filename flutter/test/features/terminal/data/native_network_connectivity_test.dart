import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  const channelName = NativeNetworkConnectivity.channelName;
  const codec = StandardMethodCodec();

  tearDown(() {
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMessageHandler(channelName, null);
  });

  test('emits on path change events and supports multiple broadcast listeners', () async {
    var listenCount = 0;
    var cancelCount = 0;

    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel(channelName),
          (MethodCall call) async {
            if (call.method == 'listen') {
              listenCount++;
            } else if (call.method == 'cancel') {
              cancelCount++;
            }
            return null;
          },
        );

    final connectivity = NativeNetworkConnectivity();
    expect(connectivity.onNetworkChanged.isBroadcast, isTrue);

    var countA = 0;
    var countB = 0;
    final subA = connectivity.onNetworkChanged.listen((_) => countA++);
    final subB = connectivity.onNetworkChanged.listen((_) => countB++);

    // Let listen MethodCall settle.
    await Future<void>.delayed(Duration.zero);
    expect(listenCount, 1);

    // Emit two distinct native path fingerprints.
    for (final fp in ['satisfied|if=en0:wifi|gw=192.168.1.1', 'satisfied|if=pdp_ip0:cellular']) {
      await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .handlePlatformMessage(
            channelName,
            codec.encodeSuccessEnvelope(fp),
            (_) {},
          );
    }

    expect(countA, 2);
    expect(countB, 2);

    await subA.cancel();
    expect(cancelCount, 0);
    await subB.cancel();
    expect(cancelCount, 1);
  });

  test('tolerates MissingPluginException gracefully without throwing', () async {
    // No mock handler registered -> EventChannel listen raises MissingPluginException.
    final connectivity = NativeNetworkConnectivity();
    final errors = <Object>[];
    final events = <void>[];

    final sub = connectivity.onNetworkChanged.listen(
      events.add,
      onError: errors.add,
    );
    await Future<void>.delayed(Duration.zero);

    expect(errors, isEmpty);
    expect(events, isEmpty);
    await sub.cancel();
  });
}

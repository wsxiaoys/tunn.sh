import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  const channelName = NativeNetworkConnectivity.channelName;
  const interfacesChannelName = NativeNetworkConnectivity.interfacesChannelName;
  const codec = StandardMethodCodec();

  tearDown(() {
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMessageHandler(channelName, null);
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMessageHandler(interfacesChannelName, null);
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

  test('suppresses benign reordered or duplicate fingerprints into a single event', () async {
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel(channelName),
          (MethodCall call) async => null,
        );

    final connectivity = NativeNetworkConnectivity();
    var count = 0;
    final sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    for (final fp in [
      'satisfied|if=en0:wifi,pdp_ip0:cellular|gw=192.168.1.1|exp=0,con=0',
      'satisfied|if=pdp_ip0:cellular,en0:wifi,en0:wifi|gw=fe80::1%en0,192.168.1.1|con=0,exp=0',
    ]) {
      await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .handlePlatformMessage(
            channelName,
            codec.encodeSuccessEnvelope(fp),
            (_) {},
          );
    }

    expect(count, 1);
    await sub.cancel();
  });

  test('unsatisfied resets baseline without emitting so reconnect to same network emits', () async {
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel(channelName),
          (MethodCall call) async => null,
        );

    final connectivity = NativeNetworkConnectivity();
    var count = 0;
    final sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    const wifi = 'satisfied|if=en0:wifi|gw=192.168.1.1|exp=0,con=0';
    for (final fp in [wifi, 'unsatisfied', wifi]) {
      await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .handlePlatformMessage(
            channelName,
            codec.encodeSuccessEnvelope(fp),
            (_) {},
          );
    }

    expect(count, 2);
    await sub.cancel();
  });

  test('startInterfaceSync pushes snapshots before onNetworkChanged listeners and until dispose', () async {
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel(channelName),
          (MethodCall call) async => null,
        );
    TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .setMockMethodCallHandler(
          const MethodChannel(interfacesChannelName),
          (MethodCall call) async => null,
        );

    final snapshots = <String>[];
    final connectivity = NativeNetworkConnectivity(
      onInterfacesChanged: snapshots.add,
    );
    connectivity.startInterfaceSync();
    await Future<void>.delayed(Duration.zero);

    // Push before anyone listens to onNetworkChanged.
    const initialPayload =
        '[{"name":"wlan0","addrs":["192.168.1.50/24"],"is_default":true,"is_up":true}]';
    await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .handlePlatformMessage(
          interfacesChannelName,
          codec.encodeSuccessEnvelope(initialPayload),
          (_) {},
        );
    expect(snapshots, [initialPayload]);

    // Subscribe to and cancel onNetworkChanged; interface sync must keep running.
    final sub = connectivity.onNetworkChanged.listen((_) {});
    await Future<void>.delayed(Duration.zero);
    await sub.cancel();

    const updatedPayload =
        '[{"name":"rmnet_data0","addrs":["10.1.2.3/24"],"is_default":true,"is_up":true}]';
    await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .handlePlatformMessage(
          interfacesChannelName,
          codec.encodeSuccessEnvelope(updatedPayload),
          (_) {},
        );
    expect(snapshots, [initialPayload, updatedPayload]);

    // After dispose, no further snapshots are forwarded.
    await connectivity.dispose();
    await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
        .handlePlatformMessage(
          interfacesChannelName,
          codec.encodeSuccessEnvelope('[]'),
          (_) {},
        );
    expect(snapshots, [initialPayload, updatedPayload]);
  });
}

import 'dart:async';
import 'dart:convert';

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/network_bridge.g.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

void main() {
  test('emits on path change events and supports multiple broadcast listeners', () async {
    var listenCount = 0;
    var cancelCount = 0;
    late StreamController<BridgeNetworkPathSnapshot> pathController;
    pathController = StreamController<BridgeNetworkPathSnapshot>(
      onListen: () => listenCount++,
      onCancel: () => cancelCount++,
    );

    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
    );
    expect(connectivity.onNetworkChanged.isBroadcast, isTrue);

    var countA = 0;
    var countB = 0;
    final subA = connectivity.onNetworkChanged.listen((_) => countA++);
    final subB = connectivity.onNetworkChanged.listen((_) => countB++);

    await Future<void>.delayed(Duration.zero);
    expect(listenCount, 1);

    // Initial baseline snapshot seeds filter without emitting.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: true,
        primaryInterface: 'en0:wifi',
        interfaces: ['en0:wifi'],
        gateways: ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(countA, 0);
    expect(countB, 0);

    // Two distinct path changes emit to both broadcast listeners.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: false,
        primaryInterface: 'pdp_ip0:cellular',
        interfaces: ['pdp_ip0:cellular'],
        gateways: ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
      ),
    );
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: false,
        primaryInterface: 'utun3:other',
        interfaces: ['utun3:other', 'pdp_ip0:cellular'],
        gateways: ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);

    expect(countA, 2);
    expect(countB, 2);

    await subA.cancel();
    expect(cancelCount, 0);
    await subB.cancel();
    expect(cancelCount, 1);
    await pathController.close();
  });

  test('tolerates MissingPluginException gracefully without throwing', () async {
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => Stream<BridgeNetworkPathSnapshot>.error(
        MissingPluginException('not registered'),
      ),
    );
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

  test('suppresses link-local and reorder churn even after churnWindow elapses', () async {
    var now = DateTime.utc(2026, 1, 1, 12);
    final pathController = StreamController<BridgeNetworkPathSnapshot>();
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
      filter: NetworkPathChangeFilter(clock: () => now),
    );

    var count = 0;
    final sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    // Seed baseline.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: true,
        primaryInterface: 'en0:wifi',
        interfaces: ['en0:wifi', 'pdp_ip0:cellular'],
        gateways: ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(count, 0);

    // Advance well past churnWindow (10s > 2s) and emit link-local + reorder churn.
    now = now.add(const Duration(seconds: 10));
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: false,
        primaryInterface: 'en0:wifi',
        interfaces: ['pdp_ip0:cellular', 'en0:wifi', 'en0:wifi'],
        gateways: ['fe80::1%en0', 'ff02::1', '::', '192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(count, 0);

    // Genuine gateway change emits.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        isInitial: false,
        primaryInterface: 'en0:wifi',
        interfaces: ['en0:wifi', 'pdp_ip0:cellular'],
        gateways: ['10.0.2.1'],
        isExpensive: false,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(count, 1);

    await sub.cancel();
    await pathController.close();
  });

  test('unsatisfied and lost reset baseline without emitting so reconnect emits', () async {
    final pathController = StreamController<BridgeNetworkPathSnapshot>();
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
    );

    var count = 0;
    final sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    final wifiInitial = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.satisfied,
      isInitial: true,
      primaryInterface: 'en0:wifi',
      interfaces: ['en0:wifi'],
      gateways: ['192.168.1.1'],
      isExpensive: false,
      isConstrained: false,
    );
    final wifi = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.satisfied,
      isInitial: false,
      primaryInterface: 'en0:wifi',
      interfaces: ['en0:wifi'],
      gateways: ['192.168.1.1'],
      isExpensive: false,
      isConstrained: false,
    );
    final unsatisfied = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.unsatisfied,
      isInitial: false,
    );
    final lost = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.lost,
      isInitial: false,
    );

    pathController.add(wifiInitial);
    pathController.add(unsatisfied);
    pathController.add(wifi);
    pathController.add(lost);
    pathController.add(wifi);
    await Future<void>.delayed(Duration.zero);

    expect(count, 2);

    await sub.cancel();
    await pathController.close();
  });

  test('startInterfaceSync encodes snapshots to JSON before onNetworkChanged listeners and until dispose', () async {
    final pathController = StreamController<BridgeNetworkPathSnapshot>.broadcast();
    final ifController = StreamController<BridgeNetworkInterfacesSnapshot>.broadcast();

    final snapshots = <String>[];
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
      interfacesStreamFactory: () => ifController.stream,
      onInterfacesChanged: snapshots.add,
    );
    connectivity.startInterfaceSync();
    await Future<void>.delayed(Duration.zero);

    ifController.add(
      BridgeNetworkInterfacesSnapshot(
        interfaces: [
          BridgeNetworkInterface(
            name: 'wlan0',
            addrs: ['192.168.1.50/24'],
            isDefault: true,
            isUp: true,
            isLoopback: false,
            isPointToPoint: false,
          ),
        ],
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(snapshots.length, 1);
    expect(jsonDecode(snapshots[0]), [
      {
        'name': 'wlan0',
        'addrs': ['192.168.1.50/24'],
        'is_default': true,
        'is_up': true,
        'is_loopback': false,
        'is_point_to_point': false,
      },
    ]);

    // Subscribe to and cancel onNetworkChanged; interface sync must keep running.
    final sub = connectivity.onNetworkChanged.listen((_) {});
    await Future<void>.delayed(Duration.zero);
    await sub.cancel();

    ifController.add(
      BridgeNetworkInterfacesSnapshot(
        interfaces: [
          BridgeNetworkInterface(
            name: 'tun0',
            addrs: ['10.8.0.2/24'],
            isDefault: true,
            isUp: true,
            isLoopback: false,
            isPointToPoint: true,
          ),
        ],
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(snapshots.length, 2);
    expect(jsonDecode(snapshots[1]), [
      {
        'name': 'tun0',
        'addrs': ['10.8.0.2/24'],
        'is_default': true,
        'is_up': true,
        'is_loopback': false,
        'is_point_to_point': true,
      },
    ]);

    // After dispose, no further snapshots are forwarded.
    await connectivity.dispose();
    ifController.add(BridgeNetworkInterfacesSnapshot(interfaces: const []));
    await Future<void>.delayed(Duration.zero);
    expect(snapshots.length, 2);

    await pathController.close();
    await ifController.close();
  });
}

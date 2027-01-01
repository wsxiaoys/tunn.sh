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

    // First snapshot seeds baseline without emitting.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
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

  test('first snapshot offline seeds baseline without emitting, then online emits, and re-listen resets baseline', () async {
    late StreamController<BridgeNetworkPathSnapshot> pathController;
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () {
        pathController = StreamController<BridgeNetworkPathSnapshot>();
        return pathController.stream;
      },
    );

    final wifi = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.satisfied,
      primaryInterface: 'en0:wifi',
      interfaces: ['en0:wifi'],
      gateways: ['192.168.1.1'],
      isExpensive: false,
      isConstrained: false,
    );
    final cell = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.satisfied,
      primaryInterface: 'pdp_ip0:cellular',
      interfaces: ['pdp_ip0:cellular'],
      gateways: ['10.0.0.1'],
      isExpensive: true,
      isConstrained: false,
    );
    final lost = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.lost,
    );

    var count = 0;
    var sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    // Cold-start offline seeds baseline without emitting.
    pathController.add(lost);
    await Future<void>.delayed(Duration.zero);
    expect(count, 0);

    // First online transition emits.
    pathController.add(wifi);
    await Future<void>.delayed(Duration.zero);
    expect(count, 1);

    // Cancel and re-listen: baseline resets so first snapshot on new stream does not emit.
    await sub.cancel();
    await pathController.close();

    sub = connectivity.onNetworkChanged.listen((_) => count++);
    await Future<void>.delayed(Duration.zero);

    pathController.add(wifi);
    await Future<void>.delayed(Duration.zero);
    expect(count, 1);

    // Subsequent distinct path emits.
    pathController.add(cell);
    await Future<void>.delayed(Duration.zero);
    expect(count, 2);

    await sub.cancel();
    await pathController.close();
  });

  test('snapshot carrying interfacesSnapshot invokes onInterfacesChanged, then onNat64PrefixChanged, synchronously BEFORE onNetworkChanged', () async {
    final pathController = StreamController<BridgeNetworkPathSnapshot>();
    final order = <String>[];
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
      onInterfacesChanged: (String json) {
        final decoded = jsonDecode(json) as List<dynamic>;
        final name = decoded.isEmpty
            ? 'empty'
            : (decoded.first as Map<String, dynamic>)['name'];
        order.add('ifaces:$name');
      },
      onNat64PrefixChanged: (String? prefix) {
        order.add('nat64:${prefix ?? "null"}');
      },
    );

    final sub = connectivity.onNetworkChanged.listen((_) {
      order.add('network_changed');
    });
    await Future<void>.delayed(Duration.zero);

    // Baseline snapshot with interfacesSnapshot flushes interfaces then NAT64 without firing onNetworkChanged.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        networkHandle: 100,
        interfaces: ['wlan0'],
        linkAddresses: ['192.168.1.10/24'],
        interfacesSnapshot: BridgeNetworkInterfacesSnapshot(
          interfaces: [
            BridgeNetworkInterface(
              name: 'wlan0',
              addrs: ['192.168.1.10/24'],
              isDefault: true,
              isUp: true,
              isLoopback: false,
              isPointToPoint: false,
            ),
          ],
        ),
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(order, ['ifaces:wlan0', 'nat64:null']);

    // Roam snapshot to IPv6-only cellular with NAT64 must flush interfaces -> nat64 -> onNetworkChanged.
    pathController.add(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        networkHandle: 200,
        interfaces: ['rmnet_data0'],
        linkAddresses: ['2001:db8:c0de::9/64'],
        interfacesSnapshot: BridgeNetworkInterfacesSnapshot(
          interfaces: [
            BridgeNetworkInterface(
              name: 'rmnet_data0',
              addrs: ['2001:db8:c0de::9/64'],
              isDefault: true,
              isUp: true,
              isLoopback: false,
              isPointToPoint: false,
            ),
          ],
          nat64Prefix: '64:ff9b::/96',
        ),
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(order, [
      'ifaces:wlan0',
      'nat64:null',
      'ifaces:rmnet_data0',
      'nat64:64:ff9b::/96',
      'network_changed',
    ]);

    await sub.cancel();
    await pathController.close();
  });

  test('startInterfaceSync invokes onInterfacesChanged strictly before onNat64PrefixChanged', () async {
    final ifController = StreamController<BridgeNetworkInterfacesSnapshot>.broadcast();
    final order = <String>[];
    final connectivity = NativeNetworkConnectivity(
      interfacesStreamFactory: () => ifController.stream,
      onInterfacesChanged: (String json) {
        final decoded = jsonDecode(json) as List<dynamic>;
        final name = decoded.isEmpty
            ? 'empty'
            : (decoded.first as Map<String, dynamic>)['name'];
        order.add('ifaces:$name');
      },
      onNat64PrefixChanged: (String? prefix) {
        order.add('nat64:${prefix ?? "null"}');
      },
    );
    connectivity.startInterfaceSync();
    await Future<void>.delayed(Duration.zero);

    ifController.add(
      BridgeNetworkInterfacesSnapshot(
        interfaces: [
          BridgeNetworkInterface(
            name: 'rmnet_data0',
            addrs: ['2001:db8:c0de::1/64'],
            isDefault: true,
            isUp: true,
            isLoopback: false,
            isPointToPoint: false,
          ),
        ],
        nat64Prefix: '64:ff9b::/96',
      ),
    );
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
    expect(order, [
      'ifaces:rmnet_data0',
      'nat64:64:ff9b::/96',
      'ifaces:wlan0',
      'nat64:null',
    ]);

    await connectivity.dispose();
    ifController.add(
      BridgeNetworkInterfacesSnapshot(
        interfaces: const [],
        nat64Prefix: '64:ff9b::/96',
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(order, hasLength(4));
    await ifController.close();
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

    final wifi = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.satisfied,
      primaryInterface: 'en0:wifi',
      interfaces: ['en0:wifi'],
      gateways: ['192.168.1.1'],
      isExpensive: false,
      isConstrained: false,
    );
    final unsatisfied = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.unsatisfied,
    );
    final lost = BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.lost,
    );

    pathController.add(wifi);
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

  test('startInterfaceSync is a no-op when supportsInterfaceSync is false', () async {
    var factoryCalls = 0;
    final connectivity = NativeNetworkConnectivity(
      interfacesStreamFactory: () {
        factoryCalls += 1;
        return const Stream<BridgeNetworkInterfacesSnapshot>.empty();
      },
      supportsInterfaceSync: false,
      onInterfacesChanged: (_) {},
    );
    connectivity.startInterfaceSync();
    await Future<void>.delayed(Duration.zero);
    expect(factoryCalls, 0);
    await connectivity.dispose();
  });

  test('dispose delivers onDone to active subscribers, cancels upstream subscriptions, and is idempotent', () async {
    var pathCancels = 0;
    var ifCancels = 0;
    final pathController = StreamController<BridgeNetworkPathSnapshot>(
      onCancel: () => pathCancels++,
    );
    final ifController = StreamController<BridgeNetworkInterfacesSnapshot>(
      onCancel: () => ifCancels++,
    );
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathController.stream,
      interfacesStreamFactory: () => ifController.stream,
      onInterfacesChanged: (_) {},
    );
    connectivity.startInterfaceSync();

    final done = Completer<void>();
    final events = <void>[];
    connectivity.onNetworkChanged.listen(
      events.add,
      onDone: done.complete,
    );
    await Future<void>.delayed(Duration.zero);

    await connectivity.dispose();
    await done.future;

    expect(events, isEmpty);
    expect(pathCancels, 1);
    expect(ifCancels, 1);

    // Calling dispose again is a safe no-op.
    await connectivity.dispose();
    expect(pathCancels, 1);
    expect(ifCancels, 1);

    await pathController.close();
    await ifController.close();
  });

  test('onNetworkChanged after dispose returns a broadcast empty stream without invoking pathStreamFactory', () async {
    var pathFactoryCalls = 0;
    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () {
        pathFactoryCalls++;
        return const Stream<BridgeNetworkPathSnapshot>.empty();
      },
    );

    await connectivity.dispose();

    final stream = connectivity.onNetworkChanged;
    expect(stream.isBroadcast, isTrue);

    final done = Completer<void>();
    final events = <void>[];
    stream.listen(events.add, onDone: done.complete);
    await done.future;

    expect(events, isEmpty);
    expect(pathFactoryCalls, 0);
  });

  test('buffered path and interface events arriving after dispose do not emit or invoke onInterfacesChanged', () async {
    final pathStream = _LateDeliveryStream<BridgeNetworkPathSnapshot>();
    final ifStream = _LateDeliveryStream<BridgeNetworkInterfacesSnapshot>();
    final ifaceSnapshots = <String>[];
    final networkEvents = <void>[];
    final networkErrors = <Object>[];

    final connectivity = NativeNetworkConnectivity(
      pathStreamFactory: () => pathStream,
      interfacesStreamFactory: () => ifStream,
      onInterfacesChanged: ifaceSnapshots.add,
    );
    connectivity.startInterfaceSync();

    final done = Completer<void>();
    connectivity.onNetworkChanged.listen(
      networkEvents.add,
      onError: networkErrors.add,
      onDone: done.complete,
    );
    await Future<void>.delayed(Duration.zero);

    // Seed baseline so a subsequent distinct snapshot would emit if not disposed.
    pathStream.emit(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        primaryInterface: 'en0:wifi',
        interfaces: ['en0:wifi'],
        gateways: ['192.168.1.1'],
        isExpensive: false,
        isConstrained: false,
      ),
    );
    await Future<void>.delayed(Duration.zero);
    expect(networkEvents, isEmpty);

    await connectivity.dispose();
    await done.future;
    expect(pathStream.cancelled, isTrue);
    expect(ifStream.cancelled, isTrue);

    // Simulate buffered native events arriving after dispose.
    pathStream.emit(
      BridgeNetworkPathSnapshot(
        status: BridgeNetworkPathStatus.satisfied,
        primaryInterface: 'pdp_ip0:cellular',
        interfaces: ['pdp_ip0:cellular'],
        gateways: ['10.0.0.1'],
        isExpensive: true,
        isConstrained: false,
        interfacesSnapshot: BridgeNetworkInterfacesSnapshot(
          interfaces: [
            BridgeNetworkInterface(
              name: 'rmnet0',
              addrs: ['10.0.0.2/24'],
              isDefault: true,
              isUp: true,
              isLoopback: false,
              isPointToPoint: false,
            ),
          ],
        ),
      ),
    );
    pathStream.emitError(StateError('late native error'), StackTrace.empty);
    ifStream.emit(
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

    expect(networkEvents, isEmpty);
    expect(networkErrors, isEmpty);
    expect(ifaceSnapshots, isEmpty);
  });
}

class _LateDeliveryStream<T> extends Stream<T> {
  void Function(T)? _onData;
  void Function(Object, StackTrace)? _onError;
  bool cancelled = false;

  void emit(T event) => _onData?.call(event);

  void emitError(Object error, StackTrace stackTrace) =>
      _onError?.call(error, stackTrace);

  @override
  StreamSubscription<T> listen(
    void Function(T event)? onData, {
    Function? onError,
    void Function()? onDone,
    bool? cancelOnError,
  }) {
    _onData = onData;
    if (onError is void Function(Object, StackTrace)) {
      _onError = onError;
    }
    return _LateDeliverySubscription<T>(() => cancelled = true);
  }
}

class _LateDeliverySubscription<T> implements StreamSubscription<T> {
  _LateDeliverySubscription(this._onCancel);

  final void Function() _onCancel;

  @override
  Future<void> cancel() async => _onCancel();

  @override
  void onData(void Function(T data)? handleData) {}

  @override
  void onDone(void Function()? handleDone) {}

  @override
  void onError(Function? handleError) {}

  @override
  void pause([Future<void>? resumeSignal]) {}

  @override
  void resume() {}

  @override
  bool get isPaused => false;

  @override
  Future<E> asFuture<E>([E? futureValue]) => Completer<E>().future;
}

import 'dart:async';
import 'dart:convert';
import 'dart:math';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/platform/network_bridge.g.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';
import 'package:tunn_app/features/terminal/domain/network_path_fingerprint.dart';

/// Reference model of [NetworkPathChangeFilter] + [NativeNetworkConnectivity]
/// baseline & causal-ordering semantics used to cross-check stateful PBT runs.
class _FilterModel {
  _FilterModel(this.churnWindow);

  final Duration churnWindow;
  bool hasBaseline = false;
  String? connectivityLastCanonical;
  String? filterLastCanonical;
  String? filterPreviousCanonical;
  DateTime? filterLastActionableAt;

  void reset() {
    hasBaseline = false;
    connectivityLastCanonical = null;
    filterLastCanonical = null;
    filterPreviousCanonical = null;
    filterLastActionableAt = null;
  }

  /// Returns whether [NativeNetworkConnectivity] is expected to emit
  /// `onNetworkChanged` for [canonical] at [now].
  bool step(String canonical, DateTime now) {
    if (!hasBaseline) {
      hasBaseline = true;
      connectivityLastCanonical = canonical;
      filterLastCanonical = canonical;
      filterPreviousCanonical = null;
      filterLastActionableAt = now;
      return false;
    }

    if (canonical == 'unsatisfied' || canonical == 'lost') {
      connectivityLastCanonical = canonical;
      filterLastCanonical = canonical;
      filterPreviousCanonical = null;
      filterLastActionableAt = now;
      return false;
    }

    if (canonical == connectivityLastCanonical) {
      return false;
    }

    final last = filterLastCanonical;
    final lastAt = filterLastActionableAt;
    if (last != null && lastAt != null) {
      final diff = now.difference(lastAt);
      if (diff >= Duration.zero && diff < churnWindow) {
        if (canonical == last) {
          return false;
        }
        if (filterPreviousCanonical != null &&
            canonical == filterPreviousCanonical) {
          return false;
        }
      }
    }

    connectivityLastCanonical = canonical;
    filterPreviousCanonical = filterLastCanonical;
    filterLastCanonical = canonical;
    filterLastActionableAt = now;
    return true;
  }
}

List<T> _shuffled<T>(Random rng, List<T> items) {
  final out = List<T>.from(items);
  for (var i = out.length - 1; i > 0; i--) {
    final j = rng.nextInt(i + 1);
    final tmp = out[i];
    out[i] = out[j];
    out[j] = tmp;
  }
  return out;
}

const _noiseAddrs = <String>[
  'fe80::1',
  'fe80::1%en0',
  '[fe80::abcd%wlan0]:0',
  'fe80::dead:beef/64',
  'ff02::1',
  'ff02::fb%en0',
  '::',
  '::/128',
  '  ',
];

const _applePrimaryIfaces = <String>[
  'en0:wifi',
  'pdp_ip0:cellular',
  'en5:wiredEthernet',
  'utun3:other',
];

const _appleGateways = <String>[
  '192.168.1.1',
  '10.0.0.1',
  '172.20.10.1',
  '2001:db8::1',
];

const _androidIfaces = <String>['wlan0', 'rmnet_data0', 'tun0', 'eth0'];
const _androidAddrs = <String>[
  '192.168.1.10/24',
  '10.0.2.44/24',
  '100.64.0.9/32',
  '2001:db8:1::10/64',
];
const _androidRoutes = <String>[
  '0.0.0.0/0->192.168.1.1@wlan0',
  '0.0.0.0/0->10.0.2.1@wlan0',
  '0.0.0.0/0->100.64.0.1@rmnet_data0',
];
const _androidCaps = <String>[
  'INTERNET',
  'VALIDATED',
  'WIFI',
  'CELLULAR',
  'VPN',
];

const _androidNat64Prefixes = <String?>[
  null,
  '64:ff9b::/96',
  '2001:db8:64::/96',
];

BridgeNetworkInterfacesSnapshot _makeInterfacesSnapshot(
  Random rng,
  int seq,
) {
  final ifaceName = 'if_$seq';
  return BridgeNetworkInterfacesSnapshot(
    interfaces: <BridgeNetworkInterface>[
      BridgeNetworkInterface(
        name: ifaceName,
        addrs: <String>[_androidAddrs[rng.nextInt(_androidAddrs.length)]],
        isDefault: true,
        isUp: true,
        isLoopback: false,
        isPointToPoint: rng.nextBool(),
      ),
    ],
    nat64Prefix: _androidNat64Prefixes[rng.nextInt(_androidNat64Prefixes.length)],
  );
}

BridgeNetworkPathSnapshot _genAppleSnapshot(
  Random rng, {
  bool forceOnline = false,
  int? ifaceSeq,
}) {
  if (!forceOnline && rng.nextInt(5) == 0) {
    return BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.unsatisfied,
      interfacesSnapshot: ifaceSeq != null
          ? _makeInterfacesSnapshot(rng, ifaceSeq)
          : null,
    );
  }
  final primary = _applePrimaryIfaces[rng.nextInt(_applePrimaryIfaces.length)];
  final ifaces = <String>[primary];
  if (rng.nextBool()) {
    ifaces.add(_applePrimaryIfaces[rng.nextInt(_applePrimaryIfaces.length)]);
  }
  final gws = <String>[_appleGateways[rng.nextInt(_appleGateways.length)]];
  if (rng.nextBool()) {
    gws.add(_noiseAddrs[rng.nextInt(_noiseAddrs.length)]);
  }
  return BridgeNetworkPathSnapshot(
    status: BridgeNetworkPathStatus.satisfied,
    primaryInterface: primary,
    interfaces: _shuffled(rng, ifaces),
    gateways: _shuffled(rng, gws),
    isExpensive: rng.nextBool(),
    isConstrained: rng.nextBool(),
    interfacesSnapshot: ifaceSeq != null
        ? _makeInterfacesSnapshot(rng, ifaceSeq)
        : null,
  );
}

BridgeNetworkPathSnapshot _genAndroidSnapshot(
  Random rng, {
  bool forceOnline = false,
  int? ifaceSeq,
}) {
  if (!forceOnline && rng.nextInt(5) == 0) {
    return BridgeNetworkPathSnapshot(
      status: BridgeNetworkPathStatus.lost,
      interfacesSnapshot: ifaceSeq != null
          ? _makeInterfacesSnapshot(rng, ifaceSeq)
          : null,
    );
  }
  final handle = 100 + rng.nextInt(4) * 100;
  final iface = _androidIfaces[rng.nextInt(_androidIfaces.length)];
  final addrs = <String>[_androidAddrs[rng.nextInt(_androidAddrs.length)]];
  if (rng.nextBool()) {
    addrs.add(_noiseAddrs[rng.nextInt(_noiseAddrs.length)]);
  }
  final routes = <String>[_androidRoutes[rng.nextInt(_androidRoutes.length)]];
  final caps = <String>[
    'INTERNET',
    _androidCaps[rng.nextInt(_androidCaps.length)],
  ];
  return BridgeNetworkPathSnapshot(
    status: BridgeNetworkPathStatus.satisfied,
    networkHandle: handle,
    interfaces: <String>[iface],
    linkAddresses: _shuffled(rng, addrs),
    routes: _shuffled(rng, routes),
    capabilities: _shuffled(rng, caps),
    interfacesSnapshot: ifaceSeq != null
        ? _makeInterfacesSnapshot(rng, ifaceSeq)
        : null,
  );
}

/// Returns a semantically equivalent copy of [base] with shuffled lists,
/// duplicated items, and injected non-actionable IPv6 link-local / multicast /
/// unspecified noise literals.
BridgeNetworkPathSnapshot _perturbWithNoise(
  Random rng,
  BridgeNetworkPathSnapshot base, {
  BridgeNetworkInterfacesSnapshot? interfacesSnapshot,
}) {
  List<String> noisyList(List<String> src, {bool allowAddrNoise = true}) {
    final out = List<String>.from(src);
    if (out.isNotEmpty && rng.nextBool()) {
      out.add(out[rng.nextInt(out.length)]); // duplicate
    }
    if (allowAddrNoise) {
      final count = 1 + rng.nextInt(3);
      for (var i = 0; i < count; i++) {
        out.add(_noiseAddrs[rng.nextInt(_noiseAddrs.length)]);
      }
    }
    return _shuffled(rng, out);
  }

  return BridgeNetworkPathSnapshot(
    status: base.status,
    networkHandle: base.networkHandle,
    primaryInterface: base.primaryInterface,
    interfaces: noisyList(base.interfaces, allowAddrNoise: false),
    gateways: noisyList(base.gateways),
    linkAddresses: noisyList(base.linkAddresses),
    routes: noisyList(base.routes, allowAddrNoise: false),
    capabilities: noisyList(base.capabilities, allowAddrNoise: false),
    isExpensive: base.isExpensive,
    isConstrained: base.isConstrained,
    interfacesSnapshot: interfacesSnapshot,
  );
}

String _canonicalOf(BridgeNetworkPathSnapshot s) {
  final statusToken = switch (s.status) {
    BridgeNetworkPathStatus.satisfied => 'satisfied',
    BridgeNetworkPathStatus.unsatisfied => 'unsatisfied',
    BridgeNetworkPathStatus.lost => 'lost',
  };
  return canonicalNetworkPathSnapshot(
    status: statusToken,
    networkHandle: s.networkHandle,
    primaryInterface: s.primaryInterface,
    interfaces: s.interfaces,
    gateways: s.gateways,
    linkAddresses: s.linkAddresses,
    routes: s.routes,
    capabilities: s.capabilities,
    isExpensive: s.isExpensive,
    isConstrained: s.isConstrained,
  );
}

void main() {
  test(
    'stateful PBT: NativeNetworkConnectivity + NetworkPathChangeFilter invariants across 100 seeds x 100 steps',
    () async {
      const numSeeds = 100;
      const numSteps = 100;
      const churnWindow = Duration(seconds: 2);

      for (var seed = 1; seed <= numSeeds; seed++) {
        final rng = Random(seed);
        final trace = <String>[];
        var now = DateTime.utc(2026, 1, 1, 12);

        StreamController<BridgeNetworkPathSnapshot>? pathController;
        final ifController =
            StreamController<BridgeNetworkInterfacesSnapshot>.broadcast(
              sync: true,
            );

        final eventLog = <String>[];
        var changeCount = 0;
        var currentStepSeq = 0;

        final connectivity = NativeNetworkConnectivity(
          pathStreamFactory: () {
            pathController = StreamController<BridgeNetworkPathSnapshot>(
              sync: true,
            );
            return pathController!.stream;
          },
          interfacesStreamFactory: () => ifController.stream,
          filter: NetworkPathChangeFilter(
            clock: () => now,
          ),
          onInterfacesChanged: (String json) {
            final decoded = jsonDecode(json) as List<dynamic>;
            final name = decoded.isEmpty
                ? 'empty'
                : (decoded.first as Map<String, dynamic>)['name'];
            eventLog.add('iface:$name');
          },
          onNat64PrefixChanged: (String? prefix) {
            eventLog.add('nat64:${prefix ?? "null"}');
          },
        );

        connectivity.startInterfaceSync();

        final model = _FilterModel(churnWindow);
        StreamSubscription<void>? sub;
        BridgeNetworkPathSnapshot? lastSnapshot;
        var isFirstSnapshotSinceListen = true;

        void attachListener() {
          sub = connectivity.onNetworkChanged.listen((_) {
            changeCount++;
            eventLog.add('change:$currentStepSeq');
          });
          model.reset();
          isFirstSnapshotSinceListen = true;
          lastSnapshot = null;
        }

        attachListener();

        for (var step = 0; step < numSteps; step++) {
          currentStepSeq = step;
          final roll = rng.nextInt(100);

          if (roll < 10) {
            // Advance virtual clock (mix of sub-window and post-window).
            final deltas = <Duration>[
              const Duration(milliseconds: 50),
              const Duration(milliseconds: 500),
              const Duration(milliseconds: 1999),
              const Duration(seconds: 2),
              const Duration(seconds: 5),
            ];
            final dt = deltas[rng.nextInt(deltas.length)];
            now = now.add(dt);
            trace.add('step=$step advance(${dt.inMilliseconds}ms)');
            continue;
          }

          if (roll < 16) {
            // Cancel and re-listen: baseline must cleanly reset.
            trace.add('step=$step relisten');
            await sub?.cancel();
            await pathController?.close();
            attachListener();
            continue;
          }

          if (roll < 24) {
            // Independent networkInterfacesEvents emission.
            final seq = 10000 + step;
            final beforeChanges = changeCount;
            final logStart = eventLog.length;
            final ifSnap = _makeInterfacesSnapshot(rng, seq);
            ifController.add(ifSnap);
            expect(
              changeCount,
              beforeChanges,
              reason: 'seed=$seed step=$step: interface sync emitted change',
            );
            expect(
              eventLog.sublist(logStart),
              <String>['iface:if_$seq', 'nat64:${ifSnap.nat64Prefix ?? "null"}'],
              reason: 'seed=$seed step=$step: interface sync ordering violated',
            );
            trace.add('step=$step iface-stream(if_$seq)');
            continue;
          }

          // Generate a path snapshot (either noise perturbation of last,
          // Apple-style, or Android-style).
          final attachIfaces = rng.nextBool();
          final ifaceSeq = attachIfaces ? step : null;
          late final BridgeNetworkPathSnapshot snap;
          var isNoisePerturbation = false;

          if (roll < 42 &&
              lastSnapshot != null &&
              lastSnapshot!.status == BridgeNetworkPathStatus.satisfied) {
            isNoisePerturbation = true;
            snap = _perturbWithNoise(
              rng,
              lastSnapshot!,
              interfacesSnapshot: ifaceSeq != null
                  ? _makeInterfacesSnapshot(rng, ifaceSeq)
                  : null,
            );
            trace.add('step=$step noise-perturb(ifaces=$attachIfaces)');
          } else if (rng.nextBool()) {
            snap = _genAppleSnapshot(rng, ifaceSeq: ifaceSeq);
            trace.add('step=$step apple(${snap.status.name} ifaces=$attachIfaces)');
          } else {
            snap = _genAndroidSnapshot(rng, ifaceSeq: ifaceSeq);
            trace.add('step=$step android(${snap.status.name} ifaces=$attachIfaces)');
          }

          final canonical = _canonicalOf(snap);
          final expectedEmit = model.step(canonical, now);
          final beforeChanges = changeCount;
          final logStart = eventLog.length;

          pathController!.add(snap);

          final emitted = changeCount > beforeChanges;
          final newEvents = eventLog.sublist(logStart);

          // Invariant 1: Baseline Invariant.
          if (isFirstSnapshotSinceListen) {
            expect(
              emitted,
              isFalse,
              reason:
                  'seed=$seed step=$step: first snapshot after listen fired onNetworkChanged\ntrace: $trace',
            );
            isFirstSnapshotSinceListen = false;
          }

          // Invariant 2: Causal Ordering Invariant.
          if (attachIfaces) {
            final expectedPrefix = snap.interfacesSnapshot!.nat64Prefix ?? 'null';
            expect(
              newEvents.take(2).toList(),
              <String>['iface:if_$step', 'nat64:$expectedPrefix'],
              reason:
                  'seed=$seed step=$step: onInterfacesChanged -> onNat64PrefixChanged ordering violated: $newEvents\ntrace: $trace',
            );
            if (emitted) {
              expect(
                newEvents,
                <String>['iface:if_$step', 'nat64:$expectedPrefix', 'change:$step'],
                reason:
                    'seed=$seed step=$step: causal ordering violated: $newEvents\ntrace: $trace',
              );
            }
          }

          // Invariant 3: Semantic Idempotency.
          if (isNoisePerturbation) {
            expect(
              emitted,
              isFalse,
              reason:
                  'seed=$seed step=$step: semantic noise/reorder fired onNetworkChanged\ntrace: $trace',
            );
          }

          // Invariant 4a: Offline Suppression.
          if (snap.status == BridgeNetworkPathStatus.unsatisfied ||
              snap.status == BridgeNetworkPathStatus.lost) {
            expect(
              emitted,
              isFalse,
              reason:
                  'seed=$seed step=$step: offline status ${snap.status} fired onNetworkChanged\ntrace: $trace',
            );
          }

          // Exact model agreement (covers cooldown/oscillation + offline recovery).
          expect(
            emitted,
            expectedEmit,
            reason:
                'seed=$seed step=$step: emitted=$emitted != expected=$expectedEmit (canonical=$canonical)\ntrace: ${trace.skip(max(0, trace.length - 15)).toList()}',
          );

          lastSnapshot = snap;
        }

        await sub?.cancel();
        await pathController?.close();
        await connectivity.dispose();
        await ifController.close();
      }
    },
  );

  test(
    'PBT: offline recovery to the exact same network always fires onNetworkChanged across 50 seeds',
    () async {
      for (var seed = 1; seed <= 50; seed++) {
        final rng = Random(seed + 1000);
        var now = DateTime.utc(2026, 1, 1, 12);
        final pathController = StreamController<BridgeNetworkPathSnapshot>(
          sync: true,
        );
        final connectivity = NativeNetworkConnectivity(
          pathStreamFactory: () => pathController.stream,
          filter: NetworkPathChangeFilter(clock: () => now),
        );

        var changes = 0;
        final sub = connectivity.onNetworkChanged.listen((_) => changes++);

        final online = rng.nextBool()
            ? _genAppleSnapshot(rng, forceOnline: true)
            : _genAndroidSnapshot(rng, forceOnline: true);
        final offline = BridgeNetworkPathSnapshot(
          status: rng.nextBool()
              ? BridgeNetworkPathStatus.lost
              : BridgeNetworkPathStatus.unsatisfied,
        );

        // Seed baseline with online snapshot.
        pathController.add(online);
        expect(changes, 0, reason: 'seed=$seed: baseline emitted');

        // Drop offline (even within churnWindow).
        now = now.add(Duration(milliseconds: rng.nextInt(500)));
        pathController.add(offline);
        expect(changes, 0, reason: 'seed=$seed: offline emitted');

        // Recover back to exact same (possibly noise-perturbed) network.
        now = now.add(Duration(milliseconds: rng.nextInt(500)));
        pathController.add(_perturbWithNoise(rng, online));
        expect(
          changes,
          1,
          reason:
              'seed=$seed: recovery from ${offline.status} back to same network did not fire onNetworkChanged',
        );

        await sub.cancel();
        await connectivity.dispose();
        await pathController.close();
      }
    },
  );

  test(
    'PBT: suppressed A -> B -> A oscillation converges back to A on post-window refresh across 50 seeds',
    () async {
      for (var seed = 1; seed <= 50; seed++) {
        final rng = Random(seed + 2000);
        var now = DateTime.utc(2026, 1, 1, 12);
        final pathController = StreamController<BridgeNetworkPathSnapshot>(
          sync: true,
        );
        final connectivity = NativeNetworkConnectivity(
          pathStreamFactory: () => pathController.stream,
          filter: NetworkPathChangeFilter(clock: () => now),
        );

        var changes = 0;
        final sub = connectivity.onNetworkChanged.listen((_) => changes++);

        final netA = rng.nextBool()
            ? _genAppleSnapshot(rng, forceOnline: true)
            : _genAndroidSnapshot(rng, forceOnline: true);
        BridgeNetworkPathSnapshot netB;
        do {
          netB = rng.nextBool()
              ? _genAppleSnapshot(rng, forceOnline: true)
              : _genAndroidSnapshot(rng, forceOnline: true);
        } while (_canonicalOf(netB) == _canonicalOf(netA));

        // 1. Seed baseline A.
        pathController.add(netA);
        expect(changes, 0, reason: 'seed=$seed: baseline emitted');

        // 2. Switch to B within churnWindow -> actionable (app binds to B).
        now = now.add(const Duration(milliseconds: 400));
        pathController.add(netB);
        expect(changes, 1, reason: 'seed=$seed: switch A -> B did not emit');

        // 3. Rapid flip back to A within churnWindow -> suppressed oscillation.
        now = now.add(const Duration(milliseconds: 400));
        pathController.add(_perturbWithNoise(rng, netA));
        expect(changes, 1, reason: 'seed=$seed: rapid A -> B -> A was not suppressed');

        // 4. Device stays on A; after churnWindow expires, a refresh of A MUST
        //    emit onNetworkChanged so the app converges from B back to A.
        now = now.add(
          NetworkPathChangeFilter.defaultChurnWindow +
              const Duration(milliseconds: 100),
        );
        pathController.add(_perturbWithNoise(rng, netA));
        expect(
          changes,
          2,
          reason:
              'seed=$seed: post-window refresh of A did not converge after suppressed A -> B -> A',
        );

        await sub.cancel();
        await connectivity.dispose();
        await pathController.close();
      }
    },
  );
}

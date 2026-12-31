import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/platform/vpn_bridge.g.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';

class _FakeVpnHostApi extends TunnVpnHostApi {
  final List<String> calls = <String>[];
  BridgeVpnStartConfig? lastStartConfig;
  List<BridgeVpnNode>? lastUpdatedNodes;
  String? lastSetExitNode;
  String? lastRoutePolicy;
  List<String>? lastRewriteHosts;
  bool? lastDebugLogEnabled;

  BridgeVpnSnapshot stateToReturn = BridgeVpnSnapshot(
    status: BridgeVpnStatus.disconnected,
    profileInstalled: true,
    exitStatus: '',
    routePolicy: '',
  );
  BridgeVpnInstallResult installResultToReturn =
      BridgeVpnInstallResult.installed;
  BridgeVpnSnapshot startResultToReturn = BridgeVpnSnapshot(
    status: BridgeVpnStatus.connected,
    profileInstalled: true,
    exitNode: 'tokyo-vps',
    exitStatus: 'direct-wan',
    routePolicy: 'bypass:86',
  );
  BridgeVpnSnapshot setExitResultToReturn = BridgeVpnSnapshot(
    status: BridgeVpnStatus.connected,
    profileInstalled: true,
    exitNode: 'frankfurt-01',
    exitStatus: 'direct',
    routePolicy: '',
  );
  String? debugLogDirToReturn =
      '/var/mobile/Containers/Shared/AppGroup/tun-logs';
  Object? errorToThrow;

  void _maybeThrow() {
    if (errorToThrow != null) {
      throw errorToThrow!;
    }
  }

  @override
  Future<BridgeVpnSnapshot> getState() async {
    calls.add('getState');
    _maybeThrow();
    return stateToReturn;
  }

  @override
  Future<BridgeVpnInstallResult> installProfile() async {
    calls.add('installProfile');
    _maybeThrow();
    return installResultToReturn;
  }

  @override
  Future<BridgeVpnSnapshot> start(BridgeVpnStartConfig config) async {
    calls.add('start');
    lastStartConfig = config;
    _maybeThrow();
    return startResultToReturn;
  }

  @override
  Future<void> stop() async {
    calls.add('stop');
    _maybeThrow();
  }

  @override
  Future<void> updateNodes(List<BridgeVpnNode> nodes) async {
    calls.add('updateNodes');
    lastUpdatedNodes = nodes;
    _maybeThrow();
  }

  @override
  Future<BridgeVpnSnapshot> setExit(String nodeName) async {
    calls.add('setExit');
    lastSetExitNode = nodeName;
    _maybeThrow();
    return setExitResultToReturn;
  }

  @override
  Future<void> setRoutePolicy(String policy) async {
    calls.add('setRoutePolicy');
    lastRoutePolicy = policy;
    _maybeThrow();
  }

  @override
  Future<void> setRewriteHosts(List<String> origins) async {
    calls.add('setRewriteHosts');
    lastRewriteHosts = origins;
    _maybeThrow();
  }

  @override
  Future<String?> configureDebugLog(bool enabled) async {
    calls.add('configureDebugLog');
    lastDebugLogEnabled = enabled;
    _maybeThrow();
    return debugLogDirToReturn;
  }

  @override
  Future<void> clearDebugLog() async {
    calls.add('clearDebugLog');
    _maybeThrow();
  }
}

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('SystemVpnSnapshot & enums', () {
    test('maps BridgeVpnStatus values cleanly', () {
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.disconnected),
        SystemVpnStatus.disconnected,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.connecting),
        SystemVpnStatus.connecting,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.reasserting),
        SystemVpnStatus.connecting,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.connected),
        SystemVpnStatus.connected,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.disconnecting),
        SystemVpnStatus.disconnecting,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.invalid),
        SystemVpnStatus.invalid,
      );
      expect(
        SystemVpnStatus.fromBridge(BridgeVpnStatus.unavailable),
        SystemVpnStatus.unavailable,
      );
    });

    test('maps BridgeVpnInstallResult values cleanly', () {
      expect(
        SystemVpnInstallResult.fromBridge(
          BridgeVpnInstallResult.installed,
        ).isAllowed,
        isTrue,
      );
      expect(
        SystemVpnInstallResult.fromBridge(
          BridgeVpnInstallResult.alreadyInstalled,
        ).isAllowed,
        isTrue,
      );
      expect(
        SystemVpnInstallResult.fromBridge(BridgeVpnInstallResult.denied),
        SystemVpnInstallResult.denied,
      );
      expect(
        SystemVpnInstallResult.fromBridge(BridgeVpnInstallResult.unavailable),
        SystemVpnInstallResult.unavailable,
      );
    });

    test('fromBridge normalizes fields and trims whitespace', () {
      final snap = SystemVpnSnapshot.fromBridge(
        BridgeVpnSnapshot(
          status: BridgeVpnStatus.connected,
          profileInstalled: true,
          exitNode: ' tokyo-vps ',
          exitStatus: ' direct-wan ',
          routePolicy: ' bypass:86 ',
          lastError: '  ',
        ),
      );
      expect(snap.status, SystemVpnStatus.connected);
      expect(snap.profileInstalled, isTrue);
      expect(snap.exitNodeName, 'tokyo-vps');
      expect(snap.exitStatus, 'direct-wan');
      expect(snap.routePolicy, 'bypass:86');
      expect(snap.lastError, isNull);
    });

    test('SystemVpnStartConfig.toBridge encodes all fields', () {
      const config = SystemVpnStartConfig(
        relay: 'tunn.sh',
        keyPem: 'KEY',
        relayHostKey: 'ssh-ed25519 AAAA',
        nodes: [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 BBBB'},
        ],
        exitNode: 'tokyo-vps',
        routePolicy: 'bypass:86',
        rewriteHosts: ['laptop.tunn:22879'],
      );
      final bridge = config.toBridge();
      expect(bridge.relay, 'tunn.sh');
      expect(bridge.keyPem, 'KEY');
      expect(bridge.hostKeyLine, 'ssh-ed25519 AAAA');
      expect(bridge.nodes.length, 1);
      expect(bridge.nodes.first.name, 'tokyo-vps');
      expect(bridge.nodes.first.hostKey, 'ssh-ed25519 BBBB');
      expect(bridge.exitNode, 'tokyo-vps');
      expect(bridge.routePolicy, 'bypass:86');
      expect(bridge.rewriteHosts, ['laptop.tunn:22879']);
    });
  });

  group('PigeonSystemVpnService', () {
    test('gracefully degrades when native plugin is missing', () async {
      final service = PigeonSystemVpnService(
        messageChannelSuffix: 'test_missing',
      );
      addTearDown(service.dispose);

      expect(await service.getState(), SystemVpnSnapshot.unavailable);
      expect(
        await service.installProfile(),
        SystemVpnInstallResult.unavailable,
      );
      await service.stop();
      await service.updateNodes(const []);
      await service.setRoutePolicy('bypass:86');
      expect(await service.configureTunnelDebugLog(enabled: true), isNull);
      await service.clearTunnelDebugLog();
      await service.setRewriteHosts(const ['laptop.tunn:22879']);

      await expectLater(
        service.start(
          const SystemVpnStartConfig(
            relay: 'tunn.sh',
            keyPem: 'k',
            relayHostKey: '',
            nodes: [],
            exitNode: 'tokyo-vps',
          ),
        ),
        throwsA(isA<AppFailure>()),
      );
      await expectLater(
        service.setExit('tokyo-vps'),
        throwsA(isA<AppFailure>()),
      );

      final events = <SystemVpnSnapshot>[];
      final sub = service.stateStream.listen(events.add);
      await Future<void>.delayed(Duration.zero);
      await sub.cancel();
      expect(events, isEmpty);
    });

    test(
      'invokes TunnVpnHostApi methods and streams TunnVpnFlutterApi snapshots',
      () async {
        final fakeHost = _FakeVpnHostApi();
        const suffix = 'test_live';
        final service = PigeonSystemVpnService(
          hostApi: fakeHost,
          messageChannelSuffix: suffix,
        );
        addTearDown(service.dispose);

        final initial = await service.getState();
        expect(initial.status, SystemVpnStatus.disconnected);
        expect(initial.profileInstalled, isTrue);

        expect(
          await service.installProfile(),
          SystemVpnInstallResult.installed,
        );

        final started = await service.start(
          const SystemVpnStartConfig(
            relay: 'tunn.sh',
            keyPem: 'PEM',
            relayHostKey: 'HK',
            nodes: [
              {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 AAAA'},
            ],
            exitNode: 'tokyo-vps',
            routePolicy: 'bypass:86',
          ),
        );
        expect(started.status, SystemVpnStatus.connected);
        expect(started.exitNodeName, 'tokyo-vps');
        expect(started.exitStatus, 'direct-wan');
        expect(fakeHost.lastStartConfig?.nodes.first.name, 'tokyo-vps');
        expect(
          fakeHost.lastStartConfig?.nodes.first.hostKey,
          'ssh-ed25519 AAAA',
        );

        final switched = await service.setExit('frankfurt-01');
        expect(switched.exitNodeName, 'frankfurt-01');
        expect(switched.exitStatus, 'direct');
        expect(fakeHost.lastSetExitNode, 'frankfurt-01');

        await service.updateNodes(const [
          {'name': 'frankfurt-01', 'host_key': 'ssh-ed25519 BBBB'},
        ]);
        expect(fakeHost.lastUpdatedNodes?.length, 1);
        expect(fakeHost.lastUpdatedNodes?.first.name, 'frankfurt-01');
        expect(fakeHost.lastUpdatedNodes?.first.hostKey, 'ssh-ed25519 BBBB');

        await service.setRoutePolicy('only:86');
        expect(fakeHost.lastRoutePolicy, 'only:86');

        await service.setRewriteHosts(const [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);
        expect(fakeHost.lastRewriteHosts, [
          'laptop.tunn:22879',
          'mac.tunn:5173',
        ]);

        await service.stop();
        final logDir = await service.configureTunnelDebugLog(enabled: true);
        expect(logDir, '/var/mobile/Containers/Shared/AppGroup/tun-logs');
        expect(fakeHost.lastDebugLogEnabled, isTrue);
        await service.clearTunnelDebugLog();

        expect(fakeHost.calls, [
          'getState',
          'installProfile',
          'start',
          'setExit',
          'updateNodes',
          'setRoutePolicy',
          'setRewriteHosts',
          'stop',
          'configureDebugLog',
          'clearDebugLog',
        ]);

        // Simulate native TunnVpnFlutterApi.onStateChanged push over BinaryMessenger.
        final received = <SystemVpnSnapshot>[];
        final sub = service.stateStream.listen(received.add);
        final encoded = TunnVpnFlutterApi.pigeonChannelCodec.encodeMessage([
          BridgeVpnSnapshot(
            status: BridgeVpnStatus.disconnected,
            profileInstalled: true,
            exitStatus: '',
            routePolicy: '',
          ),
        ]);
        await TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
            .handlePlatformMessage(
              'dev.flutter.pigeon.tunn_app.TunnVpnFlutterApi.onStateChanged.$suffix',
              encoded,
              (_) {},
            );
        await Future<void>.delayed(Duration.zero);
        await sub.cancel();

        expect(received, [
          const SystemVpnSnapshot(
            status: SystemVpnStatus.disconnected,
            profileInstalled: true,
          ),
        ]);
      },
    );

    test(
      'preserves PlatformException(code: not_installed) as SystemVpnProfileNotInstalledException',
      () async {
        final fakeHost = _FakeVpnHostApi();
        final service = PigeonSystemVpnService(
          hostApi: fakeHost,
          messageChannelSuffix: 'test_not_installed',
        );
        addTearDown(service.dispose);

        const cfg = SystemVpnStartConfig(
          relay: 'tunn.sh',
          keyPem: 'PEM',
          relayHostKey: '',
          nodes: [],
          exitNode: 'tokyo-vps',
        );

        fakeHost.errorToThrow = PlatformException(
          code: 'not_installed',
          message: 'VPN permission has not been granted.',
        );
        await expectLater(
          service.start(cfg),
          throwsA(
            isA<SystemVpnProfileNotInstalledException>()
                .having(
                  (e) => e.message,
                  'message',
                  'VPN permission has not been granted.',
                )
                .having((e) => e, 'is AppFailure', isA<AppFailure>()),
          ),
        );

        fakeHost.errorToThrow = PlatformException(
          code: ' NOT_INSTALLED ',
          message: 'VPN profile is not installed.',
        );
        await expectLater(
          service.setExit('tokyo-vps'),
          throwsA(isA<SystemVpnProfileNotInstalledException>()),
        );

        fakeHost.errorToThrow = PlatformException(
          code: 'start_failed',
          message: 'dial timeout',
        );
        await expectLater(
          service.start(cfg),
          throwsA(
            isA<AppFailure>().having(
              (e) => e is SystemVpnProfileNotInstalledException,
              'isNotInstalled',
              isFalse,
            ),
          ),
        );
      },
    );
  });
}

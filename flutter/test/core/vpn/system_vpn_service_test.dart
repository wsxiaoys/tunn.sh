import 'dart:async';

import 'package:flutter/services.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/vpn/system_vpn_service.dart';

void main() {
  TestWidgetsFlutterBinding.ensureInitialized();

  group('SystemVpnSnapshot & enums', () {
    test('parses wire status values cleanly', () {
      expect(SystemVpnStatus.fromWire('disconnected'), SystemVpnStatus.disconnected);
      expect(SystemVpnStatus.fromWire('connecting'), SystemVpnStatus.connecting);
      expect(SystemVpnStatus.fromWire('reasserting'), SystemVpnStatus.connecting);
      expect(SystemVpnStatus.fromWire('connected'), SystemVpnStatus.connected);
      expect(SystemVpnStatus.fromWire('disconnecting'), SystemVpnStatus.disconnecting);
      expect(SystemVpnStatus.fromWire('invalid'), SystemVpnStatus.invalid);
      expect(SystemVpnStatus.fromWire('unavailable'), SystemVpnStatus.unavailable);
      expect(SystemVpnStatus.fromWire(null), SystemVpnStatus.disconnected);
    });

    test('parses install result values cleanly', () {
      expect(SystemVpnInstallResult.fromWire('installed').isAllowed, isTrue);
      expect(SystemVpnInstallResult.fromWire('already_installed').isAllowed, isTrue);
      expect(SystemVpnInstallResult.fromWire('denied'), SystemVpnInstallResult.denied);
      expect(SystemVpnInstallResult.fromWire('permission_denied'), SystemVpnInstallResult.denied);
      expect(SystemVpnInstallResult.fromWire('unavailable'), SystemVpnInstallResult.unavailable);
    });

    test('fromMap normalizes fields and trims whitespace', () {
      final snap = SystemVpnSnapshot.fromMap(const <Object?, Object?>{
        'status': 'connected',
        'profileInstalled': true,
        'exitNode': ' tokyo-vps ',
        'exitStatus': ' direct-wan ',
        'routePolicy': ' bypass:86 ',
        'lastError': '  ',
      });
      expect(snap.status, SystemVpnStatus.connected);
      expect(snap.profileInstalled, isTrue);
      expect(snap.exitNodeName, 'tokyo-vps');
      expect(snap.exitStatus, 'direct-wan');
      expect(snap.routePolicy, 'bypass:86');
      expect(snap.lastError, isNull);
    });

    test('SystemVpnStartConfig.toMap encodes all fields', () {
      const config = SystemVpnStartConfig(
        relay: 'tunn.sh',
        user: 'tunn.sh',
        keyPem: 'KEY',
        relayHostKey: 'ssh-ed25519 AAAA',
        nodes: [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 BBBB'},
        ],
        exitNode: 'tokyo-vps',
        routePolicy: 'bypass:86',
        upstreamDns: '1.1.1.1:53',
        rewriteHosts: ['laptop.tunn:22879'],
      );
      expect(config.toMap(), {
        'relay': 'tunn.sh',
        'user': 'tunn.sh',
        'keyPEM': 'KEY',
        'hostKeyLine': 'ssh-ed25519 AAAA',
        'nodes': [
          {'name': 'tokyo-vps', 'host_key': 'ssh-ed25519 BBBB'},
        ],
        'exitNode': 'tokyo-vps',
        'routePolicy': 'bypass:86',
        'upstreamDNS': '1.1.1.1:53',
        'rewriteHosts': ['laptop.tunn:22879'],
      });
    });
  });

  group('MethodChannelSystemVpnService', () {
    const channel = MethodChannel('test.tunn.sh/system_vpn');
    const eventChannel = EventChannel('test.tunn.sh/system_vpn/events');

    tearDown(() {
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockMethodCallHandler(channel, null);
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockStreamHandler(eventChannel, null);
    });

    test('gracefully degrades when native plugin is missing', () async {
      final service = MethodChannelSystemVpnService(
        methodChannel: channel,
        eventChannel: eventChannel,
      );

      expect(await service.getState(), SystemVpnSnapshot.unavailable);
      expect(await service.installProfile(), SystemVpnInstallResult.unavailable);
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
            user: 'tunn.sh',
            keyPem: 'k',
            relayHostKey: '',
            nodes: [],
            exitNode: 'tokyo-vps',
          ),
        ),
        throwsA(isA<AppFailure>()),
      );
      await expectLater(service.setExit('tokyo-vps'), throwsA(isA<AppFailure>()));

      // stateStream subscribes cleanly without throwing on MissingPluginException.
      final events = <SystemVpnSnapshot>[];
      final sub = service.stateStream.listen(events.add);
      await Future<void>.delayed(Duration.zero);
      await sub.cancel();
      expect(events, isEmpty);
    });

    test('invokes MethodChannel methods and streams EventChannel snapshots', () async {
      final calls = <MethodCall>[];
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockMethodCallHandler(channel, (call) async {
            calls.add(call);
            switch (call.method) {
              case 'getState':
                return <String, Object?>{
                  'status': 'disconnected',
                  'profileInstalled': true,
                };
              case 'installProfile':
                return 'installed';
              case 'start':
                return <String, Object?>{
                  'status': 'connected',
                  'profileInstalled': true,
                  'exitNode': 'tokyo-vps',
                  'exitStatus': 'direct-wan',
                };
              case 'setExit':
                return <String, Object?>{
                  'status': 'connected',
                  'profileInstalled': true,
                  'exitNode': 'frankfurt-01',
                  'exitStatus': 'direct',
                };
              case 'stop':
              case 'updateNodes':
              case 'setRoutePolicy':
              case 'setRewriteHosts':
                return null;
              case 'configureDebugLog':
                return '/var/mobile/Containers/Shared/AppGroup/tun-logs';
              case 'clearDebugLog':
                return true;
              default:
                return null;
            }
          });

      MockStreamHandlerEventSink? eventSink;
      TestDefaultBinaryMessengerBinding.instance.defaultBinaryMessenger
          .setMockStreamHandler(
            eventChannel,
            MockStreamHandler.inline(
              onListen: (_, sink) => eventSink = sink,
              onCancel: (_) => eventSink = null,
            ),
          );

      final service = MethodChannelSystemVpnService(
        methodChannel: channel,
        eventChannel: eventChannel,
      );

      final initial = await service.getState();
      expect(initial.status, SystemVpnStatus.disconnected);
      expect(initial.profileInstalled, isTrue);

      expect(await service.installProfile(), SystemVpnInstallResult.installed);

      final started = await service.start(
        const SystemVpnStartConfig(
          relay: 'tunn.sh',
          user: 'tunn.sh',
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

      final switched = await service.setExit('frankfurt-01');
      expect(switched.exitNodeName, 'frankfurt-01');
      expect(switched.exitStatus, 'direct');

      await service.updateNodes(const [
        {'name': 'frankfurt-01', 'host_key': 'ssh-ed25519 BBBB'},
      ]);
      await service.setRoutePolicy('only:86');
      await service.setRewriteHosts(const ['laptop.tunn:22879', 'mac.tunn:5173']);
      await service.stop();
      final logDir = await service.configureTunnelDebugLog(enabled: true);
      expect(logDir, '/var/mobile/Containers/Shared/AppGroup/tun-logs');
      await service.clearTunnelDebugLog();

      expect(calls.map((c) => c.method).toList(), [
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
      expect(calls[6].arguments, {
        'origins': ['laptop.tunn:22879', 'mac.tunn:5173'],
      });
      expect(calls[8].arguments, {'enabled': true});

      final received = <SystemVpnSnapshot>[];
      final sub = service.stateStream.listen(received.add);
      await Future<void>.delayed(Duration.zero);
      eventSink?.success(<String, Object?>{
        'status': 'disconnected',
        'profileInstalled': true,
      });
      await Future<void>.delayed(Duration.zero);
      await sub.cancel();

      expect(received, [
        const SystemVpnSnapshot(
          status: SystemVpnStatus.disconnected,
          profileInstalled: true,
        ),
      ]);
    });
  });
}

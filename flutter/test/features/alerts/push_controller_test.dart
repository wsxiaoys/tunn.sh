import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:conduit/core/storage/local_kv_store.dart';
import 'package:conduit/features/alerts/data/alert_prefs_repository.dart';
import 'package:conduit/features/alerts/domain/alert_prefs.dart';
import 'package:conduit/features/alerts/domain/push_box.dart';
import 'package:conduit/features/alerts/domain/push_token_source.dart';
import 'package:conduit/features/alerts/presentation/push_controller.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/terminal/domain/ssh_session_push.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:pinenacl/ed25519.dart' as ed25519;

RoomIdentity _testIdentity(int seedByte) {
  final seed = Uint8List.fromList(List<int>.filled(32, seedByte));
  final signing = ed25519.SigningKey.fromSeed(seed);
  final pub = Uint8List.fromList(signing.verifyKey.asTypedList);
  final pair = OpenSSHEd25519KeyPair(
    pub,
    Uint8List.fromList(signing.asTypedList),
    '',
  );
  return RoomIdentity(
    privateKeyPem: pair.toPem(),
    publicKeyOpenSsh:
        'ssh-ed25519 ${base64.encode(pair.toPublicKey().encode())}',
    fingerprintSha256: '',
  );
}

class _FakePushTokenSource implements PushTokenSource {
  bool grantPermission = true;
  String? token;
  PushNotificationEvent? initialNotification;
  int permissionRequests = 0;

  final StreamController<String> _tokens = StreamController<String>.broadcast();
  final StreamController<PushNotificationEvent> _notifs =
      StreamController<PushNotificationEvent>.broadcast();

  @override
  Future<bool> requestPermission() async {
    permissionRequests += 1;
    return grantPermission;
  }

  @override
  Future<String?> getToken() async => token;

  @override
  Stream<String> get onTokenRefresh => _tokens.stream;

  @override
  Stream<PushNotificationEvent> get onNotification => _notifs.stream;

  @override
  Future<PushNotificationEvent?> getInitialNotification() async {
    final init = initialNotification;
    initialNotification = null;
    return init;
  }

  void emitToken(String value) {
    token = value;
    _tokens.add(value);
  }

  void emitNotification(PushNotificationEvent event) => _notifs.add(event);

  Future<void> close() async {
    await _tokens.close();
    await _notifs.close();
  }
}

class _FakeSessionPush implements SshSessionPush {
  final List<(String, AlertPrefs)> registrations = [];
  final List<(String?, bool)> heartbeats = [];

  @override
  Future<bool> registerPush(String token, AlertPrefs prefs) async {
    registrations.add((token, prefs));
    return true;
  }

  @override
  Future<bool> sendHeartbeat({
    required String? watching,
    required bool visible,
  }) async {
    heartbeats.add((watching, visible));
    return true;
  }
}

void main() {
  group('PushController', () {
    late _FakePushTokenSource source;
    late MemoryKvStore kv;
    late RoomIdentity identity;
    late DateTime clock;
    late List<PushAlertPayload> deepLinks;
    late List<PushAlertPayload> foregroundAlerts;
    late PushController controller;

    setUp(() {
      source = _FakePushTokenSource();
      kv = MemoryKvStore();
      identity = _testIdentity(42);
      clock = DateTime.utc(2026, 12, 4, 12);
      deepLinks = [];
      foregroundAlerts = [];
      controller = PushController(
        tokenSource: source,
        repository: AlertPrefsRepository(kv),
        identityProvider: () => identity,
        onDeepLink: deepLinks.add,
        onForegroundAlert: foregroundAlerts.add,
        now: () => clock,
      );
    });

    tearDown(() async {
      controller.dispose();
      await source.close();
    });

    test('registers APNs token and uploads {token, prefs} on enable, attach, token refresh, and prefs change', () async {
      await controller.init();
      final session = _FakeSessionPush();
      await controller.attachSession('workstation-a', session);
      expect(session.registrations, isEmpty);

      // Enable push: requests OS permission; once token arrives, uploads.
      final enabled = await controller.setEnabled(true);
      expect(enabled, isTrue);
      expect(source.permissionRequests, 1);
      expect(session.registrations, isEmpty);

      source.emitToken('deadbeef01234567');
      await pumpEventQueue();
      expect(session.registrations, [
        ('deadbeef01234567', const AlertPrefs()),
      ]);

      // Updating prefs persists and re-uploads immediately.
      const updated = AlertPrefs(
        input: false,
        done: DoneAlertMode.always,
        error: false,
        muted: ['w1:t2'],
      );
      await controller.updatePrefs(updated);
      expect(session.registrations.last, ('deadbeef01234567', updated));

      // A newly connected session receives the current {token, prefs} at once.
      final secondSession = _FakeSessionPush();
      await controller.attachSession('workstation-b', secondSession);
      expect(secondSession.registrations, [('deadbeef01234567', updated)]);

      // Settings survive reload from AlertPrefsRepository.
      final reloaded = await AlertPrefsRepository(kv).load();
      expect(reloaded.enabled, isTrue);
      expect(reloaded.prefs, updated);
    });

    test('throttles heartbeats to at most every 30s and sends visible=false immediately on background', () async {
      await controller.init();
      final session = _FakeSessionPush();
      await controller.setWatching('workstation-a', 'w1:t1');
      await controller.attachSession('workstation-a', session);
      expect(session.heartbeats, [('w1:t1', true)]);

      // Within 30 s, repeated ticks or tab flips are throttled.
      clock = clock.add(const Duration(seconds: 10));
      await controller.tickHeartbeats();
      expect(session.heartbeats.length, 1);

      // After 30 s, the next heartbeat goes through.
      clock = clock.add(const Duration(seconds: 21));
      await controller.tickHeartbeats();
      expect(session.heartbeats.length, 2);
      expect(session.heartbeats.last, ('w1:t1', true));

      // Backgrounding immediately sends watching=null, visible=false even
      // inside the 30 s window so the node enables offline pushes right away.
      clock = clock.add(const Duration(seconds: 5));
      await controller.setVisible(false);
      expect(session.heartbeats.last, (null, false));
    });

    test('suppresses foreground received push (no double-alert) and deep-links on tap', () async {
      await controller.init();
      final priv = x25519PrivateKeyFromIdentity(identity)!;
      const payload = PushAlertPayload(
        room: 'calm-otter-01',
        node: 'workstation-a',
        tab: 'w1:t2',
        kind: AlertKind.permission,
        title: 'workstation-a · agents',
        body: 'Allow git push?',
        ts: 1700000000,
      );
      final sealed = sealPushBoxForPublicKey(priv.publicKey, payload);

      // Foregrounded + not tapped -> suppressed (no double-alert).
      await controller.setVisible(true);
      source.emitNotification(
        PushNotificationEvent(sealedBox: sealed, tapped: false),
      );
      await pumpEventQueue();
      expect(foregroundAlerts, isEmpty);
      expect(deepLinks, isEmpty);

      // Tapped notification -> opens the sealed box and triggers deep-link.
      source.emitNotification(
        PushNotificationEvent(sealedBox: sealed, tapped: true),
      );
      await pumpEventQueue();
      expect(deepLinks, [payload]);
    });

    test('AlertPolicy enforces muted tabs and prefs filtering', () {
      const permissionPayload = PushAlertPayload(
        room: 'r1',
        node: 'n1',
        tab: 't1',
        kind: AlertKind.permission,
        title: 'n1',
        body: 'Allow?',
        ts: 1,
      );
      const donePayload = PushAlertPayload(
        room: 'r1',
        node: 'n1',
        tab: 't1',
        kind: AlertKind.done,
        title: 'n1',
        body: 'Finished',
        ts: 1,
      );

      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(),
          payload: permissionPayload,
          isForeground: true,
        ),
        isFalse,
      );
      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(),
          payload: permissionPayload,
          isForeground: false,
        ),
        isTrue,
      );
      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(permission: false),
          payload: permissionPayload,
          isForeground: false,
        ),
        isFalse,
      );
      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(muted: ['t1']),
          payload: permissionPayload,
          isForeground: false,
        ),
        isFalse,
      );
      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(done: DoneAlertMode.off),
          payload: donePayload,
          isForeground: false,
        ),
        isFalse,
      );
      expect(
        AlertPolicy.shouldAlert(
          prefs: const AlertPrefs(),
          payload: donePayload,
          isForeground: false,
        ),
        isTrue,
      );
    });
  });
}

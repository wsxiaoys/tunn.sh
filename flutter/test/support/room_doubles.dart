import 'dart:async';
import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart'
    as agents_codec;
import 'package:tunn_app/features/room/domain/netcheck_probe.dart';
import 'package:tunn_app/features/room/domain/netcheck_result.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/ping_probe.dart';
import 'package:tunn_app/features/room/domain/ping_result.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/domain/room_watch_source.dart';

import 'test_ssh_key.dart';

RoomTarget buildHost(
  String id, {
  String? name,
  String username = 'user',
  String platform = '',
}) {
  return RoomTarget(
    id: id,
    name: name ?? 'Host $id',
    host: '192.168.1.1',
    port: 22,
    username: username,
    privateKey: 'test-key',
    platform: platform,
  );
}

/// An in-memory [RoomRepository] for room tests. [paired] mirrors the
/// tri-state persisted flag: null (unset), true (paired) or false (explicitly
/// disconnected).
class InMemoryRoomRepository implements RoomRepository {
  InMemoryRoomRepository({
    this.identity,
    this.relay = const RelayConfig(),
    this.paired,
    this.cachedRoom,
    this.activeInvite,
  });

  RoomIdentity? identity;
  RelayConfig relay;
  bool? paired;
  int createCount = 0;

  @override
  Future<RoomIdentity?> loadIdentity() async => identity;

  @override
  Future<RoomIdentity> createIdentity() async {
    createCount += 1;
    final generated = const TestSshKeyService().generateEd25519(
      comment: defaultTargetPlatform == TargetPlatform.iOS
          ? 'tunn-ios'
          : 'tunn-macos',
    );
    return identity = RoomIdentity(
      privateKeyPem: generated.privateKeyPem,
      publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
      fingerprintSha256: generated.details.fingerprintSha256,
      comment: generated.details.comment,
    );
  }

  @override
  Future<void> saveIdentity(RoomIdentity nextIdentity) async {
    identity = nextIdentity;
  }

  @override
  Future<void> clearIdentity() async {
    identity = null;
    paired = false;
    cachedRoom = null;
    activeInvite = null;
  }

  @override
  Future<RelayConfig> loadRelay() async => relay;

  @override
  Future<void> saveRelay(RelayConfig config) async => relay = config;

  @override
  Future<bool?> loadPaired() async => paired;

  @override
  Future<void> savePaired(bool isPaired) async => paired = isPaired;

  RoomInfo? cachedRoom;
  int saveCachedRoomCount = 0;

  @override
  Future<RoomInfo?> loadCachedRoom() async => cachedRoom;

  @override
  Future<void> saveCachedRoom(RoomInfo? room) async {
    saveCachedRoomCount += 1;
    cachedRoom = room;
  }

  ActiveInvite? activeInvite;

  @override
  Future<ActiveInvite?> loadActiveInvite() async => activeInvite;

  @override
  Future<void> saveActiveInvite(ActiveInvite? invite) async {
    activeInvite = invite;
  }
}

/// A [RoomClient] that returns a canned room (or throws it).
class FakeRoomClient implements RoomClient {
  FakeRoomClient({this.info, this.error, this.onFetch});

  RoomInfo? info;
  Object? error;
  void Function()? onFetch;
  int fetchCount = 0;
  RelayConfig? lastRelay;

  /// When set, every fetch waits on it before answering, so a test can observe
  /// the controller while the relay round-trip is still in flight.
  Completer<void>? gate;

  @override
  Future<RoomInfo> fetchRoom({
    required RelayConfig relay,
    required RoomIdentity identity,
  }) async {
    fetchCount += 1;
    lastRelay = relay;
    onFetch?.call();
    final pending = gate;
    if (pending != null) {
      await pending.future;
    }
    final failure = error;
    if (failure != null) {
      throw failure;
    }
    return info ??
        const RoomInfo(room: 'r', self: 'me', nodes: []);
  }
}

class FakeWatchHandle implements RoomWatchHandle {
  final StreamController<String> controller = StreamController<String>();
  int stopCount = 0;
  bool get stopped => stopCount > 0;

  @override
  Stream<String> get lines => controller.stream;

  @override
  void stop() {
    stopCount += 1;
    if (!controller.isClosed) {
      unawaited(controller.close());
    }
  }
}

class FakeRoomWatchSource implements RoomWatchSource {
  FakeRoomWatchSource({this.onStart});

  final void Function()? onStart;
  final List<FakeWatchHandle> handles = <FakeWatchHandle>[];
  final List<String> relayHostKeys = <String>[];

  @override
  RoomWatchHandle start({
    required RelayConfig relay,
    required RoomIdentity identity,
    String relayHostKey = '',
  }) {
    relayHostKeys.add(relayHostKey);
    onStart?.call();
    final handle = FakeWatchHandle();
    handles.add(handle);
    return handle;
  }
}

/// Builds a synthetic `blob` JSON object accepted by [FakeRoomAgentsDecoder].
Map<String, Object?> fakeAgentsBlobJson({
  required String roomId,
  required List<Map<String, Object?>> agents,
  String keyFingerprint = 'SHA256:test',
  String? sig,
}) {
  return {
    'ct': base64Encode(utf8.encode(jsonEncode({'agents': agents}))),
    'sig': sig ?? 'fake-sig:$roomId',
    'keys': {keyFingerprint: 'fake-wrapped-dek'},
  };
}

/// Pure-Dart [RoomAgentsDecoder] test double for unit/widget tests that do not
/// load `libtunn.so`.
class FakeRoomAgentsDecoder implements RoomAgentsDecoder {
  const FakeRoomAgentsDecoder({this.onOpen, this.onOpenHardware});

  final List<RoomAgent>? Function({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  })?
  onOpen;

  final List<RoomAgent>? Function({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required String hardwareKeySpec,
  })?
  onOpenHardware;

  @override
  Uint8List? identitySeed32(RoomIdentity identity) =>
      agents_codec.identitySeed32(identity);

  @override
  List<RoomAgent>? tryOpenRoomAgentsBlob({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  }) {
    final handler = onOpen;
    if (handler != null) {
      return handler(
        blob: blob,
        roomId: roomId,
        hostKey: hostKey,
        recipientSeed: recipientSeed,
      );
    }
    if (roomId.isEmpty ||
        recipientSeed.length != 32 ||
        blob.ct.isEmpty ||
        blob.sig != 'fake-sig:$roomId' ||
        blob.keys.length != 1) {
      return null;
    }
    try {
      final decoded = jsonDecode(utf8.decode(base64Decode(blob.ct)));
      if (decoded is! Map) return null;
      final rawList = decoded['agents'];
      if (rawList is! List) return null;
      final agents = <RoomAgent>[];
      for (final raw in rawList) {
        if (raw is! Map) continue;
        final tab = raw['tab'];
        if (tab is! String || tab.isEmpty) continue;
        final state = AgentState.fromWire(raw['state']);
        if (state == null) continue;
        final rawKind = raw['kind'];
        final kind = rawKind is String && rawKind.isNotEmpty
            ? AgentBlockedKind.fromWire(rawKind)
            : null;
        final msg = raw['msg'] is String ? raw['msg']! as String : '';
        final since = raw['since'] is String ? raw['since']! as String : '';
        final progress = raw['progress'] is int ? raw['progress']! as int : null;
        agents.add(
          RoomAgent(
            tab: tab,
            status: AgentStatus(
              state: state,
              kind: kind,
              msg: msg,
              prevMsg: msg.isNotEmpty && raw['prev_msg'] == true,
              progress: progress,
              since: since,
            ),
            title: raw['title'] is String ? raw['title']! as String : '',
            app: raw['app'] is String ? raw['app']! as String : '',
            workspace: raw['workspace'] is String
                ? raw['workspace']! as String
                : '',
            workspaceLabel: raw['workspace_label'] is String
                ? raw['workspace_label']! as String
                : '',
            cwd: raw['cwd'] is String ? raw['cwd']! as String : '',
            cwdLabel: raw['cwd_label'] is String
                ? raw['cwd_label']! as String
                : '',
            since: since,
          ),
        );
      }
      return List<RoomAgent>.unmodifiable(agents);
    } catch (_) {
      return null;
    }
  }


  @override
  List<RoomAgent>? tryOpenRoomAgentsBlobWithHardwareKey({
    required RoomAgentsBlob blob,
    required String roomId,
    required String hostKey,
    required String hardwareKeySpec,
  }) {
    final handler = onOpenHardware;
    if (handler != null) {
      return handler(
        blob: blob,
        roomId: roomId,
        hostKey: hostKey,
        hardwareKeySpec: hardwareKeySpec,
      );
    }
    if (roomId.isEmpty ||
        hardwareKeySpec.trim().isEmpty ||
        blob.ct.isEmpty ||
        blob.sig != 'fake-sig:$roomId' ||
        blob.keys.length != 1) {
      return null;
    }
    try {
      final decoded = jsonDecode(utf8.decode(base64Decode(blob.ct)));
      if (decoded is! Map) return null;
      final rawAgents = decoded['agents'];
      if (rawAgents is! List) return null;
      return [
        for (final item in rawAgents)
          if (item is Map)
            RoomAgent(
              tab: item['tab'] as String? ?? '',
              status: AgentStatus(
                state:
                    AgentState.fromWire(item['state']) ?? AgentState.working,
                kind: item['kind'] is String
                    ? AgentBlockedKind.fromWire(item['kind'])
                    : null,
                msg: item['msg'] as String? ?? '',
                since: item['since'] as String? ?? '',
              ),
              title: item['title'] as String? ?? '',
              app: item['app'] as String? ?? '',
              cwd: item['cwd'] as String? ?? '',
              cwdLabel: item['cwd_label'] as String? ?? '',
              since: item['since'] as String? ?? '',
              snippet: item['snippet'] as String? ?? '',
            ),
      ];
    } catch (_) {
      return null;
    }
  }
}

/// FakeAsync-safe [PairingClient] test double for controller and widget tests
/// (`NativePairingClient`'s real `ReceivePort` / `TunnDialBackend` wiring is
/// unit-tested directly in `test/features/room/data/pairing_client_test.dart`).
class ScriptedNativePairing implements PairingClient {
  final List<Map<String, Object?>> starts = <Map<String, Object?>>[];
  final List<_ScriptedPairingAttempt> _attempts = <_ScriptedPairingAttempt>[];

  PairingClient get client => this;
  bool get stopped => _attempts.any((a) => a.cancelled);

  @override
  PairingSession start({
    required PairingLink link,
    required RoomIdentity identity,
    String? label,
    void Function(String fingerprint)? onPending,
  }) {
    starts.add({
      'link': link.raw,
      'keyPem': identity.privateKeyPem,
      'label': label,
    });
    final attempt = _ScriptedPairingAttempt(onPending: onPending);
    _attempts.add(attempt);
    return PairingSession(
      result: attempt.completer.future,
      onCancel: attempt.cancel,
    );
  }

  void push(Map<String, Object?> message, {int index = -1}) {
    final attempt = index < 0 ? _attempts.last : _attempts[index];
    attempt.deliver(message);
  }
}

class _ScriptedPairingAttempt {
  _ScriptedPairingAttempt({this.onPending});

  final void Function(String fingerprint)? onPending;
  final Completer<PairingWelcome> completer = Completer<PairingWelcome>();
  bool cancelled = false;

  void deliver(Map<String, Object?> decoded) {
    if (completer.isCompleted) return;
    switch (decoded['type']) {
      case 'pending':
        final fingerprint = decoded['fingerprint'];
        onPending?.call(fingerprint is String ? fingerprint : '');
      case 'welcome':
        final room = decoded['room'];
        final name = decoded['name'];
        final jump = decoded['jump'];
        completer.complete(
          PairingWelcome(
            room: room is String ? room : '',
            name: name is String ? name : '',
            jump: jump is String && jump.isNotEmpty ? jump : null,
          ),
        );
      case 'error':
        final isCancelled = decoded['cancelled'] == true;
        final error = decoded['error'];
        final code = decoded['code'];
        final msg = error is String && error.isNotEmpty
            ? (isCancelled
                  ? error
                  : error[0].toUpperCase() + error.substring(1))
            : (isCancelled
                  ? 'Pairing cancelled.'
                  : 'The relay refused pairing.');
        completer.completeError(
          PairingFailure(
            msg,
            code: code is String && code.isNotEmpty ? code : null,
            cancelled: isCancelled,
          ),
        );
    }
  }

  void cancel() {
    if (completer.isCompleted) return;
    cancelled = true;
    completer.completeError(
      const PairingFailure('Pairing cancelled.', cancelled: true),
    );
  }
}

/// Configurable [NetcheckProbe] test double.
///
/// By default returns [result] immediately. Use [FakeNetcheckProbe.manual] to
/// hold every call open in [calls] until the test completes it (or leave it
/// uncompleted to simulate a hanging probe).
class FakeNetcheckProbe implements NetcheckProbe {
  FakeNetcheckProbe({
    this.result = const NetcheckResult(
      nat: 'cone',
      external: '203.0.113.42:54321',
      relayRtt: Duration(milliseconds: 18),
      relayRegion: 'sjc',
    ),
    this.manual = false,
  });

  FakeNetcheckProbe.manual() : result = null, manual = true;

  final NetcheckResult? result;
  final bool manual;
  final List<String> relays = <String>[];
  final List<Completer<NetcheckResult>> calls = <Completer<NetcheckResult>>[];

  @override
  Future<NetcheckResult> run(String relay) {
    relays.add(relay);
    if (manual) {
      final completer = Completer<NetcheckResult>();
      calls.add(completer);
      return completer.future;
    }
    return Future<NetcheckResult>.value(result!);
  }
}

class FakePingCall {
  FakePingCall({
    required this.target,
    required this.relay,
    required this.keyPem,
    required this.hostKey,
  });

  final String target;
  final String relay;
  final String keyPem;
  final String hostKey;
  final Completer<PingResult> completer = Completer<PingResult>();
}

/// Configurable [PingProbe] test double.
///
/// By default resolves immediately via [onRun] or an empty [PingResult]. Use
/// [FakePingProbe.manual] to hold every call open in [calls] until the test
/// completes `call.completer` (or leave it uncompleted to simulate a hanging
/// probe).
class FakePingProbe implements PingProbe {
  FakePingProbe({this.onRun, this.manual = false});

  FakePingProbe.manual() : onRun = null, manual = true;

  final PingResult Function(String target)? onRun;
  final bool manual;
  final List<FakePingCall> calls = <FakePingCall>[];
  int inFlight = 0;
  int maxInFlight = 0;

  List<String> get targets => [for (final c in calls) c.target];
  List<String> get relayHostKeys => [for (final c in calls) c.hostKey];

  /// The latest call for [target].
  FakePingCall call(String target) => calls.lastWhere((c) => c.target == target);

  @override
  Future<PingResult> run({
    required String relay,
    required String target,
    required String keyPem,
    required String relayHostKey,
  }) async {
    final recorded = FakePingCall(
      target: target,
      relay: relay,
      keyPem: keyPem,
      hostKey: relayHostKey,
    );
    calls.add(recorded);
    inFlight += 1;
    if (inFlight > maxInFlight) maxInFlight = inFlight;
    try {
      if (manual) {
        return await recorded.completer.future;
      }
      final result =
          onRun?.call(target) ??
          PingResult(target: target, routes: const [], verdict: 'ok');
      recorded.completer.complete(result);
      return result;
    } finally {
      inFlight -= 1;
    }
  }
}

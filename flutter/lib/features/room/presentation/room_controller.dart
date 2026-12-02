import 'dart:async';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_client.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_info.dart';
import 'package:conduit/features/room/domain/room_repository.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:flutter/foundation.dart';

/// The relay is the bastion every node session hops through. It is a real
/// [RoomTarget] so the existing bastion machinery (`SshClientFactory` →
/// `forwardLocal`) drives the two-hop connection unchanged.
const String roomRelayHostId = 'tunn.room.relay';

/// The `RoomTarget.id` a node is addressed by, so an already-open session is
/// reused when the same node is tapped twice.
String roomNodeHostId(String nodeName) => 'tunn.room.node.$nodeName';

enum RoomStatus { loading, needsSetup, connecting, ready, error }

/// Owns the room-first app state: the enrolled identity, the relay address, and
/// the live node list. It is the single source of truth the onboarding screen
/// and the room screen render from, and it turns a [RoomNode] into the
/// [RoomTarget] the terminal opens.
class RoomController extends ChangeNotifier {
  RoomController(this._repository, this._client);

  final RoomRepository _repository;
  final RoomClient _client;

  RelayConfig _relay = const RelayConfig();
  RoomIdentity? _identity;
  RoomInfo? _room;
  RoomStatus _status = RoomStatus.loading;
  String? _errorMessage;

  RelayConfig get relay => _relay;
  RoomIdentity? get identity => _identity;
  RoomInfo? get room => _room;
  RoomStatus get status => _status;
  String? get errorMessage => _errorMessage;

  /// The bastion every node session hops through.
  RoomTarget get relayHost => RoomTarget(
    id: roomRelayHostId,
    name: _relay.host.trim(),
    host: _relay.host.trim(),
    port: _relay.port,
    username: 'tunn.sh',
    privateKey: _identity?.privateKeyPem ?? '',
  );

  bool isRelayHost(String id) => id == roomRelayHostId;

  /// The two-hop connection profile for [node]: an inner SSH to the node's
  /// embedded server, tunnelled through the relay bastion via `direct-tcpip`
  /// to `tunn.sh+<node>`.
  RoomTarget hostFor(RoomNode node) => RoomTarget(
    id: roomNodeHostId(node.name),
    name: node.name,
    host: 'tunn.sh+${node.name}',
    port: 22,
    username: node.name,
    privateKey: _identity?.privateKeyPem ?? '',
    bastionHostId: roomRelayHostId,
    nodeUploadDirectory: node.uploads,
    shell: node.shell,
  );

  /// Loads the persisted identity and relay, generating a keypair on the very
  /// first launch, then either opens the room (already enrolled) or shows
  /// onboarding.
  Future<void> init() async {
    _status = RoomStatus.loading;
    _errorMessage = null;
    notifyListeners();

    _relay = await _repository.loadRelay();
    final existing = await _repository.loadIdentity();
    _identity = existing ?? await _repository.createIdentity();
    final paired = await _repository.loadPaired();
    if (paired == false) {
      // The user explicitly disconnected (or regenerated the key). Stay on
      // onboarding without probing the relay, so killing and relaunching the
      // app does not auto-reconnect straight back into the room.
      _status = RoomStatus.needsSetup;
      notifyListeners();
      return;
    }
    if (paired == null && existing == null) {
      // A brand-new key cannot be enrolled yet; go straight to onboarding.
      _status = RoomStatus.needsSetup;
      notifyListeners();
      return;
    }
    if (paired == null) {
      // On iOS, reinstalling the app wipes Application Support (prefs.json)
      // while the Keychain retains the enrolled identity. Probe the relay
      // once before falling back to onboarding so an already-enrolled device
      // does not flash "Add this public key to your room".
      await _refresh(fallbackToOnboardingOnDenial: true);
      return;
    }
    // Stale-while-revalidate: render the last-known room straight away (the
    // room page shows its inline refresh spinner while connecting) and let
    // the relay fetch below replace it.
    _room = await _repository.loadCachedRoom();
    await _refresh();
  }

  /// Regenerates the identity (a fresh key the caller re-enrolls).
  Future<void> regenerateIdentity() async {
    _identity = await _repository.createIdentity();
    await _repository.savePaired(false);
    await _repository.saveCachedRoom(null);
    _room = null;
    _status = RoomStatus.needsSetup;
    notifyListeners();
  }

  /// Disconnects from the current room and returns to onboarding, keeping the
  /// identity so the same public key can be re-enrolled. The disconnected
  /// state is persisted, so a relaunch stays on onboarding instead of probing
  /// the relay and reconnecting.
  Future<void> disconnect() async {
    _room = null;
    _errorMessage = null;
    _status = RoomStatus.needsSetup;
    notifyListeners();
    await _repository.savePaired(false);
    await _repository.saveCachedRoom(null);
  }

  /// Returns to onboarding without discarding the identity, so the same public
  /// key can be re-enrolled. Kept for the error-state "Re-enroll" action;
  /// delegates to [disconnect] so the state is persisted too.
  void showOnboarding() {
    unawaited(disconnect());
  }

  Future<void> setRelay(RelayConfig config) async {
    _relay = config;
    await _repository.saveRelay(config);
    notifyListeners();
  }

  Future<void> connect() => _refresh();

  Future<void> refresh() => _refresh();

  /// Re-fetches the node list for a foreground resume WITHOUT flashing the
  /// loading/connecting UI. A transient failure keeps the last-good room.
  Future<void> refreshSilently() async {
    final identity = _identity;
    if (identity == null || _status == RoomStatus.needsSetup) return;
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      _room = room;
      _errorMessage = null;
      _status = RoomStatus.ready;
      await _repository.savePaired(true);
      await _repository.saveCachedRoom(room);
      notifyListeners();
    } catch (_) {
      // Keep the current room on screen; a background refresh failure is
      // not an error state.
    }
  }

  Future<void> _refresh({bool fallbackToOnboardingOnDenial = false}) async {
    final identity = _identity;
    if (identity == null) {
      _status = RoomStatus.needsSetup;
      notifyListeners();
      return;
    }
    _status = RoomStatus.connecting;
    _errorMessage = null;
    notifyListeners();
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      _room = room;
      _status = RoomStatus.ready;
      await _repository.savePaired(true);
      await _repository.saveCachedRoom(room);
    } on AppFailure catch (failure) {
      if (fallbackToOnboardingOnDenial) {
        await _fallBackToOnboarding();
      } else {
        // A cached (or previously fetched) room stays on screen with the
        // error line beneath it; only an empty room shows the error state.
        _errorMessage = failure.toString();
        _status = RoomStatus.error;
      }
    } catch (error) {
      if (fallbackToOnboardingOnDenial) {
        await _fallBackToOnboarding();
      } else {
        _errorMessage = error.toString();
        _status = RoomStatus.error;
      }
    }
    notifyListeners();
  }

  /// The reinstall probe was refused: show onboarding and drop any cached room
  /// so re-enrolling never flashes a stale one.
  Future<void> _fallBackToOnboarding() async {
    _room = null;
    _status = RoomStatus.needsSetup;
    await _repository.saveCachedRoom(null);
  }
}

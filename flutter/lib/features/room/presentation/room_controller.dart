import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';

/// The relay is the bastion every node session hops through. It is a real
/// [RoomTarget] so the existing bastion machinery (`SshClientFactory` →
/// `forwardLocal`) drives the two-hop connection unchanged.
const String roomRelayHostId = 'tunn.room.relay';

/// The `RoomTarget.id` a node is addressed by, so an already-open session is
/// reused when the same node is tapped twice.
String roomNodeHostId(String nodeName) => 'tunn.room.node.$nodeName';

enum RoomStatus { loading, needsSetup, connecting, ready, error }

/// Where a pairing-link onboarding stands.
enum PairingPhase {
  /// No pairing in flight.
  idle,

  /// Reaching the relay and signing in.
  connecting,

  /// The relay is waiting for the admin's approval in `ssh tunn.sh`; the
  /// fingerprint is in [RoomController.pairingFingerprint].
  pending,
}

/// Owns the room-first app state: the enrolled identity, the relay address, and
/// the live node list. It is the single source of truth the onboarding screen
/// and the room screen render from, and it turns a [RoomNode] into the
/// [RoomTarget] the terminal opens.
class RoomController extends ChangeNotifier {
  RoomController(
    this._repository,
    this._client, {
    this._pairingClient,
    this._onUnpair,
  });

  final RoomRepository _repository;
  final RoomClient _client;
  final PairingClient? _pairingClient;
  Future<void> Function(RoomIdentity? identity, RelayConfig relay)? _onUnpair;

  /// Registers a callback invoked on unpair (`disconnect` / `regenerateIdentity`)
  /// with the outgoing identity and relay before local state is cleared.
  void setOnUnpair(
    Future<void> Function(RoomIdentity? identity, RelayConfig relay)? callback,
  ) {
    _onUnpair = callback;
  }

  RelayConfig _relay = const RelayConfig();
  RoomIdentity? _identity;
  RoomInfo? _room;
  int _liveSnapshotVersion = 0;
  RoomStatus _status = RoomStatus.loading;
  RefreshTrigger _refreshTrigger = RefreshTrigger.none;
  Future<void>? _refreshInFlight;
  bool _finishingPairing = false;
  bool _disposed = false;
  String? _errorMessage;
  PairingPhase _pairingPhase = PairingPhase.idle;
  String? _pairingFingerprint;
  String? _pairingError;
  PairingSession? _pairing;

  RelayConfig get relay => _relay;
  PairingPhase get pairingPhase => _pairingPhase;

  /// The `SHA256:…` fingerprint the relay reported while the admin decides,
  /// so the user can match it against the prompt in `ssh tunn.sh`.
  String? get pairingFingerprint => _pairingFingerprint;

  /// Why the last pairing attempt failed, for the onboarding screen.
  String? get pairingError => _pairingError;
  RoomIdentity? get identity => _identity;
  RoomInfo? get room => _room;

  /// Monotonic counter incremented whenever a fresh live [RoomInfo] is applied
  /// (via `init`/refresh, `refreshSilently`, or `applyWatchedRoom`), never on
  /// cached-room load.
  int get liveSnapshotVersion => _liveSnapshotVersion;

  RoomStatus get status => _status;
  RefreshTrigger get refreshTrigger => _refreshTrigger;

  /// True while pairing has just been approved and the initial room fetch is
  /// still in flight, so `AppShell` keeps `OnboardingPage` mounted instead of
  /// flashing buttons or snapping to a blank bare-spinner screen.
  bool get isFinishingPairing => _finishingPairing;
  String? get errorMessage => _errorMessage;

  /// Whether the latest room fetch error is an SSH host-key mismatch against
  /// a currently pinned relay host key.
  bool get isHostKeyMismatch =>
      _relay.hostKey.trim().isNotEmpty &&
      isRelayHostKeyMismatchError(_errorMessage);

  /// The bastion every node session hops through.
  RoomTarget get relayHost => RoomTarget(
    id: roomRelayHostId,
    name: _relay.host.trim(),
    host: _relay.host.trim(),
    port: _relay.port,
    privateKey: _identity?.privateKeyPem ?? '',
    hostKey: _relay.hostKey,
  );

  bool isRelayHost(String id) => id == roomRelayHostId;

  /// The two-hop connection profile for [node]: an inner SSH to the node's
  /// embedded server, tunnelled through the relay bastion via `direct-tcpip`
  /// to `<node>.tunn`.
  ///
  /// The SSH username is intentionally left empty (reserved for future use);
  /// tunn.sh authenticates by public key and addresses nodes as
  /// `<node>.tunn`, not `<node>@<node>.tunn`.
  RoomTarget hostFor(RoomNode node) => RoomTarget(
    id: roomNodeHostId(node.name),
    name: node.name,
    host: '${node.name}.tunn',
    port: 22,
    privateKey: _identity?.privateKeyPem ?? '',
    bastionHostId: roomRelayHostId,
    shell: node.shell,
    platform: node.platform,
    hostKey: node.hostKey,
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
      await _refresh(
        fallbackToOnboardingOnDenial: true,
        trigger: RefreshTrigger.initial,
      );
      return;
    }
    // Stale-while-revalidate: render the last-known room straight away (the
    // AppBar refresh button shows its spinner while connecting) and let the
    // relay fetch below replace it.
    _room = await _repository.loadCachedRoom();
    await _refresh(trigger: RefreshTrigger.initial);
  }

  /// Regenerates the identity (a fresh key the caller re-enrolls).
  Future<void> regenerateIdentity() async {
    cancelPairing();
    final outgoingIdentity = _identity;
    final outgoingRelay = _relay;
    final onUnpair = _onUnpair;
    if (onUnpair != null) {
      unawaited(onUnpair(outgoingIdentity, outgoingRelay));
    }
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
    final outgoingIdentity = _identity;
    final outgoingRelay = _relay;
    final onUnpair = _onUnpair;
    if (onUnpair != null) {
      unawaited(onUnpair(outgoingIdentity, outgoingRelay));
    }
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
    final endpointChanged =
        config.host.trim() != _relay.host.trim() || config.port != _relay.port;
    final hasExplicitKey = config.hostKey.trim().isNotEmpty;
    final effective = endpointChanged
        ? (hasExplicitKey ? config : config.copyWith(hostKey: ''))
        : (hasExplicitKey ? config : config.copyWith(hostKey: _relay.hostKey));
    _relay = effective;
    await _repository.saveRelay(effective);
    notifyListeners();
  }

  /// Clears the pinned relay SSH host key (the Flutter equivalent of
  /// `ssh-keygen -R <host>`), persists the cleared config, and triggers a fresh
  /// room fetch so the next connection performs TOFU and pins the new key.
  Future<void> clearRelayHostKey() async {
    _relay = _relay.copyWith(hostKey: '');
    await _repository.saveRelay(_relay);
    notifyListeners();
    await _refresh();
  }

  Future<void> connect() => _refresh(trigger: RefreshTrigger.initial);

  /// Pairs this app's key with a room from a pairing link (scanned from the
  /// TUI's QR code or pasted), over the relay's `/v1/pair` WebSocket, then
  /// connects to the room. Returns once pairing settles; a failure is left in
  /// [pairingError], a cancel leaves no error.
  Future<void> pairWithLink(String raw) async {
    final identity = _identity;
    if (identity == null || _pairingPhase != PairingPhase.idle) return;
    final PairingLink link;
    try {
      link = PairingLink.parse(raw);
    } on PairingLinkException catch (error) {
      _pairingError = error.message;
      notifyListeners();
      return;
    }
    final pairingClient = _pairingClient;
    if (pairingClient == null) {
      _pairingError = 'Pairing is unavailable.';
      notifyListeners();
      return;
    }
    _pairingPhase = PairingPhase.connecting;
    _pairingFingerprint = null;
    _pairingError = null;
    _errorMessage = null;
    notifyListeners();
    late final PairingSession session;
    session = pairingClient.start(
      link: link,
      identity: identity,
      onPending: (fingerprint) {
        if (!identical(_pairing, session)) return;
        _pairingPhase = PairingPhase.pending;
        _pairingFingerprint = fingerprint;
        notifyListeners();
      },
    );
    _pairing = session;
    final PairingWelcome welcome;
    try {
      welcome = await session.result;
    } on PairingFailure catch (failure) {
      if (identical(_pairing, session)) {
        _endPairing(failure.cancelled ? null : failure.message);
      }
      return;
    } on Object catch (error) {
      if (identical(_pairing, session)) _endPairing(error.toString());
      return;
    }
    if (!identical(_pairing, session)) return;
    // Transition directly from pairing approval to room connecting without
    // flashing the onboarding buttons while an optional jump relay is saved.
    _pairing = null;
    _pairingPhase = PairingPhase.idle;
    _pairingFingerprint = null;
    _pairingError = null;
    _finishingPairing = true;
    _status = RoomStatus.connecting;
    notifyListeners();
    try {
      // A self-hosted relay names its SSH address in the welcome; the
      // room is then fetched there.
      final jump = parseJumpAddress(welcome.jump);
      if (jump != null && jump.endpoint != _relay.endpoint) {
        await setRelay(jump);
      }
      await connect();
    } finally {
      _finishingPairing = false;
      if (!_disposed) {
        notifyListeners();
      }
    }
  }

  /// Abandons the pairing in flight: the socket closes at once, so the relay
  /// drops its claim and the admin's TUI prompt clears.
  void cancelPairing() {
    final session = _pairing;
    if (session == null) return;
    _endPairing(null);
    session.cancel();
  }

  /// Clears the last pairing error (the user is editing a new link).
  void clearPairingError() {
    if (_pairingError == null) return;
    _pairingError = null;
    notifyListeners();
  }

  void _endPairing(String? error) {
    _pairing = null;
    _pairingPhase = PairingPhase.idle;
    _pairingFingerprint = null;
    _pairingError = error;
    notifyListeners();
  }

  @override
  void dispose() {
    _disposed = true;
    _pairing?.cancel();
    _pairing = null;
    super.dispose();
  }

  Future<void> refresh({RefreshTrigger trigger = RefreshTrigger.manual}) =>
      _refresh(trigger: trigger);

  /// Pull-to-refresh entry point: marks [refreshTrigger] as
  /// [RefreshTrigger.pull] so [RefreshIndicator] owns the spinner and AppBar
  /// refresh buttons stay quiet.
  Future<void> pullRefresh() => _refresh(trigger: RefreshTrigger.pull);

  /// Applies one raw line from `info --json --watch`. Unparsable lines and
  /// `{"error":...}` notices are ignored so a stream end never puts the room
  /// into [RoomStatus.error] or clears the node list.
  void applyWatchedLine(String line) {
    final parsed = RoomInfo.tryParse(line);
    if (parsed == null) return;
    applyWatchedRoom(parsed);
  }

  /// Applies a live `info --json --watch` snapshot (room + nodes + agents)
  /// without writing the local cache. Clears any stale error line and moves
  /// the room to [RoomStatus.ready].
  void applyWatchedRoom(RoomInfo room) {
    if (_status == RoomStatus.needsSetup) return;
    _room = _decodeAgents(room);
    _liveSnapshotVersion += 1;
    _errorMessage = null;
    _status = RoomStatus.ready;
    notifyListeners();
  }

  RoomInfo _decodeAgents(RoomInfo room) {
    final identity = _identity;
    if (identity == null) return room;
    return room.withDecodedAgents(identity);
  }

  Future<void> _pinRelayHostKeyIfNeeded(RoomInfo room) async {
    final observed = room.relayHostKey.trim();
    if (_relay.hostKey.trim().isEmpty && observed.isNotEmpty) {
      _relay = _relay.copyWith(hostKey: observed);
      await _repository.saveRelay(_relay);
    }
  }

  /// Re-fetches the node list for a foreground resume WITHOUT flashing the
  /// loading/connecting UI. A transient failure keeps the last-good room.
  Future<void> refreshSilently() async {
    final identity = _identity;
    if (identity == null || _status == RoomStatus.needsSetup) return;
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      await _pinRelayHostKeyIfNeeded(room);
      _room = _decodeAgents(room);
      _liveSnapshotVersion += 1;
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

  Future<void> _refresh({
    bool fallbackToOnboardingOnDenial = false,
    RefreshTrigger trigger = RefreshTrigger.manual,
  }) {
    final inFlight = _refreshInFlight;
    if (inFlight != null) {
      return inFlight;
    }
    final future = _runRefresh(
      fallbackToOnboardingOnDenial: fallbackToOnboardingOnDenial,
      trigger: trigger,
    );
    _refreshInFlight = future;
    return future.whenComplete(() {
      if (identical(_refreshInFlight, future)) {
        _refreshInFlight = null;
      }
    });
  }

  Future<void> _runRefresh({
    required bool fallbackToOnboardingOnDenial,
    required RefreshTrigger trigger,
  }) async {
    final identity = _identity;
    if (identity == null) {
      _status = RoomStatus.needsSetup;
      _refreshTrigger = RefreshTrigger.none;
      notifyListeners();
      return;
    }
    _status = RoomStatus.connecting;
    _refreshTrigger = trigger;
    _errorMessage = null;
    notifyListeners();
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      await _pinRelayHostKeyIfNeeded(room);
      _room = _decodeAgents(room);
      _liveSnapshotVersion += 1;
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
    } finally {
      _refreshTrigger = RefreshTrigger.none;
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

/// Whether [message] describes an SSH host-key verification mismatch from the
/// relay connection (case-insensitive).
bool isRelayHostKeyMismatchError(String? message) {
  if (message == null || message.trim().isEmpty) return false;
  final lower = message.toLowerCase();
  return lower.contains('host key mismatch') ||
      lower.contains('hostkey mismatch') ||
      lower.contains('knownhosts: key mismatch') ||
      lower.contains('host key verification failed');
}

/// The relay's SSH address from the pairing welcome's `jump` (`tunn.sh`,
/// `host:port`, `[v6]:port`), or null when absent or unparsable.
RelayConfig? parseJumpAddress(String? jump) {
  final value = jump?.trim() ?? '';
  if (value.isEmpty) return null;
  final uri = Uri.tryParse('ssh://$value');
  if (uri == null || uri.host.isEmpty) return null;
  final config = RelayConfig(
    host: uri.host,
    port: uri.hasPort ? uri.port : RelayConfig.defaultPort,
  );
  return config.isValid ? config : null;
}

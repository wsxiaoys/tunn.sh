import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/presentation/tunn_loading.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_agents_decoder.dart';
import 'package:tunn_app/features/room/domain/room_client.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';

/// The relay is the bastion every node session hops through. It is a real
/// [RoomTarget] so the existing bastion machinery (`SshClientFactory` →
/// `forwardLocal`) drives the two-hop connection unchanged.
const String roomRelayHostId = 'tunn.room.relay';

enum RoomStatus { loading, needsSetup, connecting, ready, error }

/// Outcome of a one-tap software-to-hardware key upgrade.
@immutable
class HardwareKeyUpgradeResult {
  const HardwareKeyUpgradeResult.success({
    required this.backingLabel,
    this.warning,
  }) : succeeded = true,
       errorMessage = null;

  const HardwareKeyUpgradeResult.failure(this.errorMessage)
    : succeeded = false,
      backingLabel = null,
      warning = null;

  final bool succeeded;
  final String? backingLabel;
  final String? warning;
  final String? errorMessage;
}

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
    this._agentsDecoder,
    this._hardwareKeyService,
    String Function()? generateKeyId,
    this._onUnpair,
    this._clock = DateTime.now,
    this._closedTabTombstoneTtl = const Duration(seconds: 10),
  }) : _generateKeyId = generateKeyId ?? generateHardwareKeyId;

  final RoomRepository _repository;
  final RoomClient _client;
  final PairingClient? _pairingClient;
  final RoomAgentsDecoder? _agentsDecoder;
  final HardwareKeyService? _hardwareKeyService;
  final String Function() _generateKeyId;
  Future<void> Function(RoomIdentity? identity, RelayConfig relay)? _onUnpair;
  final DateTime Function() _clock;
  final Duration _closedTabTombstoneTtl;

  /// Registers a callback invoked on unpair (`disconnect` / `regenerateIdentity`)
  /// with the outgoing identity and relay before local state is cleared.
  void setOnUnpair(
    Future<void> Function(RoomIdentity? identity, RelayConfig relay)? callback,
  ) {
    _onUnpair = callback;
  }

  RelayConfig _relay = const RelayConfig();
  RoomIdentity? _identity;
  RoomInfo? _rawRoom;
  RoomInfo? _room;
  Map<String, List<RoomAgent>> _liveNodeAgents = const {};
  final Map<({String node, String tab}), DateTime> _closedTabTombstones = {};
  Timer? _tombstoneExpiryTimer;
  int _liveSnapshotVersion = 0;
  int _stateEpoch = 0;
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
  bool _hardwareKeySupported = false;
  bool _upgradingHardwareKey = false;
  String? _hardwareUpgradeError;

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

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

  /// Whether the platform reports hardware-backed NIST P-256 key support.
  bool get isHardwareKeySupported => _hardwareKeySupported;

  /// Whether a one-tap software-to-hardware key upgrade is currently running.
  bool get isUpgradingHardwareKey => _upgradingHardwareKey;

  /// Error message from the most recent failed hardware-key upgrade attempt.
  String? get hardwareUpgradeError => _hardwareUpgradeError;

  /// Whether this paired device is eligible for a one-tap hardware key upgrade.
  bool get canUpgradeToHardwareKey =>
      _hardwareKeySupported &&
      _identity != null &&
      !_identity!.isHardwareBacked &&
      _status == RoomStatus.ready &&
      _room != null &&
      _room!.room.isNotEmpty;

  /// Whether the latest room fetch error is an SSH host-key mismatch against
  /// a currently pinned relay host key.
  bool get isHostKeyMismatch =>
      _relay.hostKey.trim().isNotEmpty &&
      isRelayHostKeyMismatchError(_errorMessage);

  /// The bastion every node session hops through.
  RoomTarget get relayHost {
    final identity = _identity;
    final isHw = identity?.isHardwareBacked ?? false;
    return RoomTarget(
      id: roomRelayHostId,
      name: _relay.host.trim(),
      host: _relay.host.trim(),
      port: _relay.port,
      privateKey: isHw ? '' : (identity?.privateKeyPem ?? ''),
      hardwareKeyId: isHw ? identity!.hardwareKeyId!.trim() : '',
      hardwarePublicKeyOpenSsh: isHw ? identity!.publicKeyOpenSsh.trim() : '',
      hostKey: _relay.hostKey,
      roomId: _room?.room ?? '',
    );
  }

  bool isRelayHost(String id) => id == roomRelayHostId;

  /// The two-hop connection profile for [node]: an inner SSH to the node's
  /// embedded server, tunnelled through the relay bastion via `direct-tcpip`
  /// to `<node>.tunn`.
  ///
  /// The SSH username is intentionally left empty (reserved for future use);
  /// tunn.sh authenticates by public key and addresses nodes as
  /// `<node>.tunn`, not `<node>@<node>.tunn`.
  RoomTarget hostFor(RoomNode node) {
    final identity = _identity;
    final isHw = identity?.isHardwareBacked ?? false;
    return RoomTarget(
      id: roomNodeHostId(node.name),
      name: node.name,
      host: '${node.name}.tunn',
      port: 22,
      privateKey: isHw ? '' : (identity?.privateKeyPem ?? ''),
      hardwareKeyId: isHw ? identity!.hardwareKeyId!.trim() : '',
      hardwarePublicKeyOpenSsh: isHw ? identity!.publicKeyOpenSsh.trim() : '',
      bastionHostId: roomRelayHostId,
      shell: node.shell,
      platform: node.platform,
      hostKey: node.hostKey,
      roomId: _room?.room ?? '',
    );
  }

  /// Loads the persisted identity and relay, generating a keypair on the very
  /// first launch, then either opens the room (already enrolled) or shows
  /// onboarding.
  Future<void> init() async {
    _status = RoomStatus.loading;
    _errorMessage = null;
    _notify();

    _relay = await _repository.loadRelay();
    final hwService = _hardwareKeyService;
    if (hwService != null) {
      try {
        _hardwareKeySupported = await hwService.isHardwareKeySupported();
      } catch (_) {
        _hardwareKeySupported = false;
      }
    } else {
      _hardwareKeySupported = false;
    }
    final existing = await _repository.loadIdentity();
    _identity = existing ?? await _repository.createIdentity();
    final paired = await _repository.loadPaired();
    if (paired == false) {
      // The user explicitly disconnected (or regenerated the key). Stay on
      // onboarding without probing the relay, so killing and relaunching the
      // app does not auto-reconnect straight back into the room.
      _status = RoomStatus.needsSetup;
      _notify();
      return;
    }
    if (paired == null && existing == null) {
      // A brand-new key cannot be enrolled yet; go straight to onboarding.
      _status = RoomStatus.needsSetup;
      _notify();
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
    _setRawRoom(await _repository.loadCachedRoom(), isLiveSnapshot: false);
    await _refresh(trigger: RefreshTrigger.initial);
  }

  /// Regenerates the identity (a fresh key the caller re-enrolls).
  Future<void> regenerateIdentity() async {
    _stateEpoch += 1;
    _refreshInFlight = null;
    _refreshTrigger = RefreshTrigger.none;
    cancelPairing();
    final outgoingIdentity = _identity;
    final outgoingRelay = _relay;
    final onUnpair = _onUnpair;
    if (onUnpair != null) {
      try {
        await onUnpair(outgoingIdentity, outgoingRelay);
      } catch (_) {
        // Best-effort: never block regenerating the local identity on an
        // unpair/push-unregister error, while ensuring any outgoing hardware
        // key stays alive until unpair signing finishes.
      }
    }
    _identity = await _repository.createIdentity();
    await _repository.savePaired(false);
    await _repository.saveCachedRoom(null);
    await _repository.saveActiveInvite(null);
    _clearRoomState();
    _status = RoomStatus.needsSetup;
    _notify();
  }

  /// Safely upgrades an existing paired software `ssh-ed25519` device identity
  /// to a non-exportable hardware-backed NIST P-256 key:
  ///
  /// 1. Generates a fresh hardware key via [HardwareKeyService].
  /// 2. Enrolls the new public key in the room via [managementService] using
  ///    the existing authorized software key.
  /// 3. Verifies room access with the new hardware key via `fetchRoom`.
  /// 4. Atomically persists the new hardware identity (removing the old PEM
  ///    from storage), notifies listeners (refreshing push registration, shared
  ///    push keychain, room watch, and SOCKS/VPN targets), revokes the old
  ///    software device from the room, and restores the original device name.
  ///
  /// Any failure in steps 1–3 (or persisting in step 4) rolls back cleanly —
  /// revoking any temporary room enrollment and deleting the unused hardware
  /// key — so the user never loses access to the room.
  Future<HardwareKeyUpgradeResult> upgradeToHardwareKey({
    required RoomManagementService managementService,
    Future<void> Function()? onUpgradeApplied,
  }) async {
    if (_disposed || _upgradingHardwareKey) {
      return const HardwareKeyUpgradeResult.failure(
        'A hardware key upgrade is already in progress.',
      );
    }
    final oldIdentity = _identity;
    if (oldIdentity == null) {
      return const HardwareKeyUpgradeResult.failure(
        'No room identity is available to upgrade.',
      );
    }
    if (oldIdentity.isHardwareBacked) {
      return HardwareKeyUpgradeResult.success(
        backingLabel: oldIdentity.keyBackingLabel,
      );
    }
    final hwService = _hardwareKeyService;
    if (hwService == null) {
      return const HardwareKeyUpgradeResult.failure(
        'Hardware-backed keys are not supported on this device.',
      );
    }
    if (!_relay.isValid) {
      return const HardwareKeyUpgradeResult.failure(
        'Relay configuration is invalid.',
      );
    }

    _upgradingHardwareKey = true;
    _hardwareUpgradeError = null;
    _notify();

    String? generatedKeyId;
    String? enrolledDeviceName;
    var swappedIdentity = false;

    Future<void> rollbackHardwareKey() async {
      final keyId = generatedKeyId;
      if (keyId == null || keyId.isEmpty) return;
      generatedKeyId = null;
      try {
        await hwService.deleteHardwareKey(keyId);
      } catch (_) {
        // Best-effort hardware key cleanup on rollback.
      }
    }

    Future<void> rollbackEnrolledDevice() async {
      final name = enrolledDeviceName;
      if (name == null || name.isEmpty) return;
      enrolledDeviceName = null;
      try {
        await managementService.revokeDevice(name);
      } catch (_) {
        // Best-effort room rollback.
      }
    }

    try {
      final supported = await hwService.isHardwareKeySupported();
      _hardwareKeySupported = supported;
      if (!supported) {
        const msg = 'Hardware-backed keys are not supported on this device.';
        _hardwareUpgradeError = msg;
        return const HardwareKeyUpgradeResult.failure(msg);
      }

      // Discover current device name and existing device names for collision-
      // free temporary enrollment.
      var devices = _room?.devices ?? const <RoomDevice>[];
      if (devices.isEmpty) {
        try {
          devices = await managementService.listDevices();
        } catch (_) {
          devices = const <RoomDevice>[];
        }
      }
      String oldDeviceName = '';
      for (final d in devices) {
        if (d.isSelf && d.name.trim().isNotEmpty) {
          oldDeviceName = d.name.trim();
          break;
        }
      }
      if (oldDeviceName.isEmpty) {
        oldDeviceName = (_room?.self ?? '').trim();
      }
      if (oldDeviceName.isEmpty) {
        const msg = 'Could not determine this device name in the room.';
        _hardwareUpgradeError = msg;
        return const HardwareKeyUpgradeResult.failure(msg);
      }

      final existingNames = <String>{
        for (final d in devices) d.name.trim().toLowerCase(),
        oldDeviceName.toLowerCase(),
      };
      final enrollName = _nextUpgradeDeviceName(oldDeviceName, existingNames);

      // Step 1: Generate hardware-backed NIST P-256 key.
      final newKeyId = _generateKeyId();
      final hwInfo = await hwService.generateHardwareKey(newKeyId);
      generatedKeyId = hwInfo.keyId;
      if (parseP256OpenSshPublicKeyUncompressed(hwInfo.publicKeyOpenSsh) ==
          null) {
        throw const AppFailure(
          'Hardware keystore returned an invalid P-256 public key.',
        );
      }
      final newIdentity = RoomIdentity(
        publicKeyOpenSsh: hwInfo.publicKeyOpenSsh.trim(),
        fingerprintSha256: hwInfo.fingerprintSha256.trim(),
        comment: oldIdentity.comment,
        hardwareKeyId: hwInfo.keyId.trim(),
        hardwareBacking: hwInfo.backing.trim(),
      );

      // Step 2: Enroll the new hardware key using the existing software key.
      final addedDevice = await managementService.addSshKey(
        publicKey: newIdentity.publicKeyOpenSsh,
        name: enrollName,
      );
      enrolledDeviceName = addedDevice.name.trim().isNotEmpty
          ? addedDevice.name.trim()
          : enrollName;

      // Step 3: Verify room connectivity using the new hardware key.
      final expectedRoomId = _room?.room ?? '';
      final verifiedRoom = await _client.fetchRoom(
        relay: _relay,
        identity: newIdentity,
      );
      if (verifiedRoom.room.trim().isEmpty ||
          (expectedRoomId.isNotEmpty && verifiedRoom.room != expectedRoomId)) {
        throw const AppFailure(
          'Could not verify room access with the new hardware key.',
        );
      }

      // Step 4: Persist hardware identity (wiping old PEM from storage), swap
      // live identity, and retire the old software device from the room.
      await _repository.saveIdentity(newIdentity);
      swappedIdentity = true;
      generatedKeyId = null;

      if (_disposed) {
        return HardwareKeyUpgradeResult.success(
          backingLabel: newIdentity.keyBackingLabel,
        );
      }

      _identity = newIdentity;
      await _pinRelayHostKeyIfNeeded(verifiedRoom);
      _setRawRoom(_decodeAgents(verifiedRoom), isLiveSnapshot: true);
      _liveSnapshotVersion += 1;
      _status = RoomStatus.ready;
      _errorMessage = null;
      await _repository.savePaired(true);
      await _repository.saveCachedRoom(verifiedRoom);
      _notify();

      String? warning;
      final addedName = enrolledDeviceName!;
      try {
        await managementService.revokeDevice(oldDeviceName);
        if (addedName != oldDeviceName) {
          try {
            await managementService.renameDevice(
              oldName: addedName,
              newName: oldDeviceName,
            );
          } catch (_) {
            // Non-fatal: the hardware key is active and the old key is revoked.
          }
        }
      } catch (_) {
        warning =
            'Upgraded to ${newIdentity.keyBackingLabel}, but could not '
            'revoke the old software key "$oldDeviceName". You can revoke it '
            'from Devices.';
      }

      await refreshSilently();
      if (!_disposed && onUpgradeApplied != null) {
        try {
          await onUpgradeApplied();
        } catch (_) {
          // Best-effort member list sync.
        }
      }

      return HardwareKeyUpgradeResult.success(
        backingLabel: newIdentity.keyBackingLabel,
        warning: warning,
      );
    } catch (error) {
      if (!swappedIdentity) {
        await rollbackEnrolledDevice();
        await rollbackHardwareKey();
      }
      final msg = error is AppFailure ? error.message : '$error';
      if (!_disposed) {
        _hardwareUpgradeError = msg;
      }
      return HardwareKeyUpgradeResult.failure(msg);
    } finally {
      _upgradingHardwareKey = false;
      _notify();
    }
  }

  static const int _maxDeviceNameLength = 32;

  static String _sanitizeUpgradeBaseName(String raw) {
    final normalized = raw
        .trim()
        .toLowerCase()
        .replaceAll(RegExp(r'[^a-z0-9]+'), '-')
        .replaceAll(RegExp(r'^-+|-+$'), '');
    return normalized.isEmpty ? 'device' : normalized;
  }

  static String _buildSuffixedDeviceName(String baseName, String suffix) {
    final maxPrefix = _maxDeviceNameLength - suffix.length;
    if (maxPrefix <= 0) {
      final trimmed = suffix.replaceAll(RegExp(r'^-+|-+$'), '');
      return trimmed.length <= _maxDeviceNameLength
          ? trimmed
          : trimmed.substring(0, _maxDeviceNameLength);
    }
    var prefix = baseName.length > maxPrefix
        ? baseName.substring(0, maxPrefix)
        : baseName;
    prefix = prefix.replaceAll(RegExp(r'-+$'), '');
    if (prefix.isEmpty) {
      prefix = 'device'.length <= maxPrefix
          ? 'device'
          : 'device'.substring(0, maxPrefix);
    }
    return '$prefix$suffix';
  }

  static String _nextUpgradeDeviceName(
    String baseName,
    Set<String> existingLowerNames,
  ) {
    final sanitized = _sanitizeUpgradeBaseName(baseName);
    final first = _buildSuffixedDeviceName(sanitized, '-hw');
    if (!existingLowerNames.contains(first.toLowerCase())) {
      return first;
    }
    for (var i = 2; i < 1000; i++) {
      final candidate = _buildSuffixedDeviceName(sanitized, '-hw-$i');
      if (!existingLowerNames.contains(candidate.toLowerCase())) {
        return candidate;
      }
    }
    final stamp = DateTime.now().millisecondsSinceEpoch.toRadixString(36);
    return _buildSuffixedDeviceName(sanitized, '-hw-$stamp');
  }

  /// Disconnects from the current room and returns to onboarding, keeping the
  /// identity so the same public key can be re-enrolled. The disconnected
  /// state is persisted, so a relaunch stays on onboarding instead of probing
  /// the relay and reconnecting.
  Future<void> disconnect() async {
    _stateEpoch += 1;
    _refreshInFlight = null;
    _refreshTrigger = RefreshTrigger.none;
    final outgoingIdentity = _identity;
    final outgoingRelay = _relay;
    final onUnpair = _onUnpair;
    if (onUnpair != null) {
      unawaited(onUnpair(outgoingIdentity, outgoingRelay));
    }
    _clearRoomState();
    _errorMessage = null;
    _status = RoomStatus.needsSetup;
    _notify();
    await _repository.savePaired(false);
    await _repository.saveCachedRoom(null);
    await _repository.saveActiveInvite(null);
  }


  Future<void> setRelay(RelayConfig config) async {
    _stateEpoch += 1;
    _refreshInFlight = null;
    _refreshTrigger = RefreshTrigger.none;
    final endpointChanged =
        config.host.trim() != _relay.host.trim() || config.port != _relay.port;
    final hasExplicitKey = config.hostKey.trim().isNotEmpty;
    final effective = endpointChanged
        ? (hasExplicitKey ? config : config.copyWith(hostKey: ''))
        : (hasExplicitKey ? config : config.copyWith(hostKey: _relay.hostKey));
    _relay = effective;
    await _repository.saveRelay(effective);
    _notify();
  }

  /// Clears the pinned relay SSH host key (the Flutter equivalent of
  /// `ssh-keygen -R <host>`), persists the cleared config, and triggers a fresh
  /// room fetch so the next connection performs TOFU and pins the new key.
  Future<void> clearRelayHostKey() async {
    _relay = _relay.copyWith(hostKey: '');
    await _repository.saveRelay(_relay);
    _notify();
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
      _notify();
      return;
    }
    final pairingClient = _pairingClient;
    if (pairingClient == null) {
      _pairingError = 'Pairing is unavailable.';
      _notify();
      return;
    }
    _pairingPhase = PairingPhase.connecting;
    _pairingFingerprint = null;
    _pairingError = null;
    _errorMessage = null;
    _notify();
    late final PairingSession session;
    session = pairingClient.start(
      link: link,
      identity: identity,
      onPending: (fingerprint) {
        if (!identical(_pairing, session)) return;
        _pairingPhase = PairingPhase.pending;
        _pairingFingerprint = fingerprint;
        _notify();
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
    _notify();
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
      _notify();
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


  void _endPairing(String? error) {
    _pairing = null;
    _pairingPhase = PairingPhase.idle;
    _pairingFingerprint = null;
    _pairingError = error;
    _notify();
  }

  @override
  void dispose() {
    _disposed = true;
    _stateEpoch += 1;
    _refreshInFlight = null;
    _clearLiveOverridesAndTombstones();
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


  /// Applies a live `info --json --watch` snapshot (room + nodes + agents)
  /// without writing the local cache. Clears any stale error line and moves
  /// the room to [RoomStatus.ready].
  void applyWatchedRoom(RoomInfo room) {
    if (_disposed || _status == RoomStatus.needsSetup) return;
    _setRawRoom(_decodeAgents(room), isLiveSnapshot: true);
    _liveSnapshotVersion += 1;
    _errorMessage = null;
    _status = RoomStatus.ready;
    _notify();
  }

  /// Replaces the live per-node agent overrides sourced from open connected
  /// terminal sessions (`tunn.ctrl:0`) and recomputes [room]. Notifies
  /// listeners only when the effective [room] structurally changes.
  void applyLiveNodeAgents(Map<String, List<RoomAgent>> liveAgentsByNode) {
    if (_disposed) return;
    _liveNodeAgents = Map<String, List<RoomAgent>>.unmodifiable({
      for (final entry in liveAgentsByNode.entries)
        entry.key: List<RoomAgent>.unmodifiable(entry.value),
    });
    final now = _clock();
    _pruneExpiredTombstones(now);
    _scheduleTombstoneExpiryTimer(now);
    _recomputeAndNotifyIfChanged();
  }

  /// Records a short-lived tombstone for a tab whose optimistic close just
  /// started, immediately hiding that agent from [room] and suppressing stale
  /// `room_watch` snapshots until the relay confirms it absent or the TTL
  /// expires.
  void markTabClosedOptimistically(String nodeName, String tabId) {
    if (_disposed || nodeName.isEmpty || tabId.isEmpty) return;
    final now = _clock();
    _pruneExpiredTombstones(now);
    _closedTabTombstones[(node: nodeName, tab: tabId)] = now;
    _scheduleTombstoneExpiryTimer(now);
    _recomputeAndNotifyIfChanged();
  }

  /// Removes the optimistic closed-tab tombstone for `(nodeName, tabId)` when
  /// a tab close fails and rolls back, restoring the agent in [room].
  void rollbackClosedTab(String nodeName, String tabId) {
    if (_disposed || nodeName.isEmpty || tabId.isEmpty) return;
    final removed =
        _closedTabTombstones.remove((node: nodeName, tab: tabId)) != null;
    if (!removed) return;
    _scheduleTombstoneExpiryTimer(_clock());
    _recomputeAndNotifyIfChanged();
  }

  void _clearRoomState() {
    _rawRoom = null;
    _room = null;
    _clearLiveOverridesAndTombstones();
  }

  void _clearLiveOverridesAndTombstones() {
    _liveNodeAgents = const {};
    _closedTabTombstones.clear();
    _tombstoneExpiryTimer?.cancel();
    _tombstoneExpiryTimer = null;
  }

  void _setRawRoom(RoomInfo? nextRaw, {required bool isLiveSnapshot}) {
    final prevRoomId = _rawRoom?.room;
    final nextRoomId = nextRaw?.room;
    if (nextRaw == null ||
        (prevRoomId != null && nextRoomId != null && prevRoomId != nextRoomId)) {
      _clearLiveOverridesAndTombstones();
    } else if (isLiveSnapshot) {
      // A fresh live relay snapshot supersedes earlier live TermState overrides
      // so newer room_watch alerts are never masked by an older ctrl poll.
      // Active closed-tab tombstones remain in effect to suppress stale watch
      // flicker until the relay confirms the tab absent or the TTL expires.
      _liveNodeAgents = const {};
    }
    _rawRoom = nextRaw;
    final now = _clock();
    if (isLiveSnapshot && nextRaw != null && _closedTabTombstones.isNotEmpty) {
      _pruneConfirmedAbsentTombstones(nextRaw);
    }
    _pruneExpiredTombstones(now);
    _scheduleTombstoneExpiryTimer(now);
    _room = _computeEffectiveRoom(now);
  }

  void _pruneConfirmedAbsentTombstones(RoomInfo liveRawRoom) {
    final nodesByName = <String, RoomNode>{
      for (final node in liveRawRoom.nodes) node.name: node,
    };
    _closedTabTombstones.removeWhere((key, _) {
      final node = nodesByName[key.node];
      if (node == null || !node.online) return false;
      return !node.agents.any((agent) => agent.tab == key.tab);
    });
  }

  bool _isTombstoneExpired(DateTime recordedAt, DateTime now) =>
      !now.isBefore(recordedAt.add(_closedTabTombstoneTtl));

  bool _pruneExpiredTombstones(DateTime now) {
    if (_closedTabTombstones.isEmpty) return false;
    final before = _closedTabTombstones.length;
    _closedTabTombstones.removeWhere(
      (_, recordedAt) => _isTombstoneExpired(recordedAt, now),
    );
    return _closedTabTombstones.length != before;
  }

  void _scheduleTombstoneExpiryTimer(DateTime now) {
    _tombstoneExpiryTimer?.cancel();
    _tombstoneExpiryTimer = null;
    if (_disposed || _closedTabTombstones.isEmpty) return;
    DateTime? earliestExpiry;
    for (final recordedAt in _closedTabTombstones.values) {
      final expiry = recordedAt.add(_closedTabTombstoneTtl);
      if (earliestExpiry == null || expiry.isBefore(earliestExpiry)) {
        earliestExpiry = expiry;
      }
    }
    if (earliestExpiry == null) return;
    var delay = earliestExpiry.difference(now);
    if (delay.isNegative) {
      delay = Duration.zero;
    }
    _tombstoneExpiryTimer = Timer(delay, _onTombstoneExpiryTimer);
  }

  void _onTombstoneExpiryTimer() {
    _tombstoneExpiryTimer = null;
    if (_disposed) return;
    final now = _clock();
    final removed = _pruneExpiredTombstones(now);
    _scheduleTombstoneExpiryTimer(now);
    if (removed) {
      _recomputeAndNotifyIfChanged();
    }
  }

  void _recomputeAndNotifyIfChanged() {
    final next = _computeEffectiveRoom(_clock());
    if (_sameRoomInfo(_room, next)) return;
    _room = next;
    _notify();
  }

  RoomInfo? _computeEffectiveRoom(DateTime now) {
    final raw = _rawRoom;
    if (raw == null) return null;
    if (_liveNodeAgents.isEmpty && _closedTabTombstones.isEmpty) {
      return raw;
    }
    final nextNodes = <RoomNode>[];
    var anyNodeChanged = false;
    for (final node in raw.nodes) {
      if (!node.online) {
        nextNodes.add(node);
        continue;
      }
      final hasLiveOverride = _liveNodeAgents.containsKey(node.name);
      final List<RoomAgent> baseAgents;
      final bool? verified;
      if (hasLiveOverride) {
        final liveAgents = _liveNodeAgents[node.name]!;
        baseAgents = [
          for (final agent in liveAgents)
            _mergeLiveAgentSince(agent, node.agents),
        ];
        verified = true;
      } else {
        baseAgents = node.agents;
        verified = null;
      }
      final filteredAgents = _closedTabTombstones.isEmpty
          ? baseAgents
          : [
              for (final agent in baseAgents)
                if (!_hasActiveTombstone(node.name, agent.tab, now)) agent,
            ];
      if (hasLiveOverride || filteredAgents.length != node.agents.length) {
        nextNodes.add(node.withAgents(filteredAgents, verified: verified));
        anyNodeChanged = true;
      } else {
        nextNodes.add(node);
      }
    }
    if (!anyNodeChanged) return raw;
    return RoomInfo(
      room: raw.room,
      self: raw.self,
      nodes: List<RoomNode>.unmodifiable(nextNodes),
      devices: raw.devices,
      relayHostKey: raw.relayHostKey,
    );
  }

  bool _hasActiveTombstone(String nodeName, String tabId, DateTime now) {
    final recordedAt = _closedTabTombstones[(node: nodeName, tab: tabId)];
    if (recordedAt == null) return false;
    return !_isTombstoneExpired(recordedAt, now);
  }

  RoomAgent _mergeLiveAgentSince(
    RoomAgent liveAgent,
    List<RoomAgent> rawAgents,
  ) {
    final liveSince = liveAgent.effectiveSince.trim();
    final needsSince = liveSince.isEmpty;
    final needsSnippet =
        liveAgent.snippet.isEmpty &&
        (liveAgent.state == AgentState.blocked ||
            liveAgent.state == AgentState.error);
    if (!needsSince && !needsSnippet) {
      return liveAgent;
    }
    for (final rawAgent in rawAgents) {
      if (rawAgent.tab == liveAgent.tab &&
          rawAgent.state == liveAgent.state &&
          rawAgent.kind == liveAgent.kind) {
        final rawSince = rawAgent.effectiveSince.trim();
        final mergedSince = needsSince && rawSince.isNotEmpty
            ? rawSince
            : liveAgent.since;
        final sinceMatches =
            needsSince || rawSince.isEmpty || rawSince == liveSince;
        final mergedSnippet =
            needsSnippet && sinceMatches && rawAgent.snippet.isNotEmpty
            ? rawAgent.snippet
            : liveAgent.snippet;
        if (mergedSince != liveAgent.since ||
            mergedSnippet != liveAgent.snippet) {
          return RoomAgent(
            tab: liveAgent.tab,
            status: liveAgent.status,
            title: liveAgent.title,
            app: liveAgent.app,
            workspace: liveAgent.workspace,
            workspaceLabel: liveAgent.workspaceLabel,
            cwd: liveAgent.cwd,
            cwdLabel: liveAgent.cwdLabel,
            since: mergedSince,
            snippet: mergedSnippet,
          );
        }
        break;
      }
    }
    return liveAgent;
  }

  static bool _sameRoomInfo(RoomInfo? a, RoomInfo? b) {
    if (identical(a, b)) return true;
    if (a == null || b == null) return false;
    return a.room == b.room &&
        a.self == b.self &&
        a.relayHostKey == b.relayHostKey &&
        listEquals(a.devices, b.devices) &&
        sameRoomNodes(a.nodes, b.nodes, includeAgents: true);
  }

  RoomInfo _decodeAgents(RoomInfo room) {
    final identity = _identity;
    final decoder = _agentsDecoder;
    if (identity == null || decoder == null) return room;
    return room.withDecodedAgents(identity, decoder: decoder);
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
    if (_disposed || identity == null || _status == RoomStatus.needsSetup) {
      return;
    }
    final epoch = _stateEpoch;
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      if (_disposed || epoch != _stateEpoch) return;
      await _pinRelayHostKeyIfNeeded(room);
      if (_disposed || epoch != _stateEpoch) return;
      _setRawRoom(_decodeAgents(room), isLiveSnapshot: true);
      _liveSnapshotVersion += 1;
      _errorMessage = null;
      _status = RoomStatus.ready;
      await _repository.savePaired(true);
      if (_disposed || epoch != _stateEpoch) return;
      await _repository.saveCachedRoom(room);
      if (_disposed || epoch != _stateEpoch) return;
      _notify();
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
      _notify();
      return;
    }
    final epoch = _stateEpoch;
    _status = RoomStatus.connecting;
    _refreshTrigger = trigger;
    _errorMessage = null;
    _notify();
    try {
      final room = await _client.fetchRoom(relay: _relay, identity: identity);
      if (_disposed || epoch != _stateEpoch) return;
      await _pinRelayHostKeyIfNeeded(room);
      if (_disposed || epoch != _stateEpoch) return;
      _setRawRoom(_decodeAgents(room), isLiveSnapshot: true);
      _liveSnapshotVersion += 1;
      _status = RoomStatus.ready;
      await _repository.savePaired(true);
      if (_disposed || epoch != _stateEpoch) return;
      await _repository.saveCachedRoom(room);
      if (_disposed || epoch != _stateEpoch) return;
    } on AppFailure catch (failure) {
      if (_disposed || epoch != _stateEpoch) return;
      if (fallbackToOnboardingOnDenial) {
        await _fallBackToOnboarding();
        if (_disposed || epoch != _stateEpoch) return;
      } else {
        // A cached (or previously fetched) room stays on screen with the
        // error line beneath it; only an empty room shows the error state.
        _errorMessage = failure.toString();
        _status = RoomStatus.error;
      }
    } catch (error) {
      if (_disposed || epoch != _stateEpoch) return;
      if (fallbackToOnboardingOnDenial) {
        await _fallBackToOnboarding();
        if (_disposed || epoch != _stateEpoch) return;
      } else {
        _errorMessage = error.toString();
        _status = RoomStatus.error;
      }
    } finally {
      if (epoch == _stateEpoch) {
        _refreshTrigger = RefreshTrigger.none;
      }
    }
    if (_disposed || epoch != _stateEpoch) return;
    _notify();
  }

  /// The reinstall probe was refused: show onboarding and drop any cached room
  /// so re-enrolling never flashes a stale one.
  Future<void> _fallBackToOnboarding() async {
    _clearRoomState();
    _status = RoomStatus.needsSetup;
    await _repository.saveCachedRoom(null);
    await _repository.saveActiveInvite(null);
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

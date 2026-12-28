import 'dart:convert';

import 'package:flutter/foundation.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';
import 'package:tunn_app/features/room/domain/ssh_key.dart';

/// Callback invoked before [SecureRoomRepository.clearIdentity] deletes the
/// stored identity, so push registration and the shared Keychain item can be
/// torn down using the outgoing identity and relay.
typedef ClearIdentityCallback =
    Future<void> Function(RoomIdentity? identity, RelayConfig relay);

/// Persists the room identity (the only secret) in the Keychain and the relay
/// address plus paired flag in local storage.
class SecureRoomRepository implements RoomRepository {
  const SecureRoomRepository(
    this._secureStorage,
    this._storage,
    this._keyService, {
    this.hardwareKeyService,
    this.generateKeyId,
    this.onClearIdentity,
  });

  static const _identityKey = 'tunn.room.identity.v1';
  static const _relayKey = 'tunn.room.relay.v1';
  static const _pairedKey = 'tunn.room.paired.v1';
  static const _roomCacheKey = 'tunn.room.cache.v1';
  static const _activeInviteKey = 'tunn.room.invite.v1';
  static String get _comment => switch (defaultTargetPlatform) {
    TargetPlatform.iOS => 'tunn-ios',
    TargetPlatform.android => 'tunn-android',
    _ => 'tunn-macos',
  };

  final FlutterSecureStorage _secureStorage;
  final KvStore _storage;
  final SshKeyService _keyService;
  final HardwareKeyService? hardwareKeyService;
  final String Function()? generateKeyId;
  final ClearIdentityCallback? onClearIdentity;

  @override
  Future<RoomIdentity?> loadIdentity() async {
    final raw = await _secureStorage.read(key: _identityKey);
    if (raw == null || raw.isEmpty) {
      return null;
    }
    try {
      return RoomIdentity.fromJson(jsonDecode(raw));
    } on FormatException {
      return null;
    }
  }

  @override
  Future<RoomIdentity> createIdentity() async {
    final previous = await loadIdentity();
    final hwService = hardwareKeyService;
    var useHardware = false;
    if (hwService != null) {
      try {
        useHardware = await hwService.isHardwareKeySupported();
      } catch (_) {
        useHardware = false;
      }
    }

    final RoomIdentity identity;
    if (useHardware && hwService != null) {
      final keyId = (generateKeyId ?? generateHardwareKeyId)();
      final generated = await hwService.generateHardwareKey(keyId);
      identity = RoomIdentity(
        publicKeyOpenSsh: generated.publicKeyOpenSsh,
        fingerprintSha256: generated.fingerprintSha256,
        comment: _comment,
        hardwareKeyId: generated.keyId,
        hardwareBacking: generated.backing,
      );
      try {
        await saveIdentity(identity);
      } catch (_) {
        try {
          await hwService.deleteHardwareKey(generated.keyId);
        } catch (_) {}
        rethrow;
      }
    } else {
      final generated = _keyService.generateEd25519(comment: _comment);
      identity = RoomIdentity(
        privateKeyPem: generated.privateKeyPem,
        publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
        fingerprintSha256: generated.details.fingerprintSha256,
        comment: generated.details.comment,
      );
      await saveIdentity(identity);
    }

    final prevHwId = previous?.hardwareKeyId?.trim();
    if (prevHwId != null &&
        prevHwId.isNotEmpty &&
        prevHwId != identity.hardwareKeyId?.trim()) {
      try {
        await hwService?.deleteHardwareKey(prevHwId);
      } catch (_) {
        // Best-effort cleanup of replaced hardware key.
      }
    }
    return identity;
  }

  @override
  Future<void> saveIdentity(RoomIdentity identity) async {
    await _secureStorage.write(
      key: _identityKey,
      value: jsonEncode(identity.toJson()),
    );
  }

  @override
  Future<void> clearIdentity() async {
    final identity = await loadIdentity();
    final onClear = onClearIdentity;
    if (onClear != null) {
      final relay = await loadRelay();
      try {
        await onClear(identity, relay);
      } catch (_) {
        // Best-effort: never block wiping local identity on a network/keychain
        // error.
      }
    }
    await _secureStorage.delete(key: _identityKey);
    final hwId = identity?.hardwareKeyId?.trim();
    if (hwId != null && hwId.isNotEmpty) {
      try {
        await hardwareKeyService?.deleteHardwareKey(hwId);
      } catch (_) {
        // Best-effort cleanup: never block wiping local identity on a keystore
        // error.
      }
    }
    await _storage.write(_pairedKey, 'false');
    await _storage.delete(_roomCacheKey);
    await _storage.delete(_activeInviteKey);
  }

  @override
  Future<RelayConfig> loadRelay() async {
    final raw = await _storage.read(_relayKey);
    if (raw == null || raw.isEmpty) {
      return const RelayConfig();
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is Map) {
        return RelayConfig.fromJson(decoded.cast<String, Object?>());
      }
    } on FormatException {
      // Fall through to the default.
    }
    return const RelayConfig();
  }

  @override
  Future<void> saveRelay(RelayConfig config) async {
    await _storage.write(_relayKey, jsonEncode(config.toJson()));
  }

  @override
  Future<bool?> loadPaired() async {
    final raw = await _storage.read(_pairedKey);
    if (raw == null || raw.isEmpty) {
      // Never set: a fresh install, or an iOS reinstall that wiped local
      // storage. Distinct from an explicit `false`.
      return null;
    }
    return raw == 'true';
  }

  @override
  Future<void> savePaired(bool paired) async {
    await _storage.write(_pairedKey, paired ? 'true' : 'false');
  }

  @override
  Future<RoomInfo?> loadCachedRoom() async {
    final raw = await _storage.read(_roomCacheKey);
    if (raw == null || raw.isEmpty) {
      return null;
    }
    try {
      final decoded = jsonDecode(raw);
      if (decoded is Map) {
        return RoomInfo.fromJson(decoded.cast<String, Object?>());
      }
    } on FormatException {
      // Corrupt cache: behave as if nothing was cached.
    } catch (_) {
      // A field of the wrong type (a cast error): same.
    }
    return null;
  }

  @override
  Future<void> saveCachedRoom(RoomInfo? room) async {
    if (room == null) {
      await _storage.delete(_roomCacheKey);
      return;
    }
    await _storage.write(_roomCacheKey, jsonEncode(room.toJson()));
  }

  @override
  Future<ActiveInvite?> loadActiveInvite() async {
    final raw = await _storage.read(_activeInviteKey);
    if (raw == null || raw.isEmpty) {
      return null;
    }
    try {
      return ActiveInvite.tryFromJson(jsonDecode(raw));
    } on FormatException {
      return null;
    } catch (_) {
      return null;
    }
  }

  @override
  Future<void> saveActiveInvite(ActiveInvite? invite) async {
    if (invite == null) {
      await _storage.delete(_activeInviteKey);
      return;
    }
    await _storage.write(_activeInviteKey, jsonEncode(invite.toJson()));
  }
}

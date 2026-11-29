import 'dart:convert';

import 'package:conduit/features/hosts/domain/ssh_key.dart';
import 'package:conduit/features/room/domain/room_identity.dart';
import 'package:conduit/features/room/domain/room_repository.dart';
import 'package:flutter/foundation.dart';
import 'package:flutter_secure_storage/flutter_secure_storage.dart';

class SecureRoomRepository implements RoomRepository {
  const SecureRoomRepository(this._storage, this._keyService);

  static const _identityKey = 'conduit.room.identity.v1';
  static const _relayKey = 'conduit.room.relay.v1';
  static const _pairedKey = 'conduit.room.paired.v1';
  static String get _comment => defaultTargetPlatform == TargetPlatform.iOS
      ? 'tunn-ios'
      : 'tunn-macos';

  final FlutterSecureStorage _storage;
  final SshKeyService _keyService;

  @override
  Future<RoomIdentity?> loadIdentity() async {
    final raw = await _storage.read(key: _identityKey);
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
    final generated = _keyService.generateEd25519(comment: _comment);
    final identity = RoomIdentity(
      privateKeyPem: generated.privateKeyPem,
      publicKeyOpenSsh: generated.details.publicKeyOpenSsh,
      fingerprintSha256: generated.details.fingerprintSha256,
      comment: generated.details.comment,
    );
    await _storage.write(
      key: _identityKey,
      value: jsonEncode(identity.toJson()),
    );
    return identity;
  }

  @override
  Future<void> clearIdentity() async {
    await _storage.delete(key: _identityKey);
    await _storage.write(key: _pairedKey, value: 'false');
  }

  @override
  Future<RelayConfig> loadRelay() async {
    final raw = await _storage.read(key: _relayKey);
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
    await _storage.write(key: _relayKey, value: jsonEncode(config.toJson()));
  }

  @override
  Future<bool> loadPaired() async {
    return await _storage.read(key: _pairedKey) == 'true';
  }

  @override
  Future<void> savePaired(bool paired) async {
    await _storage.write(key: _pairedKey, value: paired ? 'true' : 'false');
  }
}

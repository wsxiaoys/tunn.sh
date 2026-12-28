import 'dart:convert';

import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';
import 'package:tunn_app/features/room/domain/room_repository.dart';

/// Real SSH control-plane implementation of [RoomManagementService], running
/// `room`, `node`, `device`, and `invite` commands over `tunn_relay_exec`.
class NativeRoomManagementService implements RoomManagementService {
  NativeRoomManagementService({
    required RoomInfo? Function() readRoom,
    required RoomIdentity? Function() readIdentity,
    required RelayConfig Function() readRelay,
    required RoomRepository repository,
    RelayExecInvoker? invoke,
    DateTime Function()? clock,
  }) : _readRoom = readRoom,
       _readIdentity = readIdentity,
       _readRelay = readRelay,
       _repository = repository,
       _invoke = invoke ?? isolateRelayExec,
       _clock = clock ?? DateTime.now;

  static final RegExp _safeArgPattern = RegExp(r'^[A-Za-z0-9_@.:/+=,-]+$');

  final RoomInfo? Function() _readRoom;
  final RoomIdentity? Function() _readIdentity;
  final RelayConfig Function() _readRelay;
  final RoomRepository _repository;
  final RelayExecInvoker _invoke;
  final DateTime Function() _clock;

  ActiveInvite? _activeInvite;

  @override
  String get roomId => _readRoom()?.room ?? '';

  @override
  Future<List<RoomNode>> listNodes() async =>
      List<RoomNode>.unmodifiable(_readRoom()?.nodes ?? const []);

  @override
  Future<List<RoomDevice>> listDevices() async =>
      List<RoomDevice>.unmodifiable(_readRoom()?.devices ?? const []);

  @override
  Future<String> createRoom() async {
    final json = await _execJson('room create --json');
    final room = json['room'];
    if (room is! String || room.trim().isEmpty) {
      throw const AppFailure('The relay did not return a room ID.');
    }
    return room.trim();
  }

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    final kindArg = kind == InviteKind.node ? 'node' : 'device';
    final json = await _execJson('invite create --kind $kindArg --json');
    final secret = json['secret'];
    if (secret is! String || secret.isEmpty) {
      throw const AppFailure('The relay did not return an invite secret.');
    }
    final rawExpires = json['expires_at'];
    final expiresAt = rawExpires is String
        ? DateTime.tryParse(rawExpires)?.toUtc()
        : null;
    if (expiresAt == null) {
      throw const AppFailure('The relay returned an invalid invite expiry.');
    }
    final rawKind = json['kind'];
    final resolvedKind = switch (rawKind) {
      'node' => InviteKind.node,
      'device' => InviteKind.device,
      _ => kind,
    };
    final rawCode = json['code'];
    final code = rawCode is String ? rawCode : '';
    final String commandOrLink;
    if (resolvedKind == InviteKind.node) {
      final command = json['command'];
      if (command is! String || command.isEmpty) {
        throw const AppFailure('The relay did not return an invite command.');
      }
      commandOrLink = command;
    } else {
      final link = json['link'];
      if (link is! String || link.isEmpty) {
        throw const AppFailure('The relay did not return a pairing link.');
      }
      commandOrLink = link;
    }
    final invite = ActiveInvite(
      secret: secret,
      kind: resolvedKind,
      code: code,
      commandOrLink: commandOrLink,
      expiresAt: expiresAt,
    );
    _activeInvite = invite;
    await _repository.saveActiveInvite(invite);
    return invite;
  }

  @override
  Future<ActiveInvite?> restoreActiveInvite() async {
    final persisted = await _repository.loadActiveInvite();
    if (persisted == null) {
      _activeInvite = null;
      return null;
    }
    if (!persisted.expiresAt.isAfter(_clock().toUtc())) {
      _activeInvite = null;
      await _repository.saveActiveInvite(null);
      return null;
    }
    _activeInvite = persisted;
    return persisted;
  }

  @override
  Future<InviteStatus> pollInviteStatus(String secret) async {
    final json = await _execJson('invite status ${_arg(secret)} --json');
    final InviteStatus status;
    try {
      status = InviteStatus.fromJson(json);
    } on FormatException catch (error) {
      throw AppFailure('The relay returned an invalid invite status.', error.message);
    }
    if (status.state.isTerminal) {
      if (_activeInvite?.secret == secret) {
        _activeInvite = null;
      }
      await _repository.saveActiveInvite(null);
    }
    return status;
  }

  @override
  Future<void> approveInvite({
    required String name,
    bool restricted = false,
  }) async {
    final secret = _activeInvite?.secret ?? '';
    if (secret.isEmpty) {
      throw const AppFailure('No active invite to approve.');
    }
    final parts = <String>['invite', 'approve', _arg(secret)];
    final trimmedName = name.trim();
    if (trimmedName.isNotEmpty) {
      parts.addAll(['--name', _arg(trimmedName)]);
    }
    if (restricted) {
      parts.add('--restricted');
    }
    parts.add('--json');
    await _execJson(parts.join(' '));
    _activeInvite = null;
    await _repository.saveActiveInvite(null);
  }

  @override
  Future<void> denyInvite() async {
    final secret = _activeInvite?.secret ?? '';
    if (secret.isEmpty) {
      _activeInvite = null;
      await _repository.saveActiveInvite(null);
      return;
    }
    await _execJson('invite deny ${_arg(secret)} --json');
    _activeInvite = null;
    await _repository.saveActiveInvite(null);
  }

  @override
  Future<void> cancelInvite() async {
    final secret = _activeInvite?.secret ?? '';
    if (secret.isEmpty) {
      _activeInvite = null;
      await _repository.saveActiveInvite(null);
      return;
    }
    await _execJson('invite cancel ${_arg(secret)} --json');
    _activeInvite = null;
    await _repository.saveActiveInvite(null);
  }

  @override
  Future<RoomDevice> addSshKey({
    required String publicKey,
    required String name,
  }) async {
    final trimmedKey = publicKey.trim();
    final trimmedName = name.trim();
    final parts = <String>['device', 'add', '--key', _arg(trimmedKey)];
    if (trimmedName.isNotEmpty) {
      parts.addAll(['--name', _arg(trimmedName)]);
    }
    parts.add('--json');
    final json = await _execJson(parts.join(' '));
    final rawName = json['name'];
    final rawFp = json['fingerprint'];
    final rawAdded = json['added'];
    final parsedAdded = rawAdded is String
        ? DateTime.tryParse(rawAdded)?.toUtc()
        : null;
    return RoomDevice(
      name: rawName is String && rawName.isNotEmpty ? rawName : trimmedName,
      fingerprint: rawFp is String ? rawFp : '',
      isSelf: json['self'] == true,
      addedAt: parsedAdded ?? _clock().toUtc(),
    );
  }

  @override
  Future<void> renameNode({
    required String oldName,
    required String newName,
  }) async {
    await _execJson(
      'node edit ${_arg(oldName)} --name ${_arg(newName.trim())} --json',
    );
  }

  @override
  Future<void> setNodeRestricted(String name, bool restricted) async {
    final flag = restricted ? 'true' : 'false';
    await _execJson('node edit ${_arg(name)} --restricted=$flag --json');
  }

  @override
  Future<void> revokeNode(String name) async {
    await _execJson('node revoke ${_arg(name)} --json');
  }

  @override
  Future<void> renameDevice({
    required String oldName,
    required String newName,
  }) async {
    await _execJson(
      'device edit ${_arg(oldName)} --name ${_arg(newName.trim())} --json',
    );
  }

  @override
  Future<void> revokeDevice(String name) async {
    await _execJson('device revoke ${_arg(name)} --json');
  }

  @override
  Future<void> closeRoom(String confirmRoomId) async {
    final json = await _execJson(
      'room close --confirm ${_arg(confirmRoomId.trim())} --json',
    );
    if (json['closed'] != true) {
      throw const AppFailure('The relay did not confirm closing the room.');
    }
    _activeInvite = null;
    await _repository.saveCachedRoom(null);
    await _repository.savePaired(false);
    await _repository.saveActiveInvite(null);
  }

  Future<Map<String, Object?>> _execJson(String cmd) async {
    final identity = _readIdentity();
    if (identity == null) {
      throw const AppFailure('Room identity is not ready.');
    }
    final relay = _readRelay();
    if (!relay.isValid) {
      throw const AppFailure('Invalid relay configuration.');
    }
    final raw = await _invoke(
      relay: relay.endpoint,
      user: defaultRelayUsername,
      keyPem: identity.privateKeyPem,
      relayHostKey: relay.hostKey.trim(),
      cmd: cmd,
    );
    if (raw == null) {
      throw const AppFailure(
        'The embedded tunn dial engine is unavailable on this build.',
      );
    }
    final stdout = parseTunnRelayExec(raw);
    return _decodeJsonObject(stdout);
  }

  static Map<String, Object?> _decodeJsonObject(String stdout) {
    final trimmed = stdout.trim();
    if (trimmed.isEmpty) {
      throw const AppFailure('The relay returned an empty response.');
    }
    final Object? decoded;
    try {
      decoded = jsonDecode(trimmed);
    } on FormatException {
      throw const AppFailure('The relay returned an invalid JSON response.');
    }
    if (decoded is! Map) {
      throw const AppFailure('The relay returned an invalid JSON response.');
    }
    return decoded.cast<String, Object?>();
  }

  static String _arg(String value) {
    if (value.isEmpty) {
      return '""';
    }
    if (!value.startsWith('-') && _safeArgPattern.hasMatch(value)) {
      return value;
    }
    final escaped = value.replaceAll(r'\', r'\\').replaceAll('"', r'\"');
    return '"$escaped"';
  }
}

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

/// A client device (phone, laptop, or standalone SSH key) authorized in a room.
@immutable
class RoomDevice {
  const RoomDevice({
    required this.name,
    required this.fingerprint,
    required this.isSelf,
    required this.addedAt,
  });

  final String name;
  final String fingerprint;
  final bool isSelf;
  final DateTime addedAt;

  RoomDevice copyWith({
    String? name,
    String? fingerprint,
    bool? isSelf,
    DateTime? addedAt,
  }) {
    return RoomDevice(
      name: name ?? this.name,
      fingerprint: fingerprint ?? this.fingerprint,
      isSelf: isSelf ?? this.isSelf,
      addedAt: addedAt ?? this.addedAt,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is RoomDevice &&
      other.name == name &&
      other.fingerprint == fingerprint &&
      other.isSelf == isSelf &&
      other.addedAt == addedAt;

  @override
  int get hashCode => Object.hash(name, fingerprint, isSelf, addedAt);
}

/// Whether an active invite is enrolling a computer (node) or a client device.
enum InviteKind { node, device }

/// An incoming claim waiting for admin approval on an [ActiveInvite].
@immutable
class InviteClaim {
  const InviteClaim({
    required this.suggestedName,
    required this.fingerprint,
  });

  final String suggestedName;
  final String fingerprint;

  @override
  bool operator ==(Object other) =>
      other is InviteClaim &&
      other.suggestedName == suggestedName &&
      other.fingerprint == fingerprint;

  @override
  int get hashCode => Object.hash(suggestedName, fingerprint);
}

/// An in-flight room invite, either waiting for a peer or holding a
/// [pendingClaim] that needs explicit approval.
@immutable
class ActiveInvite {
  const ActiveInvite({
    required this.kind,
    required this.code,
    required this.commandOrLink,
    required this.expiresAt,
    this.pendingClaim,
  });

  final InviteKind kind;
  final String code;
  final String commandOrLink;
  final DateTime expiresAt;
  final InviteClaim? pendingClaim;

  ActiveInvite copyWith({
    InviteKind? kind,
    String? code,
    String? commandOrLink,
    DateTime? expiresAt,
    InviteClaim? pendingClaim,
    bool clearPendingClaim = false,
  }) {
    return ActiveInvite(
      kind: kind ?? this.kind,
      code: code ?? this.code,
      commandOrLink: commandOrLink ?? this.commandOrLink,
      expiresAt: expiresAt ?? this.expiresAt,
      pendingClaim: clearPendingClaim
          ? null
          : (pendingClaim ?? this.pendingClaim),
    );
  }

  @override
  bool operator ==(Object other) =>
      other is ActiveInvite &&
      other.kind == kind &&
      other.code == code &&
      other.commandOrLink == commandOrLink &&
      other.expiresAt == expiresAt &&
      other.pendingClaim == pendingClaim;

  @override
  int get hashCode =>
      Object.hash(kind, code, commandOrLink, expiresAt, pendingClaim);
}

/// Formats a long SHA-256 fingerprint for compact row subtitles while keeping
/// both prefix and suffix readable.
String formatCompactFingerprint(String fingerprint) {
  final trimmed = fingerprint.trim();
  if (trimmed.length <= 24) {
    return trimmed;
  }
  return '${trimmed.substring(0, 16)}…${trimmed.substring(trimmed.length - 6)}';
}

/// Backend seam for in-app room management (invites, nodes, devices, room
/// lifecycle). Implemented in-memory by [MockRoomManagementService] for UI
/// previews and tests, and ready for future Go/FFI wiring.
abstract interface class RoomManagementService {
  String get roomId;

  Future<List<RoomNode>> listNodes();
  Future<List<RoomDevice>> listDevices();

  Future<ActiveInvite> startInvite(InviteKind kind);
  Future<ActiveInvite?> simulateIncomingClaim({
    String? suggestedName,
    String? fingerprint,
  });
  Future<void> approveInvite({required String name});
  Future<void> denyInvite();
  Future<void> cancelInvite();

  Future<RoomDevice> addSshKey({
    required String publicKey,
    required String name,
  });

  Future<void> renameNode({
    required String oldName,
    required String newName,
  });
  Future<void> editNodeNote({
    required String name,
    required String note,
  });
  Future<void> revokeNode(String name);

  Future<void> renameDevice({
    required String oldName,
    required String newName,
  });
  Future<void> revokeDevice(String name);

  Future<void> closeRoom(String confirmRoomId);
}

/// In-memory mock implementation of [RoomManagementService] with neutral
/// fixture data and a helper to simulate incoming invite claims.
class MockRoomManagementService implements RoomManagementService {
  MockRoomManagementService({
    this.roomId = 'calm-otter-42',
    List<RoomNode>? initialNodes,
    List<RoomDevice>? initialDevices,
    ActiveInvite? initialInvite,
    DateTime Function()? clock,
  }) : _clock = clock ?? DateTime.now,
       _nodes = List<RoomNode>.from(initialNodes ?? defaultNodes),
       _devices = List<RoomDevice>.from(initialDevices ?? defaultDevices),
       _activeInvite = initialInvite;

  static final List<RoomNode> defaultNodes = <RoomNode>[
    const RoomNode(
      name: 'workstation-a',
      status: NodeStatus.online,
      platform: 'linux/amd64',
      note: 'primary dev box',
    ),
    const RoomNode(
      name: 'build-box',
      status: NodeStatus.online,
      platform: 'linux/arm64',
      note: 'CI runner',
    ),
  ];

  static final List<RoomDevice> defaultDevices = <RoomDevice>[
    RoomDevice(
      name: 'phone-1',
      fingerprint: 'SHA256:9xK4mN2pQ7vR1sT8wY3zA6bC5dE0fG2hJ4kL8mN1pQ0',
      isSelf: true,
      addedAt: DateTime.utc(2026, 3, 12),
    ),
    RoomDevice(
      name: 'laptop-1',
      fingerprint: 'SHA256:4bC8dE2fG6hJ0kL4mN8pQ2rS6tU0vW4xY8zA2bC6dE1',
      isSelf: false,
      addedAt: DateTime.utc(2026, 3, 18),
    ),
  ];

  @override
  final String roomId;

  final DateTime Function() _clock;
  final List<RoomNode> _nodes;
  final List<RoomDevice> _devices;
  ActiveInvite? _activeInvite;
  bool _closed = false;

  /// Synchronous snapshot used to seed the controller without an initial flash.
  List<RoomNode> get nodesSnapshot => List<RoomNode>.unmodifiable(_nodes);

  /// Synchronous snapshot used to seed the controller without an initial flash.
  List<RoomDevice> get devicesSnapshot =>
      List<RoomDevice>.unmodifiable(_devices);

  /// Synchronous snapshot of the active invite.
  ActiveInvite? get activeInviteSnapshot => _activeInvite;

  /// Whether [closeRoom] has been completed.
  bool get isClosed => _closed;

  @override
  Future<List<RoomNode>> listNodes() async => nodesSnapshot;

  @override
  Future<List<RoomDevice>> listDevices() async => devicesSnapshot;

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    final now = _clock();
    final invite = switch (kind) {
      InviteKind.node => ActiveInvite(
        kind: InviteKind.node,
        code: 'K7QW2-9XM4T',
        commandOrLink: 'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
        expiresAt: now.add(const Duration(minutes: 9, seconds: 42)),
      ),
      InviteKind.device => ActiveInvite(
        kind: InviteKind.device,
        code: 'D4RP8-3VN6K',
        commandOrLink: 'https://app.tunn.sh/#t=mock-pair-D4RP8-3VN6K',
        expiresAt: now.add(const Duration(minutes: 5)),
      ),
    };
    _activeInvite = invite;
    return invite;
  }

  @override
  Future<ActiveInvite?> simulateIncomingClaim({
    String? suggestedName,
    String? fingerprint,
  }) async {
    final current = _activeInvite;
    if (current == null) {
      return null;
    }
    final defaultName = current.kind == InviteKind.node
        ? 'workstation-a'
        : 'tablet-1';
    final defaultFp = current.kind == InviteKind.node
        ? 'SHA256:7fA3bC9dE1fG5hJ2kL8mN4pQ0rS6tU3vW9xY1zA5bC2'
        : 'SHA256:2dE6fG0hJ4kL8mN2pQ6rS0tU4vW8xY2zA6bC0dE4fG9';
    final updated = current.copyWith(
      pendingClaim: InviteClaim(
        suggestedName: (suggestedName ?? '').trim().isEmpty
            ? defaultName
            : suggestedName!.trim(),
        fingerprint: (fingerprint ?? '').trim().isEmpty
            ? defaultFp
            : fingerprint!.trim(),
      ),
    );
    _activeInvite = updated;
    return updated;
  }

  @override
  Future<void> approveInvite({required String name}) async {
    final current = _activeInvite;
    final claim = current?.pendingClaim;
    if (current == null || claim == null) {
      throw StateError('No pending connection request to approve.');
    }
    final trimmed = name.trim();
    if (trimmed.isEmpty) {
      throw ArgumentError('Name cannot be empty.');
    }
    switch (current.kind) {
      case InviteKind.node:
        final exists = _nodes.any((node) => node.name == trimmed);
        if (!exists) {
          _nodes.add(
            RoomNode(
              name: trimmed,
              status: NodeStatus.online,
              platform: 'linux/amd64',
            ),
          );
        }
      case InviteKind.device:
        final exists = _devices.any((device) => device.name == trimmed);
        if (!exists) {
          _devices.add(
            RoomDevice(
              name: trimmed,
              fingerprint: claim.fingerprint,
              isSelf: false,
              addedAt: _clock(),
            ),
          );
        }
    }
    _activeInvite = null;
  }

  @override
  Future<void> denyInvite() async {
    final current = _activeInvite;
    if (current == null) return;
    _activeInvite = current.copyWith(clearPendingClaim: true);
  }

  @override
  Future<void> cancelInvite() async {
    _activeInvite = null;
  }

  @override
  Future<RoomDevice> addSshKey({
    required String publicKey,
    required String name,
  }) async {
    final trimmedKey = publicKey.trim();
    const validPrefixes = <String>[
      'ssh-ed25519 ',
      'ssh-rsa ',
      'ecdsa-sha2-',
      'sk-ssh-ed25519@',
      'sk-ecdsa-sha2-',
    ];
    final valid = validPrefixes.any(trimmedKey.startsWith);
    if (!valid || trimmedKey.split(RegExp(r'\s+')).length < 2) {
      throw ArgumentError(
        'Enter a valid OpenSSH public key (e.g. ssh-ed25519 AAAA…).',
      );
    }
    final trimmedName = name.trim().isEmpty
        ? 'device-${_devices.length + 1}'
        : name.trim();
    if (_devices.any((d) => d.name == trimmedName)) {
      throw ArgumentError('A device named "$trimmedName" already exists.');
    }
    final device = RoomDevice(
      name: trimmedName,
      fingerprint: _deriveMockFingerprint(trimmedKey),
      isSelf: false,
      addedAt: _clock(),
    );
    _devices.add(device);
    return device;
  }

  @override
  Future<void> renameNode({
    required String oldName,
    required String newName,
  }) async {
    final trimmed = newName.trim();
    if (trimmed.isEmpty) {
      throw ArgumentError('Node name cannot be empty.');
    }
    final index = _nodes.indexWhere((node) => node.name == oldName);
    if (index == -1) {
      throw StateError('Node "$oldName" was not found.');
    }
    if (oldName != trimmed && _nodes.any((node) => node.name == trimmed)) {
      throw ArgumentError('A node named "$trimmed" already exists.');
    }
    final existing = _nodes[index];
    _nodes[index] = RoomNode(
      name: trimmed,
      status: existing.status,
      platform: existing.platform,
      note: existing.note,
      restricted: existing.restricted,
      relay: existing.relay,
      nat: existing.nat,
      hostKey: existing.hostKey,
      shell: existing.shell,
      agents: existing.agents,
      agentsBlob: existing.agentsBlob,
      hasVerifiedAgentsSnapshot: existing.hasVerifiedAgentsSnapshot,
    );
  }

  @override
  Future<void> editNodeNote({
    required String name,
    required String note,
  }) async {
    final index = _nodes.indexWhere((node) => node.name == name);
    if (index == -1) {
      throw StateError('Node "$name" was not found.');
    }
    final existing = _nodes[index];
    _nodes[index] = RoomNode(
      name: existing.name,
      status: existing.status,
      platform: existing.platform,
      note: note.trim(),
      restricted: existing.restricted,
      relay: existing.relay,
      nat: existing.nat,
      hostKey: existing.hostKey,
      shell: existing.shell,
      agents: existing.agents,
      agentsBlob: existing.agentsBlob,
      hasVerifiedAgentsSnapshot: existing.hasVerifiedAgentsSnapshot,
    );
  }

  @override
  Future<void> revokeNode(String name) async {
    final removed = _nodes.length;
    _nodes.removeWhere((node) => node.name == name);
    if (_nodes.length == removed) {
      throw StateError('Node "$name" was not found.');
    }
  }

  @override
  Future<void> renameDevice({
    required String oldName,
    required String newName,
  }) async {
    final trimmed = newName.trim();
    if (trimmed.isEmpty) {
      throw ArgumentError('Device name cannot be empty.');
    }
    final index = _devices.indexWhere((device) => device.name == oldName);
    if (index == -1) {
      throw StateError('Device "$oldName" was not found.');
    }
    if (oldName != trimmed &&
        _devices.any((device) => device.name == trimmed)) {
      throw ArgumentError('A device named "$trimmed" already exists.');
    }
    _devices[index] = _devices[index].copyWith(name: trimmed);
  }

  @override
  Future<void> revokeDevice(String name) async {
    if (_devices.length <= 1) {
      throw StateError('Cannot revoke the last remaining device in the room.');
    }
    final before = _devices.length;
    _devices.removeWhere((device) => device.name == name);
    if (_devices.length == before) {
      throw StateError('Device "$name" was not found.');
    }
  }

  @override
  Future<void> closeRoom(String confirmRoomId) async {
    if (confirmRoomId.trim() != roomId) {
      throw ArgumentError('Room ID does not match "$roomId".');
    }
    _closed = true;
    _activeInvite = null;
    _nodes.clear();
    _devices.clear();
  }

  static String _deriveMockFingerprint(String input) {
    const alphabet =
        'ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789';
    var hash = 0x811c9dc5;
    for (final unit in input.codeUnits) {
      hash ^= unit;
      hash = (hash * 0x01000193) & 0x7fffffff;
    }
    final buffer = StringBuffer('SHA256:');
    var state = hash == 0 ? 0x13579bdf : hash;
    for (var i = 0; i < 43; i++) {
      state = ((state * 1103515245) + 12345) & 0x7fffffff;
      buffer.write(alphabet[state % alphabet.length]);
    }
    return buffer.toString();
  }
}

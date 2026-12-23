import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';

/// Test-only in-memory mock implementation of [RoomManagementService] with
/// neutral fixture data and a helper to simulate incoming invite claims.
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

  List<RoomNode> get nodesSnapshot => List<RoomNode>.unmodifiable(_nodes);
  List<RoomDevice> get devicesSnapshot =>
      List<RoomDevice>.unmodifiable(_devices);
  ActiveInvite? get activeInviteSnapshot => _activeInvite;
  bool get isClosed => _closed;

  @override
  Future<List<RoomNode>> listNodes() async => nodesSnapshot;

  @override
  Future<List<RoomDevice>> listDevices() async => devicesSnapshot;

  @override
  Future<String> createRoom() async => roomId;

  @override
  Future<ActiveInvite> startInvite(InviteKind kind) async {
    final now = _clock();
    final invite = switch (kind) {
      InviteKind.node => ActiveInvite(
        secret: 'mock-node-secret',
        kind: InviteKind.node,
        code: 'K7QW2-9XM4T',
        commandOrLink: 'ssh tunn.sh connect --code K7QW2-9XM4T | sh',
        expiresAt: now.add(const Duration(minutes: 9, seconds: 42)),
      ),
      InviteKind.device => ActiveInvite(
        secret: 'mock-device-secret',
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
  Future<ActiveInvite?> restoreActiveInvite() async => _activeInvite;

  @override
  Future<InviteStatus> pollInviteStatus(String secret) async {
    final current = _activeInvite;
    if (current == null || current.secret != secret) {
      return const InviteStatus(state: InviteState.expired);
    }
    final claim = current.pendingClaim;
    if (claim != null) {
      return InviteStatus(
        state: InviteState.pending,
        claim: claim,
        expiresAt: current.expiresAt,
      );
    }
    return InviteStatus(
      state: InviteState.waiting,
      expiresAt: current.expiresAt,
    );
  }

  /// Test-only helper to attach a pending claim to the active invite.
  ActiveInvite? simulateIncomingClaim({
    String? suggestedName,
    String? fingerprint,
  }) {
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
  Future<void> approveInvite({
    required String name,
    bool restricted = false,
  }) async {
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
              restricted: restricted,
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
    _activeInvite = null;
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
  Future<void> setNodeRestricted(String name, bool restricted) async {
    final index = _nodes.indexWhere((node) => node.name == name);
    if (index == -1) {
      throw StateError('Node "$name" was not found.');
    }
    final existing = _nodes[index];
    _nodes[index] = RoomNode(
      name: existing.name,
      status: existing.status,
      platform: existing.platform,
      note: existing.note,
      restricted: restricted,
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

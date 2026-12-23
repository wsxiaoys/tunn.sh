import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

export 'room_info.dart' show RoomDevice;

/// Whether an active invite is enrolling a computer (node) or a client device.
enum InviteKind { node, device }

/// Wire state of an invite returned by `invite status <secret> --json`.
enum InviteState {
  waiting,
  pending,
  approved,
  denied,
  expired,
  canceled;

  bool get isTerminal =>
      this == InviteState.approved ||
      this == InviteState.denied ||
      this == InviteState.expired ||
      this == InviteState.canceled;

  static InviteState? fromWire(Object? raw) => switch (raw) {
    'waiting' => InviteState.waiting,
    'pending' => InviteState.pending,
    'approved' => InviteState.approved,
    'denied' => InviteState.denied,
    'expired' => InviteState.expired,
    'canceled' => InviteState.canceled,
    _ => null,
  };
}

/// An incoming claim waiting for admin approval on an [ActiveInvite].
@immutable
class InviteClaim {
  const InviteClaim({
    required this.suggestedName,
    required this.fingerprint,
  });

  final String suggestedName;
  final String fingerprint;

  /// Alias matching the wire `claim.label` field.
  String get label => suggestedName;

  @override
  bool operator ==(Object other) =>
      other is InviteClaim &&
      other.suggestedName == suggestedName &&
      other.fingerprint == fingerprint;

  @override
  int get hashCode => Object.hash(suggestedName, fingerprint);
}

/// Snapshot of an invite's state returned by `invite status <secret> --json`.
@immutable
class InviteStatus {
  const InviteStatus({
    required this.state,
    this.claim,
    this.name = '',
    this.expiresAt,
  });

  final InviteState state;
  final InviteClaim? claim;
  final String name;
  final DateTime? expiresAt;

  factory InviteStatus.fromJson(Map<String, Object?> json) {
    final state = InviteState.fromWire(json['state']);
    if (state == null) {
      throw FormatException('invite status: invalid state "${json['state']}"');
    }
    final rawExpires = json['expires_at'];
    final expiresAt = rawExpires is String
        ? DateTime.tryParse(rawExpires)?.toUtc()
        : null;
    final rawName = json['name'];
    final name = rawName is String ? rawName : '';
    final rawClaim = json['claim'];
    InviteClaim? claim;
    if (rawClaim is Map) {
      final fp = rawClaim['fingerprint'];
      final label = rawClaim['label'];
      claim = InviteClaim(
        suggestedName: label is String ? label : '',
        fingerprint: fp is String ? fp : '',
      );
    }
    return InviteStatus(
      state: state,
      claim: claim,
      name: name,
      expiresAt: expiresAt,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is InviteStatus &&
      other.state == state &&
      other.claim == claim &&
      other.name == name &&
      other.expiresAt == expiresAt;

  @override
  int get hashCode => Object.hash(state, claim, name, expiresAt);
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
    this.secret = '',
    this.pendingClaim,
  });

  final String secret;
  final InviteKind kind;
  final String code;
  final String commandOrLink;
  final DateTime expiresAt;
  final InviteClaim? pendingClaim;

  Map<String, Object?> toJson() => {
    'secret': secret,
    'kind': kind == InviteKind.node ? 'node' : 'device',
    'code': code,
    'command_or_link': commandOrLink,
    'expires_at': expiresAt.toUtc().toIso8601String(),
  };

  /// Tolerant parser for locally persisted invites. Returns null on corrupt or
  /// incomplete payloads.
  static ActiveInvite? tryFromJson(Object? raw) {
    if (raw is! Map) return null;
    final secret = raw['secret'];
    final rawKind = raw['kind'];
    final rawExpires = raw['expires_at'];
    if (secret is! String || secret.isEmpty) return null;
    final InviteKind kind;
    if (rawKind == 'node') {
      kind = InviteKind.node;
    } else if (rawKind == 'device') {
      kind = InviteKind.device;
    } else {
      return null;
    }
    if (rawExpires is! String) return null;
    final expiresAt = DateTime.tryParse(rawExpires)?.toUtc();
    if (expiresAt == null) return null;
    final code = raw['code'];
    final commandOrLink = raw['command_or_link'];
    return ActiveInvite(
      secret: secret,
      kind: kind,
      code: code is String ? code : '',
      commandOrLink: commandOrLink is String ? commandOrLink : '',
      expiresAt: expiresAt,
    );
  }

  ActiveInvite copyWith({
    String? secret,
    InviteKind? kind,
    String? code,
    String? commandOrLink,
    DateTime? expiresAt,
    InviteClaim? pendingClaim,
    bool clearPendingClaim = false,
  }) {
    return ActiveInvite(
      secret: secret ?? this.secret,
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
      other.secret == secret &&
      other.kind == kind &&
      other.code == code &&
      other.commandOrLink == commandOrLink &&
      other.expiresAt == expiresAt &&
      other.pendingClaim == pendingClaim;

  @override
  int get hashCode =>
      Object.hash(secret, kind, code, commandOrLink, expiresAt, pendingClaim);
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
/// lifecycle). Implemented over `tunn_relay_exec` by
/// `NativeRoomManagementService`.
abstract interface class RoomManagementService {
  String get roomId;

  Future<List<RoomNode>> listNodes();
  Future<List<RoomDevice>> listDevices();

  Future<String> createRoom();

  Future<ActiveInvite> startInvite(InviteKind kind);
  Future<ActiveInvite?> restoreActiveInvite();
  Future<InviteStatus> pollInviteStatus(String secret);
  Future<void> approveInvite({required String name, bool restricted = false});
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
  Future<void> setNodeRestricted(String name, bool restricted);
  Future<void> revokeNode(String name);

  Future<void> renameDevice({
    required String oldName,
    required String newName,
  });
  Future<void> revokeDevice(String name);

  Future<void> closeRoom(String confirmRoomId);
}

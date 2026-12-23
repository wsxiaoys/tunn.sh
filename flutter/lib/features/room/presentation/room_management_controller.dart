import 'dart:async';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';

/// Presentation controller for in-app room management: active node/device
/// invites (with visibility-scoped polling), member lists, and room lifecycle
/// actions.
class RoomManagementController extends ChangeNotifier {
  RoomManagementController({
    required RoomManagementService service,
    DateTime Function()? clock,
    Duration invitePollInterval = const Duration(seconds: 1),
  }) : _service = service,
       _clock = clock ?? DateTime.now,
       _invitePollInterval = invitePollInterval;

  final RoomManagementService _service;
  final DateTime Function() _clock;
  final Duration _invitePollInterval;

  List<RoomNode> _nodes = const <RoomNode>[];
  List<RoomDevice> _devices = const <RoomDevice>[];
  ActiveInvite? _activeInvite;
  String? _inviteNotice;
  int _inFlightCount = 0;
  Future<void> _queue = Future<void>.value();
  String? _errorMessage;
  bool _roomClosed = false;
  bool _disposed = false;

  int _inviteViewCount = 0;
  Timer? _invitePollTimer;
  bool _pollInFlight = false;

  String get roomId => _service.roomId;
  DateTime Function() get clock => _clock;
  List<RoomNode> get nodes => _nodes;
  List<RoomDevice> get devices => _devices;
  ActiveInvite? get activeInvite => _activeInvite;
  bool get busy => _inFlightCount > 0;
  String? get errorMessage => _errorMessage;
  bool get roomClosed => _roomClosed;

  /// At least one device must remain authorized in the room.
  bool get canRevokeDevice => _devices.length > 1;

  /// Returns and clears the one-shot terminal invite notice (e.g. approved,
  /// denied, cancelled, expired) so the UI renders it once.
  String? takeInviteNotice() {
    final notice = _inviteNotice;
    _inviteNotice = null;
    return notice;
  }

  void clearError() {
    if (_disposed || _errorMessage == null) return;
    _errorMessage = null;
    _notify();
  }

  /// Registers a visible invite surface (RoomPage banner or invite sheet) so
  /// `invite status` polling runs while an active invite exists.
  void registerInviteView() {
    if (_disposed) return;
    _inviteViewCount += 1;
    _syncInvitePolling();
  }

  /// Unregisters a previously registered invite surface. Stops polling when
  /// the last visible surface closes.
  void unregisterInviteView() {
    if (_inviteViewCount > 0) {
      _inviteViewCount -= 1;
    }
    _syncInvitePolling();
  }

  /// Restores any persisted unexpired invite and refreshes the member lists.
  Future<void> restore() async {
    try {
      _activeInvite = await _service.restoreActiveInvite();
    } catch (_) {
      _activeInvite = null;
    }
    if (_disposed) return;
    _syncInvitePolling();
    await refresh();
  }

  Future<void> refresh() async {
    await _run(() async {
      final nodes = await _service.listNodes();
      if (_disposed) return;
      final devices = await _service.listDevices();
      if (_disposed) return;
      _nodes = nodes;
      _devices = devices;
    });
  }

  /// Quietly syncs nodes and devices from the service without toggling [busy]
  /// or [errorMessage], notifying listeners only when the lists changed.
  Future<void> syncMembers() async {
    if (_disposed) return;
    try {
      final nextNodes = await _service.listNodes();
      final nextDevices = await _service.listDevices();
      if (_disposed) return;
      final nodesChanged = !_sameNodes(_nodes, nextNodes);
      final devicesChanged = !listEquals(_devices, nextDevices);
      if (!nodesChanged && !devicesChanged) return;
      _nodes = nextNodes;
      _devices = nextDevices;
      _notify();
    } catch (_) {
      // Quiet sync: never surface a background error over the UI.
    }
  }

  /// Clears room-scoped state and stops invite polling (used when returning to
  /// onboarding after close-room or disconnect).
  void clearRoomState() {
    _stopInvitePolling();
    _nodes = const <RoomNode>[];
    _devices = const <RoomDevice>[];
    _activeInvite = null;
    _inviteNotice = null;
    _errorMessage = null;
    _notify();
  }

  Future<ActiveInvite?> startInvite(InviteKind kind) async {
    // Clear any terminal notice left over from a previous invite before the
    // busy notification fires, so a notice that settled while no sheet was
    // mounted cannot pop the sheet that is starting this invite.
    _inviteNotice = null;
    ActiveInvite? started;
    await _run(() async {
      final invite = await _service.startInvite(kind);
      if (_disposed) return;
      started = invite;
      _activeInvite = invite;
      _inviteNotice = null;
      _syncInvitePolling();
    });
    return started;
  }

  Future<bool> approveInvite({
    required String name,
    bool restricted = false,
  }) async {
    return _run(() async {
      await _service.approveInvite(name: name, restricted: restricted);
      if (_disposed) return;
      _activeInvite = null;
      _stopInvitePolling();
      final nodes = await _service.listNodes();
      if (_disposed) return;
      final devices = await _service.listDevices();
      if (_disposed) return;
      _nodes = nodes;
      _devices = devices;
    });
  }

  Future<bool> denyInvite() async {
    return _run(() async {
      await _service.denyInvite();
      if (_disposed) return;
      _activeInvite = null;
      _stopInvitePolling();
      _inviteNotice = 'Connection request denied';
    });
  }

  Future<bool> cancelInvite() async {
    return _run(() async {
      await _service.cancelInvite();
      if (_disposed) return;
      _activeInvite = null;
      _stopInvitePolling();
      _inviteNotice = 'Invite cancelled';
    });
  }

  Future<bool> addSshKey({
    required String publicKey,
    required String name,
  }) async {
    return _run(() async {
      await _service.addSshKey(publicKey: publicKey, name: name);
      if (_disposed) return;
      final devices = await _service.listDevices();
      if (_disposed) return;
      _devices = devices;
    });
  }

  Future<bool> renameNode({
    required String oldName,
    required String newName,
  }) async {
    return _run(() async {
      await _service.renameNode(oldName: oldName, newName: newName);
      if (_disposed) return;
      final nodes = await _service.listNodes();
      if (_disposed) return;
      _nodes = nodes;
    });
  }

  Future<bool> editNodeNote({
    required String name,
    required String note,
  }) async {
    return _run(() async {
      await _service.editNodeNote(name: name, note: note);
      if (_disposed) return;
      final nodes = await _service.listNodes();
      if (_disposed) return;
      _nodes = nodes;
    });
  }

  Future<bool> setNodeRestricted(String name, bool restricted) async {
    return _run(() async {
      await _service.setNodeRestricted(name, restricted);
      if (_disposed) return;
      final nodes = await _service.listNodes();
      if (_disposed) return;
      _nodes = nodes;
    });
  }

  Future<bool> revokeNode(String name) async {
    return _run(() async {
      await _service.revokeNode(name);
      if (_disposed) return;
      final nodes = await _service.listNodes();
      if (_disposed) return;
      _nodes = nodes;
    });
  }

  Future<bool> renameDevice({
    required String oldName,
    required String newName,
  }) async {
    return _run(() async {
      await _service.renameDevice(oldName: oldName, newName: newName);
      if (_disposed) return;
      final devices = await _service.listDevices();
      if (_disposed) return;
      _devices = devices;
    });
  }

  Future<bool> revokeDevice(String name) async {
    return _run(() async {
      await _service.revokeDevice(name);
      if (_disposed) return;
      final devices = await _service.listDevices();
      if (_disposed) return;
      _devices = devices;
    });
  }

  Future<bool> closeRoom({String? confirmRoomId}) async {
    return _run(() async {
      await _service.closeRoom(confirmRoomId ?? roomId);
      if (_disposed) return;
      _roomClosed = true;
      _activeInvite = null;
      _stopInvitePolling();
      _nodes = const <RoomNode>[];
      _devices = const <RoomDevice>[];
    });
  }

  @override
  void dispose() {
    _disposed = true;
    _stopInvitePolling();
    super.dispose();
  }

  void _syncInvitePolling() {
    final invite = _activeInvite;
    final shouldPoll =
        !_disposed &&
        _inviteViewCount > 0 &&
        invite != null &&
        invite.secret.isNotEmpty;
    if (shouldPoll) {
      _invitePollTimer ??= Timer.periodic(
        _invitePollInterval,
        (_) => unawaited(_pollInviteOnce()),
      );
    } else {
      _stopInvitePolling();
    }
  }

  void _stopInvitePolling() {
    _invitePollTimer?.cancel();
    _invitePollTimer = null;
  }

  Future<void> _pollInviteOnce() async {
    if (_disposed || _pollInFlight) return;
    final invite = _activeInvite;
    if (invite == null || invite.secret.isEmpty || _inviteViewCount <= 0) {
      _syncInvitePolling();
      return;
    }
    _pollInFlight = true;
    try {
      final status = await _service.pollInviteStatus(invite.secret);
      if (_disposed || _activeInvite?.secret != invite.secret) return;
      switch (status.state) {
        case InviteState.waiting:
          final nextExpires = status.expiresAt ?? invite.expiresAt;
          final nextInvite = invite.copyWith(
            expiresAt: nextExpires,
            clearPendingClaim: true,
          );
          if (nextInvite != _activeInvite) {
            _activeInvite = nextInvite;
            _notify();
          }
        case InviteState.pending:
          final claim = status.claim;
          final label = (claim?.label ?? '').trim();
          final suggestedName = label.isNotEmpty ? label : status.name;
          final nextClaim = InviteClaim(
            suggestedName: suggestedName,
            fingerprint: claim?.fingerprint ?? '',
          );
          final nextInvite = invite.copyWith(
            expiresAt: status.expiresAt ?? invite.expiresAt,
            pendingClaim: nextClaim,
          );
          if (nextInvite != _activeInvite) {
            _activeInvite = nextInvite;
            _notify();
          }
        case InviteState.approved:
          _activeInvite = null;
          _stopInvitePolling();
          final joinedName = status.name.trim();
          _inviteNotice = joinedName.isNotEmpty
              ? '$joinedName joined the room'
              : (invite.kind == InviteKind.device
                    ? 'Device added'
                    : 'Computer added');
          try {
            final nodes = await _service.listNodes();
            if (_disposed) return;
            final devices = await _service.listDevices();
            if (_disposed) return;
            _nodes = nodes;
            _devices = devices;
          } catch (_) {
            // Keep existing lists if refresh fails.
          }
          _notify();
        case InviteState.denied:
          _activeInvite = null;
          _stopInvitePolling();
          _inviteNotice = 'Connection request denied';
          _notify();
        case InviteState.canceled:
          _activeInvite = null;
          _stopInvitePolling();
          _inviteNotice = 'Invite cancelled';
          _notify();
        case InviteState.expired:
          _activeInvite = null;
          _stopInvitePolling();
          _inviteNotice = 'Invite expired';
          _notify();
      }
    } catch (_) {
      // Transient poll errors are swallowed; the next tick will retry.
    } finally {
      _pollInFlight = false;
      _syncInvitePolling();
    }
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  Future<bool> _run(Future<void> Function() action) {
    if (_disposed) return Future<bool>.value(false);
    _inFlightCount += 1;
    if (_inFlightCount == 1) {
      _errorMessage = null;
    }
    _notify();

    final completer = Completer<bool>();
    final previous = _queue;

    Future<void> runNext() async {
      try {
        await previous;
      } catch (_) {}
      if (_disposed) {
        if (_inFlightCount > 0) _inFlightCount -= 1;
        if (!completer.isCompleted) {
          completer.complete(false);
        }
        return;
      }
      _errorMessage = null;
      _notify();
      var succeeded = false;
      try {
        await action();
        succeeded = !_disposed;
      } catch (error) {
        if (!_disposed) {
          _errorMessage = _formatError(error);
        }
      } finally {
        if (_inFlightCount > 0) _inFlightCount -= 1;
        _notify();
        if (!completer.isCompleted) {
          completer.complete(succeeded);
        }
      }
    }

    final task = runNext();
    _queue = task;
    return completer.future;
  }

  static bool _sameNodes(List<RoomNode> a, List<RoomNode> b) {
    if (identical(a, b)) return true;
    if (a.length != b.length) return false;
    for (var i = 0; i < a.length; i++) {
      final na = a[i];
      final nb = b[i];
      if (na.name != nb.name ||
          na.status != nb.status ||
          na.platform != nb.platform ||
          na.note != nb.note ||
          na.restricted != nb.restricted ||
          na.relay != nb.relay ||
          na.nat != nb.nat ||
          na.hostKey != nb.hostKey ||
          na.shell != nb.shell) {
        return false;
      }
    }
    return true;
  }

  static String _formatError(Object error) {
    if (error is AppFailure) {
      return error.cause != null
          ? '${error.message} (${error.cause})'
          : error.message;
    }
    if (error is ArgumentError && error.message != null) {
      return '${error.message}';
    }
    if (error is StateError) {
      return error.message;
    }
    return '$error';
  }
}

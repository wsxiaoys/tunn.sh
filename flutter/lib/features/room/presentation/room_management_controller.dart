import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/room/domain/room_management.dart';

/// Presentation controller for in-app room management: active node/device
/// invites, member lists, and room lifecycle actions.
class RoomManagementController extends ChangeNotifier {
  RoomManagementController({
    RoomManagementService? service,
    String roomId = 'calm-otter-42',
    DateTime Function()? clock,
  }) : _service =
           service ?? MockRoomManagementService(roomId: roomId, clock: clock),
       _clock = clock ?? DateTime.now {
    final mock = _service;
    if (mock is MockRoomManagementService) {
      _nodes = mock.nodesSnapshot;
      _devices = mock.devicesSnapshot;
      _activeInvite = mock.activeInviteSnapshot;
      _roomClosed = mock.isClosed;
    }
  }

  final RoomManagementService _service;
  final DateTime Function() _clock;

  List<RoomNode> _nodes = const <RoomNode>[];
  List<RoomDevice> _devices = const <RoomDevice>[];
  ActiveInvite? _activeInvite;
  bool _busy = false;
  String? _errorMessage;
  bool _roomClosed = false;

  String get roomId => _service.roomId;
  DateTime Function() get clock => _clock;
  List<RoomNode> get nodes => _nodes;
  List<RoomDevice> get devices => _devices;
  ActiveInvite? get activeInvite => _activeInvite;
  bool get busy => _busy;
  String? get errorMessage => _errorMessage;
  bool get roomClosed => _roomClosed;

  /// At least one device must remain authorized in the room.
  bool get canRevokeDevice => _devices.length > 1;

  void clearError() {
    if (_errorMessage == null) return;
    _errorMessage = null;
    notifyListeners();
  }

  Future<void> refresh() async {
    await _run(() async {
      _nodes = await _service.listNodes();
      _devices = await _service.listDevices();
    });
  }

  Future<ActiveInvite?> startInvite(InviteKind kind) async {
    ActiveInvite? started;
    await _run(() async {
      started = await _service.startInvite(kind);
      _activeInvite = started;
    });
    return started;
  }

  Future<ActiveInvite?> simulateIncomingClaim({
    String? suggestedName,
    String? fingerprint,
  }) async {
    ActiveInvite? updated;
    await _run(() async {
      updated = await _service.simulateIncomingClaim(
        suggestedName: suggestedName,
        fingerprint: fingerprint,
      );
      _activeInvite = updated;
    });
    return updated;
  }

  Future<bool> approveInvite({required String name}) async {
    return _run(() async {
      await _service.approveInvite(name: name);
      _activeInvite = null;
      _nodes = await _service.listNodes();
      _devices = await _service.listDevices();
    });
  }

  Future<void> denyInvite() async {
    await _run(() async {
      await _service.denyInvite();
      _activeInvite = _activeInvite?.copyWith(clearPendingClaim: true);
    });
  }

  Future<void> cancelInvite() async {
    await _run(() async {
      await _service.cancelInvite();
      _activeInvite = null;
    });
  }

  Future<bool> addSshKey({
    required String publicKey,
    required String name,
  }) async {
    return _run(() async {
      await _service.addSshKey(publicKey: publicKey, name: name);
      _devices = await _service.listDevices();
    });
  }

  Future<bool> renameNode({
    required String oldName,
    required String newName,
  }) async {
    return _run(() async {
      await _service.renameNode(oldName: oldName, newName: newName);
      _nodes = await _service.listNodes();
    });
  }

  Future<bool> editNodeNote({
    required String name,
    required String note,
  }) async {
    return _run(() async {
      await _service.editNodeNote(name: name, note: note);
      _nodes = await _service.listNodes();
    });
  }

  Future<bool> revokeNode(String name) async {
    return _run(() async {
      await _service.revokeNode(name);
      _nodes = await _service.listNodes();
    });
  }

  Future<bool> renameDevice({
    required String oldName,
    required String newName,
  }) async {
    return _run(() async {
      await _service.renameDevice(oldName: oldName, newName: newName);
      _devices = await _service.listDevices();
    });
  }

  Future<bool> revokeDevice(String name) async {
    return _run(() async {
      await _service.revokeDevice(name);
      _devices = await _service.listDevices();
    });
  }

  Future<bool> closeRoom({String? confirmRoomId}) async {
    return _run(() async {
      await _service.closeRoom(confirmRoomId ?? roomId);
      _roomClosed = true;
      _activeInvite = null;
      _nodes = await _service.listNodes();
      _devices = await _service.listDevices();
    });
  }

  Future<bool> _run(Future<void> Function() action) async {
    _busy = true;
    _errorMessage = null;
    notifyListeners();
    try {
      await action();
      return true;
    } catch (error) {
      _errorMessage = _formatError(error);
      return false;
    } finally {
      _busy = false;
      notifyListeners();
    }
  }

  static String _formatError(Object error) {
    if (error is ArgumentError && error.message != null) {
      return '${error.message}';
    }
    if (error is StateError) {
      return error.message;
    }
    return '$error';
  }
}

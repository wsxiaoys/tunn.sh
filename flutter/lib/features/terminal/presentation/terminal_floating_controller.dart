import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';

/// Holds the ephemeral edge-docked floating windows for open terminal sessions.
///
/// Items are strictly scoped by `nodeId` (most recent first, capped at
/// [maxItemsPerNode]), while the dock edge and vertical anchor fraction are
/// shared across the terminal pane so the bubble stays where the user put it.
class TerminalFloatingController extends ChangeNotifier {
  static const int maxItemsPerNode = 5;

  final Map<String, List<TerminalFloatingItem>> _itemsByNode = {};
  TerminalFloatingDockEdge _edge = TerminalFloatingDockEdge.right;
  double _verticalFraction = 0.38;
  bool _tucked = true;

  TerminalFloatingDockEdge get edge => _edge;
  double get verticalFraction => _verticalFraction;
  bool get tucked => _tucked;

  List<TerminalFloatingItem> itemsForNode(String nodeId) {
    final items = _itemsByNode[nodeId];
    if (items == null || items.isEmpty) {
      return const [];
    }
    return List<TerminalFloatingItem>.unmodifiable(items);
  }

  bool hasItemsForNode(String nodeId) {
    final items = _itemsByNode[nodeId];
    return items != null && items.isNotEmpty;
  }

  /// Upserts [item] at the front (most recent) of its node's floating list,
  /// deduplicating by [TerminalFloatingItem.id] and evicting the oldest tail
  /// entries if the count exceeds [maxItemsPerNode]. Always collapses the dock
  /// into its slim edge-tucked handle so floating windows start out of the way.
  void floatItem(TerminalFloatingItem item) {
    final list = _itemsByNode.putIfAbsent(
      item.nodeId,
      () => <TerminalFloatingItem>[],
    );
    list.removeWhere((existing) => existing.id == item.id);
    list.insert(0, item);
    if (list.length > maxItemsPerNode) {
      list.removeRange(maxItemsPerNode, list.length);
    }
    _tucked = true;
    notifyListeners();
  }

  /// Removes and returns the floated item matching [itemId] for [nodeId], or
  /// null if none exists.
  TerminalFloatingItem? takeItem(String nodeId, String itemId) {
    final list = _itemsByNode[nodeId];
    if (list == null) {
      return null;
    }
    final index = list.indexWhere((item) => item.id == itemId);
    if (index == -1) {
      return null;
    }
    final removed = list.removeAt(index);
    if (list.isEmpty) {
      _itemsByNode.remove(nodeId);
    }
    notifyListeners();
    return removed;
  }

  /// Dismisses a single floated item for [nodeId].
  void removeItem(String nodeId, String itemId) {
    final list = _itemsByNode[nodeId];
    if (list == null) {
      return;
    }
    final before = list.length;
    list.removeWhere((item) => item.id == itemId);
    if (list.length == before) {
      return;
    }
    if (list.isEmpty) {
      _itemsByNode.remove(nodeId);
    }
    notifyListeners();
  }

  /// Clears all floated items for [nodeId].
  void clearNode(String nodeId) {
    final removed = _itemsByNode.remove(nodeId);
    if (removed == null || removed.isEmpty) {
      return;
    }
    notifyListeners();
  }

  /// Updates the shared dock edge and clamped `[0.0, 1.0]` vertical fraction.
  void setDockPosition({
    required TerminalFloatingDockEdge edge,
    required double verticalFraction,
  }) {
    final clamped = verticalFraction.clamp(0.0, 1.0).toDouble();
    if (_edge == edge && _verticalFraction == clamped) {
      return;
    }
    _edge = edge;
    _verticalFraction = clamped;
    notifyListeners();
  }

  /// Toggles between the expanded PiP mini-preview card (`false`) and the slim
  /// edge-tucked handle (`true`).
  void setTucked(bool value) {
    if (_tucked == value) {
      return;
    }
    _tucked = value;
    notifyListeners();
  }
}

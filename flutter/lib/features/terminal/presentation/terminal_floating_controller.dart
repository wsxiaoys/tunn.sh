import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/features/terminal/domain/terminal_floating_item.dart';

/// Holds the ephemeral edge-docked floating windows for open terminal sessions.
///
/// Items are strictly scoped by `nodeId` (most recent first, capped at
/// [maxItemsPerNode]), while the dock edge and vertical anchor fraction are
/// shared across the terminal pane so the bubble stays where the user put it.
class TerminalFloatingController extends ChangeNotifier {
  TerminalFloatingController({
    void Function(TerminalFloatingItem evicted)? onItemEvicted,
  }) : _onItemEvicted = onItemEvicted;

  static const int maxItemsPerNode = 5;

  final void Function(TerminalFloatingItem evicted)? _onItemEvicted;
  final List<void Function(TerminalFloatingItem evicted)> _evictionListeners =
      <void Function(TerminalFloatingItem evicted)>[];

  final Map<String, List<TerminalFloatingItem>> _itemsByNode = {};
  TerminalFloatingDockEdge _edge = TerminalFloatingDockEdge.right;
  double _verticalFraction = 0.38;
  bool _tucked = true;

  /// Registers [listener] to be notified whenever a floated item is dismissed,
  /// evicted past [maxItemsPerNode], replaced with a different `browserTabId`,
  /// or cleared on node close.
  void addEvictionListener(
    void Function(TerminalFloatingItem evicted) listener,
  ) {
    if (!_evictionListeners.contains(listener)) {
      _evictionListeners.add(listener);
    }
  }

  /// Unregisters a previously registered eviction [listener].
  void removeEvictionListener(
    void Function(TerminalFloatingItem evicted) listener,
  ) {
    _evictionListeners.remove(listener);
  }

  void _notifyEvicted(TerminalFloatingItem item) {
    _cleanupEvictedVideoFile(item);
    _onItemEvicted?.call(item);
    for (final listener in List<void Function(TerminalFloatingItem)>.of(
      _evictionListeners,
    )) {
      listener(item);
    }
  }

  void _cleanupEvictedVideoFile(TerminalFloatingItem item) {
    final videoPath = item.cachedVideoPath;
    if (videoPath == null || videoPath.isEmpty) {
      return;
    }
    try {
      final file = File(videoPath);
      if (file.existsSync()) {
        file.deleteSync();
      }
    } catch (_) {
      // Best-effort temp cleanup.
    }
  }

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

  /// Returns all non-empty `browserTabId`s across all nodes for floated
  /// external browser items (`TerminalFloatingItemKind.browser`).
  Set<String> floatedBrowserTabIds() {
    final ids = <String>{};
    for (final items in _itemsByNode.values) {
      for (final item in items) {
        final tabId = item.browserTabId;
        if (item.isBrowser && tabId != null && tabId.isNotEmpty) {
          ids.add(tabId);
        }
      }
    }
    return ids;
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
    final evicted = <TerminalFloatingItem>[];
    for (var i = list.length - 1; i >= 0; i--) {
      final existing = list[i];
      if (existing.id == item.id) {
        list.removeAt(i);
        final browserTabChanged =
            existing.browserTabId != null &&
            existing.browserTabId != item.browserTabId;
        final videoPathChanged =
            existing.cachedVideoPath != null &&
            existing.cachedVideoPath != item.cachedVideoPath;
        if (browserTabChanged || videoPathChanged) {
          evicted.add(existing);
        }
      }
    }
    list.insert(0, item);
    if (list.length > maxItemsPerNode) {
      evicted.addAll(list.sublist(maxItemsPerNode));
      list.removeRange(maxItemsPerNode, list.length);
    }
    _tucked = true;
    notifyListeners();
    for (final dropped in evicted) {
      _notifyEvicted(dropped);
    }
  }

  /// Updates an existing floated item for [nodeId] matching [itemId] in-place
  /// without changing dock order or modifying [tucked]. Returns `true` when
  /// [itemId] was found and updated, or `false` if no matching item exists.
  bool updateItemInPlace(
    String nodeId,
    String itemId,
    TerminalFloatingItem updated, {
    bool notifyEviction = true,
  }) {
    final list = _itemsByNode[nodeId];
    if (list == null) {
      return false;
    }
    final index = list.indexWhere((item) => item.id == itemId);
    if (index == -1) {
      return false;
    }
    final existing = list[index];
    final evicted = <TerminalFloatingItem>[];
    if (updated.id != itemId) {
      for (var i = list.length - 1; i >= 0; i--) {
        if (i != index && list[i].id == updated.id) {
          evicted.add(list.removeAt(i));
        }
      }
      final nextIndex = list.indexWhere((item) => item.id == itemId);
      list[nextIndex] = updated;
    } else {
      list[index] = updated;
    }
    final browserTabChanged =
        existing.browserTabId != null &&
        existing.browserTabId != updated.browserTabId;
    final videoPathChanged =
        existing.cachedVideoPath != null &&
        existing.cachedVideoPath != updated.cachedVideoPath;
    if (browserTabChanged || videoPathChanged) {
      evicted.add(existing);
    }
    notifyListeners();
    if (notifyEviction) {
      for (final dropped in evicted) {
        _notifyEvicted(dropped);
      }
    }
    return true;
  }

  /// Returns the floated item matching [itemId] for [nodeId] without removing
  /// it, or null if none exists.
  TerminalFloatingItem? findItem(String nodeId, String itemId) {
    final list = _itemsByNode[nodeId];
    if (list == null) {
      return null;
    }
    for (final item in list) {
      if (item.id == itemId) {
        return item;
      }
    }
    return null;
  }

  /// Dismisses a single floated item for [nodeId]. Set [notifyEviction] to
  /// `false` when renaming an item in-place that keeps ownership of the same
  /// underlying resource (e.g. `browserTabId`).
  void removeItem(
    String nodeId,
    String itemId, {
    bool notifyEviction = true,
  }) {
    final list = _itemsByNode[nodeId];
    if (list == null) {
      return;
    }
    final removed = <TerminalFloatingItem>[];
    for (var i = list.length - 1; i >= 0; i--) {
      if (list[i].id == itemId) {
        removed.add(list.removeAt(i));
      }
    }
    if (removed.isEmpty) {
      return;
    }
    if (list.isEmpty) {
      _itemsByNode.remove(nodeId);
    }
    notifyListeners();
    if (notifyEviction) {
      for (final item in removed) {
        _notifyEvicted(item);
      }
    }
  }

  /// Clears all floated items for [nodeId].
  void clearNode(String nodeId) {
    final removed = _itemsByNode.remove(nodeId);
    if (removed == null || removed.isEmpty) {
      return;
    }
    notifyListeners();
    for (final item in removed) {
      _notifyEvicted(item);
    }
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

  @override
  void dispose() {
    for (final items in _itemsByNode.values) {
      for (final item in items) {
        _cleanupEvictedVideoFile(item);
      }
    }
    _itemsByNode.clear();
    _evictionListeners.clear();
    super.dispose();
  }
}

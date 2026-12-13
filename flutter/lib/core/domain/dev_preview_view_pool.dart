import 'dart:collection';

/// Default global cap on the number of hidden (parked) native Dev Preview
/// WebViews kept alive across all nodes and sessions.
const int devPreviewViewPoolCap = 15;

/// Callback invoked when the pool evicts or explicitly releases a single
/// parked native Dev Preview view identified by [tabId].
typedef DevPreviewReleaseView = Future<void> Function(String tabId);

/// Callback invoked when the pool flushes every parked native Dev Preview view
/// (e.g. room disconnect / close-all).
typedef DevPreviewReleaseAllViews = Future<void> Function();

/// Pure-Dart LRU eviction policy for the in-terminal Dev Preview keep-alive
/// view pool.
///
/// The native platform owns the parked WebView instances keyed by `tabId`,
/// while this class owns the global cap ([devPreviewViewPoolCap]) and exact
/// LRU order:
/// - Visible previews are never eviction candidates.
/// - Hidden previews enter the LRU order at the newest end; when the hidden
///   count exceeds [cap], the oldest hidden preview is released via
///   [releaseView] without touching any Dart tab or floating-window state.
/// - Dead-view notifications from the native side are tracked until consumed
///   on the next reopen via [takeViewDead].
class DevPreviewViewPool {
  DevPreviewViewPool({
    required this._releaseView,
    this._releaseAllViews,
    int cap = devPreviewViewPoolCap,
  }) : assert(cap > 0, 'cap must be positive'),
       _cap = cap;

  final DevPreviewReleaseView _releaseView;
  final DevPreviewReleaseAllViews? _releaseAllViews;
  final int _cap;

  final Set<String> _visible = <String>{};
  final LinkedHashSet<String> _hidden = LinkedHashSet<String>();
  final Set<String> _dead = <String>{};

  int get cap => _cap;

  /// How many HIDDEN preview views are parked right now.
  int get hiddenCount => _hidden.length;

  /// Hidden tab ids, oldest first (test/debug seam).
  List<String> get hiddenTabIds => List<String>.unmodifiable(_hidden);

  bool isVisible(String tabId) => _visible.contains(tabId);

  bool isHidden(String tabId) => _hidden.contains(tabId);

  bool isDead(String tabId) => _dead.contains(tabId);

  /// The preview for [tabId] is on screen: it leaves the LRU order and is never
  /// a release candidate.
  void markVisible(String tabId) {
    _hidden.remove(tabId);
    _visible.add(tabId);
  }

  /// The preview for [tabId] stopped being on screen (route closed / minimize /
  /// node switch / Room round-trip): it enters the LRU order at the newest end,
  /// and if that pushes the hidden population past [cap] the OLDEST hidden
  /// preview is released via the injected callback (and only that callback).
  /// Returns after the release completes.
  Future<void> markHidden(String tabId) async {
    _visible.remove(tabId);
    _hidden.remove(tabId);
    _hidden.add(tabId);

    final evicted = <String>[];
    while (_hidden.length > _cap) {
      final oldest = _hidden.first;
      _hidden.remove(oldest);
      _dead.remove(oldest);
      evicted.add(oldest);
    }
    for (final id in evicted) {
      await _releaseView(id);
    }
  }

  /// Explicit destroy (tab close): removes [tabId] from both sets and calls the
  /// release callback. A no-op when [tabId] is unknown.
  Future<void> release(String tabId) async {
    final wasVisible = _visible.remove(tabId);
    final wasHidden = _hidden.remove(tabId);
    final wasDead = _dead.remove(tabId);
    if (!wasVisible && !wasHidden && !wasDead) {
      return;
    }
    await _releaseView(tabId);
  }

  /// Destroys every parked view (close-all / session teardown).
  Future<void> releaseAll() async {
    final tracked = <String>{..._hidden, ..._visible};
    _visible.clear();
    _hidden.clear();
    _dead.clear();
    final releaseAllCallback = _releaseAllViews;
    if (releaseAllCallback != null) {
      await releaseAllCallback();
      return;
    }
    for (final id in tracked) {
      await _releaseView(id);
    }
  }

  /// The native side reported [tabId]'s parked view dead.
  void markViewDead(String tabId) {
    _dead.add(tabId);
  }

  /// Reads and CLEARS the dead flag for [tabId] (the reopen path consumes it).
  bool takeViewDead(String tabId) => _dead.remove(tabId);
}

import 'package:conduit/features/terminal/domain/node_status.dart';

/// One tab of the multiplexer the active shell is attached to (a tmux window,
/// a herdr or zellij tab). Tabs only: panes inside a tab are not modelled.
class TerminalTab {
  const TerminalTab({
    required this.id,
    required this.title,
    this.workspace = '',
    this.active = false,
  });

  /// The muxer-native, opaque id that `select` / `close` address.
  final String id;

  /// The tab's display title.
  final String title;

  /// The herdr workspace the tab belongs to; empty for tmux and zellij.
  final String workspace;

  /// Whether this is the focused tab.
  final bool active;

  /// Parses one entry of the node's `tabs` list, or null when it carries no
  /// usable id.
  static TerminalTab? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final id = json['id'];
    if (id is! String || id.isEmpty) {
      return null;
    }
    final title = json['title'];
    final workspace = json['workspace'];
    return TerminalTab(
      id: id,
      title: title is String ? title : '',
      workspace: workspace is String ? workspace : '',
      active: json['active'] == true,
    );
  }

  TerminalTab copyWith({bool? active}) => TerminalTab(
    id: id,
    title: title,
    workspace: workspace,
    active: active ?? this.active,
  );

  @override
  bool operator ==(Object other) =>
      other is TerminalTab &&
      other.id == id &&
      other.title == title &&
      other.workspace == workspace &&
      other.active == active;

  @override
  int get hashCode => Object.hash(id, title, workspace, active);

  @override
  String toString() =>
      'TerminalTab(id: $id, title: $title, workspace: $workspace, '
      'active: $active)';
}

/// One snapshot of the active terminal as the node reports it over
/// `tunn.ctrl:0` (`{"op":"state"}`): where the shell is, what the machine is
/// doing, and which multiplexer tabs exist.
class TermState {
  const TermState({
    this.cwd = '',
    this.stats,
    this.muxer = '',
    this.tabs = const [],
  });

  /// The active working directory; empty when unknown.
  final String cwd;

  /// The node's cpu/mem/disk sample, or null when the node sent none.
  final NodeStats? stats;

  /// The attached multiplexer (`tmux`, `herdr`, `zellij`), or empty for a
  /// plain shell.
  final String muxer;

  /// The tabs of the attached session, in the muxer's order.
  final List<TerminalTab> tabs;

  factory TermState.fromJson(Map<String, dynamic> json) {
    final cwd = json['cwd'];
    final stats = json['stats'];
    final muxer = json['muxer'];
    final tabs = json['tabs'];
    return TermState(
      cwd: cwd is String ? cwd : '',
      stats: stats is Map<String, dynamic> ? NodeStats.fromJson(stats) : null,
      muxer: muxer is String ? muxer : '',
      tabs: tabs is List
          ? List.unmodifiable(tabs.map(TerminalTab.fromJson).nonNulls)
          : const [],
    );
  }

  @override
  bool operator ==(Object other) {
    if (other is! TermState ||
        other.cwd != cwd ||
        other.stats != stats ||
        other.muxer != muxer ||
        other.tabs.length != tabs.length) {
      return false;
    }
    for (var i = 0; i < tabs.length; i++) {
      if (other.tabs[i] != tabs[i]) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(cwd, stats, muxer, Object.hashAll(tabs));

  @override
  String toString() =>
      'TermState(cwd: $cwd, stats: $stats, muxer: $muxer, tabs: $tabs)';
}

/// A tab mutation the node runs on the attached muxer.
enum TerminalTabAction { select, newTab, close }

extension TerminalTabActionWire on TerminalTabAction {
  /// The `action` value on the wire.
  String get wireName => switch (this) {
    TerminalTabAction.select => 'select',
    TerminalTabAction.newTab => 'new',
    TerminalTabAction.close => 'close',
  };
}

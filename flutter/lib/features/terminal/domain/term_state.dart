import 'package:conduit/features/terminal/domain/node_status.dart';

/// The coarse state an agent reports through OSC 7501.
enum AgentState {
  idle,
  working,
  blocked,
  done,
  error;

  /// The state named [value] on the wire, or null for anything else, so a
  /// state a future node adds never breaks this client.
  static AgentState? fromWire(Object? value) {
    for (final state in values) {
      if (state.name == value) {
        return state;
      }
    }
    return null;
  }
}

/// Why an [AgentState.blocked] agent is waiting on the user.
enum AgentBlockedKind {
  permission,
  question,
  auth;

  /// The kind named [value] on the wire, or null for anything else.
  static AgentBlockedKind? fromWire(Object? value) {
    for (final kind in values) {
      if (kind.name == value) {
        return kind;
      }
    }
    return null;
  }
}

/// An agent's self-reported status (OSC 7501): its [state], why it is blocked
/// ([kind], only kept while blocked) and a short status line ([msg]).
class AgentStatus {
  const AgentStatus({required this.state, this.kind, this.msg = ''});

  final AgentState state;

  /// Why the agent is blocked; null when not blocked or unspecified.
  final AgentBlockedKind? kind;

  /// A short status line; empty when the agent sent none.
  final String msg;

  bool get isBlocked => state == AgentState.blocked;

  /// Parses a `status` object, or null when it is absent, malformed or names
  /// a state this client does not know.
  static AgentStatus? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final state = AgentState.fromWire(json['state']);
    if (state == null) {
      return null;
    }
    final msg = json['msg'];
    return AgentStatus(
      state: state,
      kind: state == AgentState.blocked
          ? AgentBlockedKind.fromWire(json['kind'])
          : null,
      msg: msg is String ? msg.trim() : '',
    );
  }

  @override
  bool operator ==(Object other) =>
      other is AgentStatus &&
      other.state == state &&
      other.kind == kind &&
      other.msg == msg;

  @override
  int get hashCode => Object.hash(state, kind, msg);

  @override
  String toString() =>
      'AgentStatus(state: ${state.name}, kind: ${kind?.name}, msg: $msg)';
}

/// One attach unit of the multiplexer the active shell is attached to: a zellij
/// tab, or one herdr pane. A herdr unit is a pane (the node attaches one
/// terminal per unit, so a split tab is two units); zellij attaches a whole
/// session, so its unit is the tab.
class TerminalTab {
  const TerminalTab({
    required this.id,
    required this.title,
    this.workspace = '',
    this.workspaceLabel = '',
    this.active = false,
    this.status,
    this.harness = '',
  });

  /// The muxer-native, opaque id that `select` / `close` address.
  final String id;

  /// The tab's display title.
  final String title;

  /// The herdr workspace the tab belongs to; empty for zellij.
  final String workspace;

  /// The workspace's human label (herdr); empty when herdr reports none, or
  /// for zellij, which has no workspaces. Display falls back to the opaque
  /// [workspace] id.
  final String workspaceLabel;

  /// Whether this is the focused tab.
  final bool active;

  /// The tab's agent status (herdr / zellij, via OSC 7501); null when the tab
  /// reports none.
  final AgentStatus? status;

  /// The coding agent running in the tab (`claude`, `codex`, `opencode`,
  /// `pi`, `antigravity`), or empty when none is detected. A non-empty harness
  /// offers the Chat view.
  final String harness;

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
    final workspaceLabel = json['workspace_label'];
    final harness = json['harness'];
    return TerminalTab(
      id: id,
      title: title is String ? title : '',
      workspace: workspace is String ? workspace : '',
      workspaceLabel: workspaceLabel is String ? workspaceLabel : '',
      active: json['active'] == true,
      status: AgentStatus.fromJson(json['status']),
      harness: harness is String ? harness : '',
    );
  }

  TerminalTab copyWith({bool? active}) => TerminalTab(
    id: id,
    title: title,
    workspace: workspace,
    workspaceLabel: workspaceLabel,
    active: active ?? this.active,
    status: status,
    harness: harness,
  );

  @override
  bool operator ==(Object other) =>
      other is TerminalTab &&
      other.id == id &&
      other.title == title &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.active == active &&
      other.status == status &&
      other.harness == harness;

  @override
  int get hashCode => Object.hash(
    id,
    title,
    workspace,
    workspaceLabel,
    active,
    status,
    harness,
  );

  @override
  String toString() =>
      'TerminalTab(id: $id, title: $title, workspace: $workspace, '
      'workspaceLabel: $workspaceLabel, '
      'active: $active, status: $status, harness: $harness)';
}

/// One launchable coding agent advertised by the node on [TermState.harnesses]:
/// its canonical wire [id] (`claude`, `antigravity`, `codex`, `opencode`, `pi`)
/// and human display [label].
class TermHarness {
  const TermHarness({required this.id, required this.label});

  /// The canonical wire id accepted by `tab new`.
  final String id;

  /// The human display label for the picker.
  final String label;

  /// Parses one entry of the node's `harnesses` list, or null when it is
  /// malformed or carries no usable id.
  static TermHarness? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final id = json['id'];
    if (id is! String || id.isEmpty) {
      return null;
    }
    final label = json['label'];
    return TermHarness(
      id: id,
      label: label is String && label.isNotEmpty ? label : id,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is TermHarness && other.id == id && other.label == label;

  @override
  int get hashCode => Object.hash(id, label);

  @override
  String toString() => 'TermHarness(id: $id, label: $label)';
}

/// One snapshot of the active terminal as the node reports it over
/// `tunn.ctrl:0` (`{"op":"state"}`): where the shell is, what the machine is
/// doing, which multiplexer tabs exist, and which coding-agent harnesses are
/// installed on the node.
class TermState {
  const TermState({
    this.cwd = '',
    this.stats,
    this.muxer = '',
    this.tabs = const [],
    this.harnesses = const [],
  });

  /// The active working directory; empty when unknown.
  final String cwd;

  /// The node's cpu/mem/disk sample, or null when the node sent none.
  final NodeStats? stats;

  /// The attached multiplexer (`herdr`, `zellij`), or empty for a plain shell.
  final String muxer;

  /// The tabs of the attached session, in the muxer's order.
  final List<TerminalTab> tabs;

  /// The coding-agent harnesses installed on this node, in display order;
  /// empty on plain shells or older nodes that omit `harnesses`.
  final List<TermHarness> harnesses;

  factory TermState.fromJson(Map<String, dynamic> json) {
    final cwd = json['cwd'];
    final stats = json['stats'];
    final muxer = json['muxer'];
    final tabs = json['tabs'];
    final harnesses = json['harnesses'];
    return TermState(
      cwd: cwd is String ? cwd : '',
      stats: stats is Map<String, dynamic> ? NodeStats.fromJson(stats) : null,
      muxer: muxer is String ? muxer : '',
      tabs: tabs is List
          ? List.unmodifiable(tabs.map(TerminalTab.fromJson).nonNulls)
          : const [],
      harnesses: harnesses is List
          ? List.unmodifiable(harnesses.map(TermHarness.fromJson).nonNulls)
          : const [],
    );
  }

  @override
  bool operator ==(Object other) {
    if (other is! TermState ||
        other.cwd != cwd ||
        other.stats != stats ||
        other.muxer != muxer ||
        other.tabs.length != tabs.length ||
        other.harnesses.length != harnesses.length) {
      return false;
    }
    for (var i = 0; i < tabs.length; i++) {
      if (other.tabs[i] != tabs[i]) {
        return false;
      }
    }
    for (var i = 0; i < harnesses.length; i++) {
      if (other.harnesses[i] != harnesses[i]) {
        return false;
      }
    }
    return true;
  }

  @override
  int get hashCode => Object.hash(
    cwd,
    stats,
    muxer,
    Object.hashAll(tabs),
    Object.hashAll(harnesses),
  );

  @override
  String toString() =>
      'TermState(cwd: $cwd, stats: $stats, muxer: $muxer, tabs: $tabs, '
      'harnesses: $harnesses)';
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

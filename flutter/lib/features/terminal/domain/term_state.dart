import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/features/terminal/domain/node_status.dart';

/// One attach unit of the multiplexer the active shell is attached to: a zellij
/// tab, or one herdr pane. A herdr unit is a pane (the node attaches one
/// terminal per unit, so a split tab is two units); zellij attaches a whole
/// session, so its unit is the tab.
class TerminalTab {
  const TerminalTab({
    required this.id,
    required this.title,
    this.app = '',
    this.workspace = '',
    this.workspaceLabel = '',
    this.cwd = '',
    this.cwdLabel = '',
    this.active = false,
    this.status,
    this.chat = false,
  });

  /// The muxer-native, opaque id that `select` / `close` address.
  final String id;

  /// The tab's display title.
  final String title;

  /// Canonical coding-agent harness id (`claude`, `antigravity`, `codex`,
  /// `opencode`, `pi`), or empty for a plain shell / unknown program.
  final String app;

  /// The herdr workspace the tab belongs to; empty for zellij.
  final String workspace;

  /// The workspace's human label (herdr); empty when herdr reports none, or
  /// for zellij, which has no workspaces. Display falls back to the opaque
  /// [workspace] id.
  final String workspaceLabel;

  /// The tab's tilde-collapsed working directory path, or empty when unknown.
  final String cwd;

  /// Short directory label (e.g. basename of the tab's cwd), or empty.
  final String cwdLabel;

  /// Whether this is the focused tab.
  final bool active;

  /// The tab's agent status (herdr / zellij, via OSC 7501); null when the tab
  /// reports none.
  final AgentStatus? status;

  /// Whether this tab is currently running a coding agent supported by a live
  /// local `tunn-sh-chat` instance on the node.
  final bool chat;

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
    final app = json['app'];
    final workspace = json['workspace'];
    final workspaceLabel = json['workspace_label'];
    final cwd = json['cwd'];
    final cwdLabel = json['cwd_label'];
    return TerminalTab(
      id: id,
      title: title is String ? title : '',
      app: app is String ? app.trim() : '',
      workspace: workspace is String ? workspace : '',
      workspaceLabel: workspaceLabel is String ? workspaceLabel : '',
      cwd: cwd is String ? cwd.trim() : '',
      cwdLabel: cwdLabel is String ? cwdLabel.trim() : '',
      active: json['active'] == true,
      status: AgentStatus.fromJson(json['status']),
      chat: json['chat'] == true,
    );
  }

  TerminalTab copyWith({bool? active, AgentStatus? status, bool? chat}) =>
      TerminalTab(
        id: id,
        title: title,
        app: app,
        workspace: workspace,
        workspaceLabel: workspaceLabel,
        cwd: cwd,
        cwdLabel: cwdLabel,
        active: active ?? this.active,
        status: status ?? this.status,
        chat: chat ?? this.chat,
      );

  @override
  bool operator ==(Object other) =>
      other is TerminalTab &&
      other.id == id &&
      other.title == title &&
      other.app == app &&
      other.workspace == workspace &&
      other.workspaceLabel == workspaceLabel &&
      other.cwd == cwd &&
      other.cwdLabel == cwdLabel &&
      other.active == active &&
      other.status == status &&
      other.chat == chat;

  @override
  int get hashCode => Object.hash(
    id,
    title,
    app,
    workspace,
    workspaceLabel,
    cwd,
    cwdLabel,
    active,
    status,
    chat,
  );

  @override
  String toString() =>
      'TerminalTab(id: $id, title: $title, app: $app, workspace: $workspace, '
      'workspaceLabel: $workspaceLabel, cwd: $cwd, cwdLabel: $cwdLabel, '
      'active: $active, status: $status, chat: $chat)';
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

/// Immutable set of 6 core UI surface/text hex RGB colors (`bg`, `panel`,
/// `raised`, `line`, `fg`, `dim`) forwarded to embedded `tunn-sh-chat` via `#`
/// hash query parameters so the chat surface matches the active terminal
/// palette.
class TerminalChatPalette {
  const TerminalChatPalette({
    required this.bg,
    required this.panel,
    required this.raised,
    required this.line,
    required this.fg,
    required this.dim,
  });

  static final RegExp _hex6Pattern = RegExp(r'^[0-9a-fA-F]{6}$');

  final String bg;
  final String panel;
  final String raised;
  final String line;
  final String fg;
  final String dim;

  /// Validates [value] as a strict 6-hex RGB string (`^[0-9a-fA-F]{6}$`) and
  /// returns its lowercase form, or `null` when invalid.
  static String? normalizeHex(String value) =>
      _hex6Pattern.hasMatch(value) ? value.toLowerCase() : null;

  /// Returns validated lowercase 6-hex query parameters in canonical order
  /// (`bg`, `panel`, `raised`, `line`, `fg`, `dim`), omitting any invalid
  /// field.
  Map<String, String> toQueryParameters() {
    final params = <String, String>{};
    void addIfValid(String key, String value) {
      final normalized = normalizeHex(value);
      if (normalized != null) {
        params[key] = normalized;
      }
    }

    addIfValid('bg', bg);
    addIfValid('panel', panel);
    addIfValid('raised', raised);
    addIfValid('line', line);
    addIfValid('fg', fg);
    addIfValid('dim', dim);
    return params;
  }

  @override
  bool operator ==(Object other) =>
      other is TerminalChatPalette &&
      other.bg == bg &&
      other.panel == panel &&
      other.raised == raised &&
      other.line == line &&
      other.fg == fg &&
      other.dim == dim;

  @override
  int get hashCode => Object.hash(bg, panel, raised, line, fg, dim);

  @override
  String toString() =>
      'TerminalChatPalette(bg: $bg, panel: $panel, raised: $raised, '
      'line: $line, fg: $fg, dim: $dim)';
}

/// One snapshot of the active terminal as the node reports it over
/// node daemon HTTP control endpoints: where the shell is, what the machine is
/// doing, which multiplexer tabs exist, and which coding-agent harnesses are
/// installed on the node.
class TermState {
  const TermState({
    this.cwd = '',
    this.stats,
    this.muxer = '',
    this.tabs = const [],
    this.harnesses = const [],
    this.cols,
    this.rows,
    this.chatPort = 0,
  });

  static final RegExp _singleLabelHostPattern = RegExp(
    r'^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$',
  );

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

  /// The remote terminal's current column count, or null when omitted/unknown.
  final int? cols;

  /// The remote terminal's current row count, or null when omitted/unknown.
  final int? rows;

  /// Local listening port of a verified live `tunn-sh-chat` server on the node
  /// (1..65535), or `0` when unavailable.
  final int chatPort;

  static int? _positiveInt(Object? v) => v is int && v > 0 ? v : null;

  static int _validPort(Object? v) => v is int && v >= 1 && v <= 65535 ? v : 0;

  factory TermState.fromJson(Map<String, Object?> json) {
    final cwd = json['cwd'];
    final stats = json['stats'];
    final muxer = json['muxer'];
    final tabs = json['tabs'];
    final harnesses = json['harnesses'];
    return TermState(
      cwd: cwd is String ? cwd : '',
      stats: stats is Map
          ? NodeStats.fromJson(stats.cast<String, Object?>())
          : null,
      muxer: muxer is String ? muxer : '',
      tabs: tabs is List
          ? List.unmodifiable(tabs.map(TerminalTab.fromJson).nonNulls)
          : const [],
      harnesses: harnesses is List
          ? List.unmodifiable(harnesses.map(TermHarness.fromJson).nonNulls)
          : const [],
      cols: _positiveInt(json['cols']),
      rows: _positiveInt(json['rows']),
      chatPort: _validPort(json['chat_port']),
    );
  }

  /// Resolves the `tunn-sh-chat` URL for [tab] on [nodeName], or `null` when
  /// chat is unavailable on this node/tab or [nodeName] is not a valid
  /// single-label DNS hostname.
  ///
  /// When [embed] is true and [palette] is provided, any valid 6-hex RGB
  /// fields on [palette] are appended as lowercase query parameters inside the
  /// `#` fragment (`&bg=...&panel=...&raised=...&line=...&fg=...&dim=...`).
  /// When [embed] is true and [tabCount] is non-null and non-negative,
  /// `&tabs=<tabCount>` is appended inside the `#` fragment.
  String? resolveChatUrl({
    required String nodeName,
    required TerminalTab tab,
    required bool dark,
    bool embed = true,
    TerminalChatPalette? palette,
    int? tabCount,
  }) {
    if (chatPort <= 0 || chatPort > 65535 || !tab.chat || tab.id.isEmpty) {
      return null;
    }
    final normalizedNode = nodeName.trim().toLowerCase();
    if (!_singleLabelHostPattern.hasMatch(normalizedNode)) {
      return null;
    }
    final encodedTabId = Uri.encodeComponent(tab.id);
    final theme = dark ? 'dark' : 'light';
    if (embed) {
      final buffer = StringBuffer(
        'http://$normalizedNode.tunn:$chatPort/?embed=1#/pane/$encodedTabId?theme=$theme',
      );
      if (palette != null) {
        for (final entry in palette.toQueryParameters().entries) {
          buffer
            ..write('&')
            ..write(entry.key)
            ..write('=')
            ..write(entry.value);
        }
      }
      if (tabCount != null && tabCount >= 0) {
        buffer
          ..write('&tabs=')
          ..write(tabCount);
      }
      return buffer.toString();
    }
    return 'http://$normalizedNode.tunn:$chatPort/pane/$encodedTabId?theme=$theme';
  }

  TermState copyWith({
    String? cwd,
    NodeStats? stats,
    String? muxer,
    List<TerminalTab>? tabs,
    List<TermHarness>? harnesses,
    int? cols,
    int? rows,
    int? chatPort,
  }) => TermState(
    cwd: cwd ?? this.cwd,
    stats: stats ?? this.stats,
    muxer: muxer ?? this.muxer,
    tabs: tabs ?? this.tabs,
    harnesses: harnesses ?? this.harnesses,
    cols: cols ?? this.cols,
    rows: rows ?? this.rows,
    chatPort: chatPort ?? this.chatPort,
  );

  @override
  bool operator ==(Object other) {
    if (other is! TermState ||
        other.cwd != cwd ||
        other.stats != stats ||
        other.muxer != muxer ||
        other.cols != cols ||
        other.rows != rows ||
        other.chatPort != chatPort ||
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
    cols,
    rows,
    chatPort,
    Object.hashAll(tabs),
    Object.hashAll(harnesses),
  );

  @override
  String toString() =>
      'TermState(cwd: $cwd, stats: $stats, muxer: $muxer, cols: $cols, '
      'rows: $rows, chatPort: $chatPort, tabs: $tabs, harnesses: $harnesses)';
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

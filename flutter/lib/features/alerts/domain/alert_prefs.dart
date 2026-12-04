import 'package:flutter/foundation.dart';

/// When a transition into `done` should trigger an alert.
enum DoneAlertMode {
  off,
  long,
  always;

  String get wireName => name;

  String get label => switch (this) {
    DoneAlertMode.off => 'Off',
    DoneAlertMode.long => 'Long',
    DoneAlertMode.always => 'Always',
  };

  static DoneAlertMode fromWire(Object? value) {
    for (final mode in values) {
      if (mode.wireName == value) {
        return mode;
      }
    }
    return DoneAlertMode.long;
  }
}

/// Alert preferences shared verbatim between connected-state alerts and offline
/// push:
///
/// ```json
/// {"input": true, "done": "off"|"long"|"always", "permission": true, "error": true, "muted": ["<tab id>"]}
/// ```
class AlertPrefs {
  const AlertPrefs({
    this.input = true,
    this.done = DoneAlertMode.long,
    this.permission = true,
    this.error = true,
    this.muted = const [],
  });

  final bool input;
  final DoneAlertMode done;
  final bool permission;
  final bool error;
  final List<String> muted;

  AlertPrefs copyWith({
    bool? input,
    DoneAlertMode? done,
    bool? permission,
    bool? error,
    List<String>? muted,
  }) {
    return AlertPrefs(
      input: input ?? this.input,
      done: done ?? this.done,
      permission: permission ?? this.permission,
      error: error ?? this.error,
      muted: muted == null ? this.muted : List<String>.unmodifiable(muted),
    );
  }

  Map<String, Object?> toJson() => {
    'input': input,
    'done': done.wireName,
    'permission': permission,
    'error': error,
    'muted': muted,
  };

  factory AlertPrefs.fromJson(Map<String, Object?> json) {
    final rawMuted = json['muted'];
    final muted = rawMuted is List
        ? List<String>.unmodifiable(
            rawMuted.whereType<String>().where((id) => id.isNotEmpty),
          )
        : const <String>[];
    return AlertPrefs(
      input: json['input'] is bool ? json['input']! as bool : true,
      done: DoneAlertMode.fromWire(json['done']),
      permission: json['permission'] is bool
          ? json['permission']! as bool
          : true,
      error: json['error'] is bool ? json['error']! as bool : true,
      muted: muted,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is AlertPrefs &&
      other.input == input &&
      other.done == done &&
      other.permission == permission &&
      other.error == error &&
      listEquals(other.muted, muted);

  @override
  int get hashCode =>
      Object.hash(input, done, permission, error, Object.hashAll(muted));

  @override
  String toString() =>
      'AlertPrefs(input: $input, done: ${done.wireName}, '
      'permission: $permission, error: $error, muted: $muted)';
}

/// The alert event kind carried inside a sealed offline push payload.
enum AlertKind {
  input,
  permission,
  done,
  ended,
  error;

  static AlertKind? fromWire(Object? value) {
    for (final kind in values) {
      if (kind.name == value) {
        return kind;
      }
    }
    return null;
  }
}

/// The plaintext JSON inside an offline push sealed box:
///
/// ```json
/// {"room":…,"node":…,"tab":…,"kind":"input|permission|done|ended|error","title":…,"body":…,"ts":…}
/// ```
class PushAlertPayload {
  const PushAlertPayload({
    required this.room,
    required this.node,
    required this.tab,
    required this.kind,
    required this.title,
    required this.body,
    required this.ts,
  });

  final String room;
  final String node;
  final String tab;
  final AlertKind kind;
  final String title;
  final String body;
  final int ts;

  static PushAlertPayload? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final kind = AlertKind.fromWire(json['kind']);
    final node = json['node'];
    if (kind == null || node is! String || node.isEmpty) {
      return null;
    }
    final room = json['room'];
    final tab = json['tab'];
    final title = json['title'];
    final body = json['body'];
    final ts = json['ts'];
    return PushAlertPayload(
      room: room is String ? room : '',
      node: node,
      tab: tab is String ? tab : '',
      kind: kind,
      title: title is String ? title : '',
      body: body is String ? body : '',
      ts: ts is int ? ts : 0,
    );
  }

  Map<String, Object?> toJson() => {
    'room': room,
    'node': node,
    'tab': tab,
    'kind': kind.name,
    'title': title,
    'body': body,
    'ts': ts,
  };

  @override
  bool operator ==(Object other) =>
      other is PushAlertPayload &&
      other.room == room &&
      other.node == node &&
      other.tab == tab &&
      other.kind == kind &&
      other.title == title &&
      other.body == body &&
      other.ts == ts;

  @override
  int get hashCode => Object.hash(room, node, tab, kind, title, body, ts);
}

/// Shared alert suppression and prefs policy used by both connected-state
/// alerts and received offline pushes so foregrounded sessions never
/// double-alert.
class AlertPolicy {
  const AlertPolicy._();

  /// Returns true when [payload] should surface as a user-visible alert.
  ///
  /// While [isForeground] is true, offline pushes are always suppressed so the
  /// connected-state alert path cannot double-alert. Muted tabs and disabled
  /// kinds are likewise suppressed.
  static bool shouldAlert({
    required AlertPrefs prefs,
    required PushAlertPayload payload,
    required bool isForeground,
    String? activeNode,
    String? activeTab,
  }) {
    if (isForeground) {
      return false;
    }
    if (payload.tab.isNotEmpty && prefs.muted.contains(payload.tab)) {
      return false;
    }
    if (activeNode == payload.node &&
        activeTab != null &&
        activeTab == payload.tab) {
      return false;
    }
    return switch (payload.kind) {
      AlertKind.input => prefs.input,
      AlertKind.permission => prefs.permission,
      AlertKind.error => prefs.error,
      AlertKind.done || AlertKind.ended => prefs.done != DoneAlertMode.off,
    };
  }
}

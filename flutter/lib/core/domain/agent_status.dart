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
/// ([kind], only kept while blocked), a short status line ([msg]), whether
/// [msg] is carried over from the previous turn ([prevMsg]), an optional
/// 0..100 [progress] percentage, and the RFC3339 transition time ([since]).
class AgentStatus {
  const AgentStatus({
    required this.state,
    this.kind,
    this.msg = '',
    bool prevMsg = false,
    this.progress,
    this.since = '',
  }) : prevMsg = msg != '' && prevMsg;

  final AgentState state;

  /// Why the agent is blocked; null when not blocked or unspecified.
  final AgentBlockedKind? kind;

  /// A short status line; empty when the agent sent none.
  final String msg;

  /// True when [msg] is carried over from the previous non-empty status while
  /// the agent is currently working. Always false when [msg] is empty.
  final bool prevMsg;

  /// Optional completion percentage in `0..100`; null when omitted or invalid.
  final int? progress;

  /// RFC3339 timestamp of the last state transition, or empty.
  final String since;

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
    final rawMsg = json['msg'];
    final trimmedMsg = rawMsg is String ? rawMsg.trim() : '';
    final prevMsg = trimmedMsg.isNotEmpty && json['prev_msg'] == true;
    final rawProgress = json['progress'];
    final progress =
        rawProgress is int && rawProgress >= 0 && rawProgress <= 100
        ? rawProgress
        : null;
    final rawSince = json['since'];
    final since = rawSince is String ? rawSince.trim() : '';
    return AgentStatus(
      state: state,
      kind: state == AgentState.blocked
          ? AgentBlockedKind.fromWire(json['kind'])
          : null,
      msg: trimmedMsg,
      prevMsg: prevMsg,
      progress: progress,
      since: since,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is AgentStatus &&
      other.state == state &&
      other.kind == kind &&
      other.msg == msg &&
      other.prevMsg == prevMsg &&
      other.progress == progress &&
      other.since == since;

  @override
  int get hashCode => Object.hash(state, kind, msg, prevMsg, progress, since);

  @override
  String toString() =>
      'AgentStatus(state: ${state.name}, kind: ${kind?.name}, msg: $msg, '
      'prevMsg: $prevMsg, progress: $progress, since: $since)';
}

import 'package:conduit/features/terminal/domain/term_state.dart';
import 'package:flutter/foundation.dart';

/// Who wrote a [ConversationMessage]. Only the two prose roles are modelled:
/// tool calls, system and developer turns never reach the client.
enum ConversationRole {
  user,
  assistant;

  /// The role named [value] on the wire, or null for anything else.
  static ConversationRole? fromWire(Object? value) {
    for (final role in values) {
      if (role.name == value) {
        return role;
      }
    }
    return null;
  }
}

/// One cleaned prose message of a coding agent's transcript, as the node
/// reports it over `tunn.ctrl:0` (`{"op":"conversation","action":"fetch"}`).
@immutable
class ConversationMessage {
  const ConversationMessage({
    required this.id,
    required this.role,
    required this.text,
    this.thinking = '',
    this.tools = const [],
    this.ts = 0,
  });

  /// The node's stable message id; an incremental poll merges by it.
  final String id;

  final ConversationRole role;

  /// The cleaned message body.
  final String text;

  /// The assistant's reasoning, shown collapsed; empty when there is none.
  final String thinking;

  /// The names of the tool calls that led to this step, one per call in call
  /// order (`Read`, `Read`, `Bash`). Only names reach the client: arguments
  /// and results stay on the node.
  final List<String> tools;

  /// Unix seconds, or 0 when the transcript carries no timestamp.
  final int ts;

  bool get isUser => role == ConversationRole.user;

  /// [tools] grouped by name in first-seen order with a count each:
  /// `Read ×2 · Bash ×1`. Empty when the step made no tool call.
  String get toolSummary {
    final counts = <String, int>{};
    for (final name in tools) {
      counts[name] = (counts[name] ?? 0) + 1;
    }
    return counts.entries.map((e) => '${e.key} ×${e.value}').join(' · ');
  }

  /// Parses one `messages[]` entry, or null when it has no id or an unknown
  /// role.
  static ConversationMessage? fromJson(Object? json) {
    if (json is! Map) {
      return null;
    }
    final id = json['id'];
    final role = ConversationRole.fromWire(json['role']);
    if (id is! String || id.isEmpty || role == null) {
      return null;
    }
    final text = json['text'];
    final thinking = json['thinking'];
    final tools = json['tools'];
    final ts = json['ts'];
    return ConversationMessage(
      id: id,
      role: role,
      text: text is String ? text : '',
      thinking: thinking is String ? thinking.trim() : '',
      tools: tools is List
          ? List.unmodifiable(
              tools
                  .whereType<String>()
                  .map((t) => t.trim())
                  .where((t) => t.isNotEmpty),
            )
          : const [],
      ts: ts is num ? ts.toInt() : 0,
    );
  }

  @override
  bool operator ==(Object other) =>
      other is ConversationMessage &&
      other.id == id &&
      other.role == role &&
      other.text == text &&
      other.thinking == thinking &&
      listEquals(other.tools, tools) &&
      other.ts == ts;

  @override
  int get hashCode =>
      Object.hash(id, role, text, thinking, Object.hashAll(tools), ts);

  @override
  String toString() =>
      'ConversationMessage(id: $id, role: ${role.name}, text: $text, '
      'thinking: $thinking, tools: $tools, ts: $ts)';
}

/// One `conversation` fetch reply: the agent bound to a tab, its model and
/// status, and the messages since the request's cursor.
@immutable
class ConversationSnapshot {
  const ConversationSnapshot({
    required this.available,
    this.tabId = '',
    this.harness = '',
    this.sessionId = '',
    this.model = '',
    this.status,
    this.cursor = '',
    this.reset = false,
    this.messages = const [],
  });

  /// The reply for a tab with no unambiguously bound agent session (or a
  /// muxer the agent layer excludes): the client falls back to the terminal.
  static const unavailable = ConversationSnapshot(available: false);

  /// Whether the node bound the tab to an agent transcript.
  final bool available;

  final String tabId;

  /// `claude`, `codex`, `opencode` or `pi`.
  final String harness;

  /// The transcript's session id; echoed back so the node can detect a
  /// `/clear` or `/resume` and answer with [reset].
  final String sessionId;

  /// The latest model the transcript names; empty when unknown.
  final String model;

  /// The agent's status (OSC 7501), or null when none is reported.
  final AgentStatus? status;

  /// The opaque cursor to send with the next poll.
  final String cursor;

  /// True when [messages] replaces the list (first fetch, session switch,
  /// truncation); false when it is an increment to merge by id.
  final bool reset;

  final List<ConversationMessage> messages;

  factory ConversationSnapshot.fromJson(Map<String, dynamic> json) {
    if (json['available'] != true) {
      return unavailable;
    }
    String str(String key) {
      final value = json[key];
      return value is String ? value : '';
    }

    final messages = json['messages'];
    return ConversationSnapshot(
      available: true,
      tabId: str('tab_id'),
      harness: str('harness'),
      sessionId: str('session_id'),
      model: str('model'),
      status: AgentStatus.fromJson(json['status']),
      cursor: str('cursor'),
      reset: json['reset'] == true,
      messages: messages is List
          ? List.unmodifiable(
              messages.map(ConversationMessage.fromJson).nonNulls,
            )
          : const [],
    );
  }

  /// Folds this reply into the [current] list: a [reset] replaces it, an
  /// increment updates messages in place by id and appends new ones.
  List<ConversationMessage> mergeInto(List<ConversationMessage> current) {
    if (reset) {
      return messages;
    }
    if (messages.isEmpty) {
      return current;
    }
    final merged = List<ConversationMessage>.of(current);
    final index = <String, int>{
      for (var i = 0; i < merged.length; i++) merged[i].id: i,
    };
    for (final message in messages) {
      final at = index[message.id];
      if (at != null) {
        merged[at] = message;
      } else {
        index[message.id] = merged.length;
        merged.add(message);
      }
    }
    return List.unmodifiable(merged);
  }

  @override
  bool operator ==(Object other) =>
      other is ConversationSnapshot &&
      other.available == available &&
      other.tabId == tabId &&
      other.harness == harness &&
      other.sessionId == sessionId &&
      other.model == model &&
      other.status == status &&
      other.cursor == cursor &&
      other.reset == reset &&
      listEquals(other.messages, messages);

  @override
  int get hashCode => Object.hash(
    available,
    tabId,
    harness,
    sessionId,
    model,
    status,
    cursor,
    reset,
    Object.hashAll(messages),
  );

  @override
  String toString() =>
      'ConversationSnapshot(available: $available, tabId: $tabId, '
      'harness: $harness, sessionId: $sessionId, model: $model, '
      'status: $status, cursor: $cursor, reset: $reset, messages: $messages)';
}

/// The node's answer to a `conversation` `send`.
@immutable
class ConversationSendResult {
  const ConversationSendResult.ok() : ok = true, error = '';

  const ConversationSendResult.refused(this.error) : ok = false;

  final bool ok;

  /// The node's short reason when refused; empty on success.
  final String error;

  /// Parses `{"ok":true}` / `{"ok":false,"error":"..."}`; a bare
  /// `{"error":...}` (an older node, an unknown op) is a refusal too.
  factory ConversationSendResult.fromJson(Map<String, dynamic>? json) {
    if (json == null) {
      return const ConversationSendResult.refused('The node did not answer.');
    }
    if (json['ok'] == true) {
      return const ConversationSendResult.ok();
    }
    final error = json['error'];
    return ConversationSendResult.refused(
      error is String && error.trim().isNotEmpty
          ? error.trim()
          : 'The node refused the prompt.',
    );
  }

  @override
  bool operator ==(Object other) =>
      other is ConversationSendResult && other.ok == ok && other.error == error;

  @override
  int get hashCode => Object.hash(ok, error);

  @override
  String toString() => ok
      ? 'ConversationSendResult.ok()'
      : 'ConversationSendResult.refused($error)';
}

typedef TerminalEventSink = void Function(TerminalEvent event);

class TerminalEvent {
  const TerminalEvent({
    required this.timestamp,
    required this.kind,
    required this.fields,
  });

  final DateTime timestamp;
  final String kind;
  final Map<String, Object?> fields;

  Map<String, Object?> toJson() => {
    'ts': timestamp.toUtc().toIso8601String(),
    'kind': kind,
    'fields': fields,
  };
}

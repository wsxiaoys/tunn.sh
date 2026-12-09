/// A listening web service detected on a room node (matching the future Go
/// `ctrl` `op: "ports"` response entries).
class BrowserDetectedPort {
  const BrowserDetectedPort({
    required this.port,
    required this.name,
    this.known = false,
  });

  factory BrowserDetectedPort.fromJson(Map<String, Object?> json) {
    final rawPort = json['port'];
    final port = switch (rawPort) {
      final int value => value,
      final num value when value.isFinite => value.toInt(),
      _ => 0,
    };
    final rawName = json['name'];
    final name = rawName is String ? rawName.trim() : '';
    final known = json['known'] == true;
    return BrowserDetectedPort(port: port, name: name, known: known);
  }

  final int port;
  final String name;
  final bool known;

  @override
  bool operator ==(Object other) =>
      identical(this, other) ||
      other is BrowserDetectedPort &&
          other.port == port &&
          other.name == name &&
          other.known == known;

  @override
  int get hashCode => Object.hash(port, name, known);

  @override
  String toString() =>
      'BrowserDetectedPort(port: $port, name: $name, known: $known)';
}

// TODO: UI preview mock pending Go `ctrl` `op: "ports"` backend wiring.
const List<BrowserDetectedPort> mockBrowserDetectedPorts =
    <BrowserDetectedPort>[
      BrowserDetectedPort(port: 3773, name: 't3code', known: true),
      BrowserDetectedPort(port: 5173, name: 'vite', known: true),
      BrowserDetectedPort(port: 8888, name: 'jupyter', known: true),
      BrowserDetectedPort(port: 4000, name: 'node'),
    ];

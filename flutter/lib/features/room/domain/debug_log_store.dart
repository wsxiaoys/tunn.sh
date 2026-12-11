import 'package:flutter/foundation.dart';

/// Formats a byte count for compact debug-log labels (`42 KB`, `1.0 MB`).
String formatDebugLogSize(int bytes) {
  if (bytes < 1024) {
    return '$bytes B';
  }
  const kib = 1024;
  const mib = 1024 * 1024;
  if (bytes < mib) {
    final kb = bytes / kib;
    return kb < 10 ? '${kb.toStringAsFixed(1)} KB' : '${kb.round()} KB';
  }
  return '${(bytes / mib).toStringAsFixed(1)} MB';
}

/// One rotated debug log file captured by the embedded tunnel engine.
@immutable
class DebugLogFile {
  const DebugLogFile({
    required this.name,
    required this.updatedAt,
    required this.sizeBytes,
    required this.lines,
  });

  /// File name on disk, e.g. `debug.log`, `debug.1.log`, `debug.2.log`.
  final String name;

  /// Last modification timestamp.
  final DateTime updatedAt;

  /// Size of this log file in bytes.
  final int sizeBytes;

  /// Individual log lines in chronological order.
  final List<String> lines;

  /// Full file content joined by newlines.
  String get content => lines.join('\n');

  /// Tail snippet suitable for compact previews (e.g. in the feedback sheet).
  String tailPreview({int maxLines = 16}) {
    if (lines.length <= maxLines) {
      return content;
    }
    return lines.sublist(lines.length - maxLines).join('\n');
  }
}

/// In-memory mock store for rotated tunnel debug logs (UI mock PR).
///
/// Holds the user-facing opt-in toggle and rotated log files (`debug.log`,
/// `debug.1.log`, `debug.2.log`) so [RoomInfoPage], [DebugLogPage], and
/// [FeedbackSheet] share one consistent state.
class DebugLogStore extends ChangeNotifier {
  DebugLogStore({
    bool enabled = false,
    List<DebugLogFile> files = const <DebugLogFile>[],
  }) : _enabled = enabled,
       _files = List<DebugLogFile>.of(files);

  /// Creates a store pre-populated with three realistic rotated `tunn.sh` log
  /// files (newest first) using neutral hostnames and RFC 5737 / RFC 1918 IPs.
  factory DebugLogStore.mock({bool enabled = false, DateTime? now}) {
    final anchor = now ?? DateTime.now();
    return DebugLogStore(
      enabled: enabled,
      files: <DebugLogFile>[
        DebugLogFile(
          name: 'debug.log',
          updatedAt: anchor.subtract(const Duration(minutes: 1)),
          sizeBytes: 42 * 1024,
          lines: _sampleCurrentLogLines,
        ),
        DebugLogFile(
          name: 'debug.1.log',
          updatedAt: anchor.subtract(const Duration(hours: 2, minutes: 14)),
          sizeBytes: 512 * 1024,
          lines: _sampleRotatedLog1Lines,
        ),
        DebugLogFile(
          name: 'debug.2.log',
          updatedAt: anchor.subtract(const Duration(days: 1, hours: 3)),
          sizeBytes: 512 * 1024,
          lines: _sampleRotatedLog2Lines,
        ),
      ],
    );
  }

  bool _enabled;
  final List<DebugLogFile> _files;

  /// Whether debug logging is currently enabled.
  bool get enabled => _enabled;

  /// Rotated log files, newest first (`debug.log`, `debug.1.log`, ...).
  List<DebugLogFile> get files => List<DebugLogFile>.unmodifiable(_files);

  /// Combined size across all retained rotated files.
  int get totalSizeBytes =>
      _files.fold<int>(0, (sum, file) => sum + file.sizeBytes);

  /// Active log file to attach to feedback reports when logging is enabled.
  DebugLogFile? get latestFile =>
      _enabled && _files.isNotEmpty ? _files.first : null;

  void setEnabled(bool value) {
    if (_enabled == value) return;
    _enabled = value;
    notifyListeners();
  }

  void clear() {
    if (_files.isEmpty) return;
    _files.clear();
    notifyListeners();
  }
}

const List<String> _sampleCurrentLogLines = <String>[
  '14:21:03.104 INF dial: start target=workstation-a relay=relay-01.tunn.sh:443',
  '14:21:03.118 INF relay: pooled session warm rtt=18ms region=sjc',
  '14:21:03.132 DBG punch: local candidates=[192.168.1.20:54321, 203.0.113.44:54321]',
  '14:21:03.164 DBG punch: remote candidates target=workstation-a [192.168.1.48:51820, 198.51.100.12:51820]',
  '14:21:03.171 INF race: direct-lan probe sent -> 192.168.1.48:51820',
  '14:21:03.176 INF race: direct-wan probe sent -> 198.51.100.12:51820',
  '14:21:03.405 WRN race: direct-lan timeout after 234ms (subnet unreachable)',
  '14:21:03.471 INF peer-relay: trying helper=build-01 (198.51.100.24:51820) budget=300ms',
  '14:21:03.504 INF relay: fallback window 400ms reached; opening relay stream to workstation-a',
  '14:21:03.529 INF ssh: attached session target=workstation-a via=relay rtt=41ms',
  '14:21:03.712 INF peer-relay: handshake complete via=build-01 rtt=14ms',
  '14:21:03.719 INF upgrade: promoting target=workstation-a relay -> peer-relay (build-01) delta=-27ms',
  '14:21:03.742 INF upgrade: seamless handoff complete; drained 0 buffered frames',
  '14:21:04.108 DBG punch: late direct-wan reply from 198.51.100.12:51820 rtt=9ms',
  '14:21:04.115 INF upgrade: promoting target=workstation-a peer-relay -> direct-wan (198.51.100.12:51820)',
  '14:21:04.129 INF upgrade: active route=direct-wan rtt=9ms',
  '14:21:19.200 DBG keepalive: target=workstation-a route=direct-wan rtt=8.7ms loss=0/5',
  '14:21:34.201 DBG keepalive: target=workstation-a route=direct-wan rtt=9.1ms loss=0/5',
];

const List<String> _sampleRotatedLog1Lines = <String>[
  '12:04:11.012 INF app: foreground resume; resetting pooled relay sockets',
  '12:04:11.089 INF relay: connected relay-01.tunn.sh:443 tls=1.3 rtt=19ms',
  '12:04:11.142 INF dial: start target=build-01 relay=relay-01.tunn.sh:443',
  '12:04:11.158 INF race: direct-lan probe sent -> 192.168.1.33:51820',
  '12:04:11.161 INF race: direct-lan ack from 192.168.1.33:51820 rtt=0.8ms',
  '12:04:11.174 INF ssh: attached session target=build-01 via=direct-lan rtt=0.8ms',
  '12:04:18.420 DBG mux: control channel tunn.ctrl:0 synced 3 tabs',
  '12:06:02.911 WRN keepalive: target=build-01 direct-lan missed 2 probes (wifi roam)',
  '12:06:03.112 INF relay: temporary fallback target=build-01 rtt=38ms',
  '12:06:03.418 INF peer-relay: probing helper=workstation-a (198.51.100.12:51820)',
  '12:06:03.501 INF upgrade: promoting target=build-01 relay -> peer-relay (workstation-a)',
  '12:06:58.004 INF log: rotating debug.log (512 KB) -> debug.1.log',
];

const List<String> _sampleRotatedLog2Lines = <String>[
  '09:11:02.044 INF netcheck: start stun=relay-01.tunn.sh:3478',
  '09:11:02.118 INF netcheck: mapped=203.0.113.44:54321 nat=cone relay_rtt=18ms region=sjc',
  '09:11:02.121 WRN netcheck: secondary STUN probe timed out after 1500ms',
  '09:11:40.310 INF dial: start target=workstation-a relay=relay-01.tunn.sh:443',
  '09:11:40.588 ERR punch: direct-wan refused by remote symmetric NAT (198.51.100.12)',
  '09:11:40.710 INF relay: connected target=workstation-a via=relay rtt=44ms',
  '09:11:40.992 INF peer-relay: connected via=build-01 rtt=16ms',
  '09:11:41.003 INF upgrade: promoting target=workstation-a relay -> peer-relay (build-01)',
  '09:15:12.880 INF log: rotating debug.log (512 KB) -> debug.1.log',
];

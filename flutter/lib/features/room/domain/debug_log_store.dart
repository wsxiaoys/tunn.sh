import 'dart:async';
import 'dart:convert';
import 'dart:io';

import 'package:flutter/foundation.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';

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
}

/// Extracts only the log lines written between a [before] snapshot and an
/// [after] snapshot of rotated debug log files (`debug.log`, `debug.1.log`,
/// `debug.2.log`, ordered newest first as in [DebugLogStore.files]).
///
/// Returns the newly written lines joined with `'\n'` in chronological order,
/// or `null` when no new lines were written.
String? sliceRecordedDebugLog(
  List<DebugLogFile> before,
  List<DebugLogFile> after,
) {
  final primaryBefore = before
      .where((file) => DebugLogStore._logFileNames.contains(file.name))
      .toList(growable: false);
  final primaryAfter = after
      .where((file) => DebugLogStore._logFileNames.contains(file.name))
      .toList(growable: false);
  if (primaryAfter.isEmpty) return null;

  final beforeActive = _fileNamed(primaryBefore, 'debug.log');
  final collected = <String>[];

  if (beforeActive != null && beforeActive.lines.isNotEmpty) {
    var matchIndex = -1;
    for (var i = 0; i < primaryAfter.length; i++) {
      if (_hasLinePrefix(primaryAfter[i].lines, beforeActive.lines)) {
        matchIndex = i;
        break;
      }
    }
    if (matchIndex != -1) {
      collected.addAll(
        primaryAfter[matchIndex].lines.sublist(beforeActive.lines.length),
      );
      for (var i = matchIndex - 1; i >= 0; i--) {
        collected.addAll(primaryAfter[i].lines);
      }
    } else {
      for (var i = primaryAfter.length - 1; i >= 0; i--) {
        collected.addAll(primaryAfter[i].lines);
      }
    }
  } else {
    DebugLogFile? beforeRotated;
    for (final file in primaryBefore) {
      if (file.name != 'debug.log' && file.lines.isNotEmpty) {
        beforeRotated = file;
        break;
      }
    }
    if (beforeRotated != null) {
      var matchIndex = -1;
      for (var i = 0; i < primaryAfter.length; i++) {
        if (_linesEqual(primaryAfter[i].lines, beforeRotated.lines)) {
          matchIndex = i;
          break;
        }
      }
      if (matchIndex != -1) {
        for (var i = matchIndex - 1; i >= 0; i--) {
          collected.addAll(primaryAfter[i].lines);
        }
      } else {
        for (var i = primaryAfter.length - 1; i >= 0; i--) {
          collected.addAll(primaryAfter[i].lines);
        }
      }
    } else {
      for (var i = primaryAfter.length - 1; i >= 0; i--) {
        collected.addAll(primaryAfter[i].lines);
      }
    }
  }

  if (collected.isEmpty) return null;
  return collected.join('\n');
}

DebugLogFile? _fileNamed(List<DebugLogFile> files, String name) {
  for (final file in files) {
    if (file.name == name) return file;
  }
  return null;
}

bool _hasLinePrefix(List<String> lines, List<String> prefix) {
  if (lines.length < prefix.length) return false;
  for (var i = 0; i < prefix.length; i++) {
    if (lines[i] != prefix[i]) return false;
  }
  return true;
}

bool _linesEqual(List<String> a, List<String> b) {
  if (a.length != b.length) return false;
  for (var i = 0; i < a.length; i++) {
    if (a[i] != b[i]) return false;
  }
  return true;
}

/// Store for rotated tunnel debug logs (`debug.log`, `debug.1.log`,
/// `debug.2.log`) shared by [RoomInfoPage], [DebugLogPage], and
/// [FeedbackSheet].
///
/// Use [DebugLogStore.persistent] in production to persist the opt-in toggle
/// in [KvStore], drive the embedded `libtunn` logger, and read rotated files
/// from disk. Use [DebugLogStore.mock] or the default constructor in widget
/// tests.
class DebugLogStore extends ChangeNotifier {
  DebugLogStore({
    bool enabled = false,
    List<DebugLogFile> files = const <DebugLogFile>[],
  }) : _enabled = enabled,
       _files = List<DebugLogFile>.of(files),
       _kvStore = null,
       _logDir = null,
       _extraLogDir = null,
       _configureNative = null,
       _clearNative = null,
       _configureExtraNative = null,
       _clearExtraNative = null;

  /// Creates a disk- and [KvStore]-backed store for production use.
  DebugLogStore.persistent({
    required KvStore kvStore,
    String? logDir,
    String? extraLogDir,
    bool Function(String dir, bool enabled)? configureNative,
    bool Function()? clearNative,
    Future<String?> Function(bool enabled)? configureExtraNative,
    Future<void> Function()? clearExtraNative,
  }) : _enabled = false,
       _files = <DebugLogFile>[],
       _kvStore = kvStore,
       _logDir = (logDir != null && logDir.isNotEmpty)
           ? logDir
           : defaultLogDir(),
       _extraLogDir = (extraLogDir != null && extraLogDir.isNotEmpty)
           ? extraLogDir
           : null,
       _configureNative = configureNative,
       _clearNative = clearNative,
       _configureExtraNative = configureExtraNative,
       _clearExtraNative = clearExtraNative;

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

  /// Persistence key in [KvStore] for the opt-in debug logging toggle.
  static const String enabledPreferenceKey = 'debug_log_enabled';

  /// Rotated file names scanned in newest-first order.
  static const List<String> _logFileNames = <String>[
    'debug.log',
    'debug.1.log',
    'debug.2.log',
  ];

  /// Rotated tunnel extension file names mapped from disk name to viewer name.
  static const List<(String, String)> _extraLogFileNames = <(String, String)>[
    ('debug.log', 'tun.log'),
    ('debug.1.log', 'tun.1.log'),
    ('debug.2.log', 'tun.2.log'),
    ('ext.log', 'tun-ext.log'),
    ('ext.1.log', 'tun-ext.1.log'),
  ];

  /// Default directory for rotated debug logs, matching [FileKvStore]'s base
  /// directory convention.
  static String defaultLogDir() {
    final home = Platform.environment['HOME'];
    if (home != null && home.isNotEmpty) {
      return '$home/Library/Application Support/tunn.sh/logs';
    }
    return '${Directory.systemTemp.path}/tunn.sh/logs';
  }

  final KvStore? _kvStore;
  final String? _logDir;
  String? _extraLogDir;
  final bool Function(String dir, bool enabled)? _configureNative;
  final bool Function()? _clearNative;
  final Future<String?> Function(bool enabled)? _configureExtraNative;
  final Future<void> Function()? _clearExtraNative;

  bool _enabled;
  bool _userToggled = false;
  bool _disposed = false;
  int _generation = 0;
  final List<DebugLogFile> _files;

  /// Whether debug logging is currently enabled.
  bool get enabled => _enabled;

  /// Rotated log files, newest first (`debug.log`, `debug.1.log`, ...).
  List<DebugLogFile> get files => List<DebugLogFile>.unmodifiable(_files);

  /// Combined size across all retained rotated files.
  int get totalSizeBytes =>
      _files.fold<int>(0, (sum, file) => sum + file.sizeBytes);

  /// Active non-empty log file to attach to feedback reports when logging is
  /// enabled.
  DebugLogFile? get latestFile =>
      _enabled && _files.isNotEmpty && _files.first.lines.isNotEmpty
      ? _files.first
      : null;

  /// Loads the persisted enabled state from [KvStore], configures native
  /// logging, and scans rotated log files from disk. No-op for in-memory
  /// stores.
  Future<void> load() async {
    final kv = _kvStore;
    final dir = _logDir;
    if (kv == null || dir == null) return;
    final raw = await kv.read(enabledPreferenceKey);
    if (_disposed) return;
    if (!_userToggled) {
      _enabled = raw == 'true';
    }
    _configureNative?.call(dir, _enabled);
    final configureExtra = _configureExtraNative;
    if (configureExtra != null) {
      final extraPath = await configureExtra(_enabled);
      if (_disposed) return;
      final trimmed = extraPath?.trim();
      if (trimmed != null && trimmed.isNotEmpty) {
        _extraLogDir = trimmed;
      }
    }
    await refresh();
  }

  /// Rescans rotated log files (`debug.log`, `debug.1.log`, `debug.2.log`, and
  /// `tun.log`, `tun.1.log`, `tun.2.log` when a tunnel extension log directory
  /// is configured) from disk in newest-first order. No-op for in-memory/mock
  /// stores.
  Future<void> refresh() async {
    final dir = _logDir;
    if (dir == null) return;
    final gen = _generation;
    final loaded = <DebugLogFile>[];
    for (final name in _logFileNames) {
      final entry = await _readLogFile(dir, name, displayName: name);
      if (entry != null) {
        loaded.add(entry);
      }
    }
    final extraDir = _extraLogDir;
    if (extraDir != null && extraDir.isNotEmpty) {
      for (final (diskName, displayName) in _extraLogFileNames) {
        final entry = await _readLogFile(
          extraDir,
          diskName,
          displayName: displayName,
        );
        if (entry != null) {
          loaded.add(entry);
        }
      }
    }
    if (_disposed || gen != _generation) return;
    _files
      ..clear()
      ..addAll(loaded);
    _notify();
  }

  Future<DebugLogFile?> _readLogFile(
    String dir,
    String diskName, {
    required String displayName,
  }) async {
    final file = File('$dir${Platform.pathSeparator}$diskName');
    try {
      if (!await file.exists()) return null;
      final stat = await file.stat();
      final bytes = await file.readAsBytes();
      final decoded = utf8.decode(bytes, allowMalformed: true);
      final lines = decoded
          .split(RegExp(r'\r?\n'))
          .where((line) => line.isNotEmpty)
          .toList(growable: false);
      return DebugLogFile(
        name: displayName,
        updatedAt: stat.modified,
        sizeBytes: stat.size,
        lines: lines,
      );
    } on FileSystemException {
      // Ignore files rotated or deleted concurrently during scan.
      return null;
    }
  }

  Future<void> _configureExtraAndRefresh(bool value) async {
    final configureExtra = _configureExtraNative;
    if (configureExtra != null) {
      final extraPath = await configureExtra(value);
      if (_disposed) return;
      final trimmed = extraPath?.trim();
      if (trimmed != null && trimmed.isNotEmpty) {
        _extraLogDir = trimmed;
      }
    }
    await refresh();
  }

  void setEnabled(bool value) {
    _userToggled = true;
    if (_enabled == value) return;
    _enabled = value;
    _notify();
    final kv = _kvStore;
    if (kv != null) {
      unawaited(kv.write(enabledPreferenceKey, value ? 'true' : 'false'));
    }
    final dir = _logDir;
    if (dir != null) {
      _configureNative?.call(dir, value);
      if (_configureExtraNative != null) {
        unawaited(_configureExtraAndRefresh(value));
      } else {
        unawaited(refresh());
      }
    }
  }

  void clear() {
    _generation++;
    final dir = _logDir;
    if (dir != null) {
      final clearedNative = _clearNative?.call() ?? false;
      if (!clearedNative) {
        _deleteLogFilesInDir(dir);
      }
      final clearExtra = _clearExtraNative;
      final extraDir = _extraLogDir;
      if (clearExtra != null) {
        unawaited(_clearExtraLog(clearExtra, extraDir));
      } else if (extraDir != null && extraDir.isNotEmpty) {
        _deleteLogFilesInDir(
          extraDir,
          _extraLogFileNames.map((entry) => entry.$1),
        );
      }
      _files.clear();
      _notify();
      return;
    }
    if (_files.isEmpty) return;
    _files.clear();
    _notify();
  }

  Future<void> _clearExtraLog(
    Future<void> Function() clearExtra,
    String? extraDir,
  ) async {
    try {
      await clearExtra();
    } catch (_) {
      // Fallback: remove files directly if the native bridge failed.
      if (extraDir != null && extraDir.isNotEmpty) {
        _deleteLogFilesInDir(
          extraDir,
          _extraLogFileNames.map((entry) => entry.$1),
        );
      }
    }
  }

  void _deleteLogFilesInDir(
    String dir, [
    Iterable<String> fileNames = _logFileNames,
  ]) {
    for (final name in fileNames) {
      final file = File('$dir${Platform.pathSeparator}$name');
      try {
        if (file.existsSync()) {
          file.deleteSync();
        }
      } on FileSystemException {
        // Ignore missing or concurrently removed files.
      }
    }
  }

  void _notify() {
    if (!_disposed) {
      notifyListeners();
    }
  }

  @override
  void dispose() {
    _disposed = true;
    super.dispose();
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

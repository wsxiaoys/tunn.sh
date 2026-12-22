import 'dart:convert';
import 'dart:io';

/// A minimal key/value store for non-secret app state.
///
/// Only the Ed25519 identity key belongs in the Keychain: on ad-hoc-signed
/// macOS dev builds each Keychain item triggers its own password prompt, so
/// everything else lives here instead.
abstract interface class KvStore {
  Future<String?> read(String key);

  Future<void> write(String key, String value);

  Future<void> delete(String key);
}

/// A [KvStore] backed by a single JSON object on disk.
///
/// Callers should provide a persistent platform directory via [FileKvStore.inDirectory]
/// (for example from `path_provider`'s `getApplicationSupportDirectory()`) or an
/// explicit [path], so platforms without `HOME` (such as Android) do not fall
/// back to [Directory.systemTemp].
///
/// The file is loaded lazily once and cached in memory. Writes create the
/// parent directory, go through a `.tmp` file that is then renamed into place,
/// and are serialized so parallel writes cannot interleave. A missing or
/// corrupted file loads as an empty map.
class FileKvStore implements KvStore {
  FileKvStore({String? path}) : _path = path ?? _defaultPath();

  /// Creates a [FileKvStore] stored under `<directory>/tunn.sh/prefs.json`.
  FileKvStore.inDirectory(Directory directory)
    : _path = '${directory.path}/tunn.sh/prefs.json';

  final String _path;
  Future<Map<String, String>>? _loadFuture;
  Future<void> _writeQueue = Future<void>.value();

  /// The absolute file path where preferences are stored.
  String get path => _path;

  static String _defaultPath() {
    final home = Platform.environment['HOME'];
    if (home != null && home.isNotEmpty) {
      return '$home/Library/Application Support/tunn.sh/prefs.json';
    }
    return '${Directory.systemTemp.path}/tunn.sh/prefs.json';
  }

  @override
  Future<String?> read(String key) async => (await _load())[key];

  @override
  Future<void> write(String key, String value) {
    return _enqueue(() async {
      final data = await _load();
      data[key] = value;
      await _persist(data);
    });
  }

  @override
  Future<void> delete(String key) {
    return _enqueue(() async {
      final data = await _load();
      if (data.remove(key) != null) {
        await _persist(data);
      }
    });
  }

  Future<Map<String, String>> _load() => _loadFuture ??= _readFromDisk();

  Future<Map<String, String>> _readFromDisk() async {
    try {
      final file = File(_path);
      if (!await file.exists()) {
        return <String, String>{};
      }
      final decoded = jsonDecode(await file.readAsString());
      if (decoded is! Map) {
        return <String, String>{};
      }
      return <String, String>{
        for (final entry in decoded.entries)
          if (entry.key is String && entry.value is String)
            entry.key as String: entry.value as String,
      };
    } catch (_) {
      return <String, String>{};
    }
  }

  Future<void> _persist(Map<String, String> data) async {
    final file = File(_path);
    await file.parent.create(recursive: true);
    final temp = File('$_path.tmp');
    await temp.writeAsString(jsonEncode(data), flush: true);
    await temp.rename(_path);
  }

  /// Chains [action] after any in-flight write so writes never interleave, and
  /// keeps the queue usable even if this action fails.
  Future<void> _enqueue(Future<void> Function() action) {
    final result = _writeQueue.then((_) => action());
    _writeQueue = result.then<void>(
      (_) {},
      onError: (Object _, StackTrace _) {},
    );
    return result;
  }
}

/// An in-memory [KvStore] for tests.
class MemoryKvStore implements KvStore {
  final Map<String, String> _store = <String, String>{};

  @override
  Future<String?> read(String key) async => _store[key];

  @override
  Future<void> write(String key, String value) async {
    _store[key] = value;
  }

  @override
  Future<void> delete(String key) async {
    _store.remove(key);
  }
}

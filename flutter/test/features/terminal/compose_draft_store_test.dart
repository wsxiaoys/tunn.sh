import 'dart:async';
import 'dart:convert';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/storage/local_kv_store.dart';
import 'package:tunn_app/features/terminal/data/kv_compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_repository.dart';
import 'package:tunn_app/features/terminal/domain/compose_draft_store.dart';

class _GatedDraftRepository implements ComposeDraftRepository {
  _GatedDraftRepository({
    Map<String, String> initial = const <String, String>{},
  }) : _stored = Map<String, String>.from(initial);

  final Map<String, String> _stored;
  Completer<Map<String, String>>? loadGate;
  int loadCalls = 0;
  int saveCalls = 0;
  int clearCalls = 0;
  final List<Map<String, String>> savedSnapshots = <Map<String, String>>[];

  Map<String, String> get stored => Map<String, String>.unmodifiable(_stored);

  @override
  Future<Map<String, String>> load() async {
    loadCalls += 1;
    final gate = loadGate;
    if (gate != null) {
      return gate.future;
    }
    return Map<String, String>.from(_stored);
  }

  @override
  Future<void> save(Map<String, String> drafts) async {
    saveCalls += 1;
    savedSnapshots.add(Map<String, String>.from(drafts));
    _stored
      ..clear()
      ..addAll(drafts);
  }

  @override
  Future<void> clear() async {
    clearCalls += 1;
    _stored.clear();
  }
}

void main() {
  group('KvComposeDraftRepository', () {
    test('round-trips ordered drafts and deletes key when empty', () async {
      final kv = MemoryKvStore();
      final repo = KvComposeDraftRepository(kv);

      expect(await repo.load(), isEmpty);

      await repo.save(<String, String>{
        'host-1:tab-a': 'first draft',
        'host-2:tab-b': 'second draft ',
      });

      final raw = await kv.read(KvComposeDraftRepository.storageKey);
      expect(raw, isNotNull);

      final loaded = await repo.load();
      expect(loaded.keys.toList(), <String>['host-1:tab-a', 'host-2:tab-b']);
      expect(loaded['host-1:tab-a'], 'first draft');
      expect(loaded['host-2:tab-b'], 'second draft ');

      await repo.save(const <String, String>{});
      expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
    });

    test(
      'tolerates missing, blank, corrupt JSON, non-Map JSON, and invalid entries',
      () async {
        final kv = MemoryKvStore();
        final repo = KvComposeDraftRepository(kv);

        await kv.write(KvComposeDraftRepository.storageKey, '   ');
        expect(await repo.load(), isEmpty);

        await kv.write(KvComposeDraftRepository.storageKey, '{not valid json');
        expect(await repo.load(), isEmpty);

        await kv.write(KvComposeDraftRepository.storageKey, '["array"]');
        expect(await repo.load(), isEmpty);

        await kv.write(
          KvComposeDraftRepository.storageKey,
          jsonEncode(<String, Object?>{
            '': 'empty key skipped',
            'host-1:blank': '   \t\n ',
            'host-1:num': 42,
            'host-1:null': null,
            'host-1:ok': 'kept draft',
          }),
        );

        final loaded = await repo.load();
        expect(loaded, <String, String>{'host-1:ok': 'kept draft'});

        await repo.clear();
        expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
      },
    );
  });

  group('ComposeDraftStore', () {
    test('enforces LRU cap and refreshes recency on rewrite', () {
      final store = ComposeDraftStore(maxEntries: 3);
      addTearDown(store.dispose);

      store.setDraft('host-1:t1', 'one');
      store.setDraft('host-1:t2', 'two');
      store.setDraft('host-1:t3', 'three');
      // Touch t1 so t2 becomes the oldest.
      store.setDraft('host-1:t1', 'one-updated');
      store.setDraft('host-1:t4', 'four');

      expect(store.drafts.keys.toList(), <String>[
        'host-1:t3',
        'host-1:t1',
        'host-1:t4',
      ]);
      expect(store.draftFor('host-1:t2'), isNull);
      expect(store.draftFor('host-1:t1'), 'one-updated');
    });

    test(
      'caps entry UTF-8 byte length without splitting multi-byte or surrogate pairs',
      () {
        // ASCII exact cap.
        expect(ComposeDraftStore.truncateUtf8('abcdef', 4), 'abcd');
        expect(ComposeDraftStore.truncateUtf8('abcdef', 0), '');

        // 3-byte CJK characters: each char is 3 UTF-8 bytes.
        const cjk = '你好世界'; // 12 bytes
        expect(ComposeDraftStore.truncateUtf8(cjk, 7), '你好');
        expect(utf8.encode(ComposeDraftStore.truncateUtf8(cjk, 7)).length, 6);

        // 4-byte emoji (UTF-16 surrogate pairs): each emoji is 4 UTF-8 bytes.
        const emojis = '🚀🔥🎉'; // 12 bytes
        final truncated = ComposeDraftStore.truncateUtf8(emojis, 9);
        expect(truncated, '🚀🔥');
        expect(utf8.encode(truncated).length, 8);
        // Must decode cleanly back through UTF-8 with no replacement chars.
        expect(utf8.decode(utf8.encode(truncated)), truncated);

        final store = ComposeDraftStore(maxEntryBytes: 7);
        addTearDown(store.dispose);
        store.setDraft('host-1:t1', 'ab🚀cd');
        // 'ab' (2) + '🚀' (4) + 'c' (1) = 7 bytes.
        expect(store.draftFor('host-1:t1'), 'ab🚀c');
      },
    );

    test(
      'deletes empty or whitespace-only drafts while preserving trailing spaces on non-blank text',
      () async {
        final kv = MemoryKvStore();
        final repo = KvComposeDraftRepository(kv);
        final store = ComposeDraftStore(repository: repo);
        addTearDown(store.dispose);
        await store.load();

        store.setDraft('host-1:t1', "'/tmp/file.png' ");
        expect(store.draftFor('host-1:t1'), "'/tmp/file.png' ");
        await store.flush();
        expect(await repo.load(), <String, String>{
          'host-1:t1': "'/tmp/file.png' ",
        });

        store.setDraft('host-1:t1', '   \t ');
        expect(store.draftFor('host-1:t1'), isNull);
        await store.flush();
        expect(await kv.read(KvComposeDraftRepository.storageKey), isNull);
      },
    );

    test('coalesces rapid edits within debounce window', () {
      fakeAsync((async) {
        final repo = _GatedDraftRepository();
        const debounce = Duration(milliseconds: 60);
        final store = ComposeDraftStore(
          repository: repo,
          debounceDuration: debounce,
        );
        addTearDown(store.dispose);
        unawaited(store.load());
        async.flushMicrotasks();

        store.setDraft('host-1:t1', 'g');
        store.setDraft('host-1:t1', 'gi');
        store.setDraft('host-1:t1', 'git');
        store.setDraft('host-1:t1', 'git status');

        expect(repo.saveCalls, 0);
        async.elapse(debounce);
        async.flushMicrotasks();
        expect(repo.saveCalls, 1);
        expect(repo.stored, <String, String>{'host-1:t1': 'git status'});
      });
    });

    test(
      'deleteImmediately writes right away and cancels pending debounce',
      () {
        fakeAsync((async) {
          final repo = _GatedDraftRepository(
            initial: <String, String>{'host-1:t1': 'persisted'},
          );
          const debounce = Duration(milliseconds: 200);
          final store = ComposeDraftStore(
            repository: repo,
            debounceDuration: debounce,
          );
          addTearDown(store.dispose);
          unawaited(store.load());
          async.flushMicrotasks();

          store.setDraft('host-1:t1', 'persisted edited');
          unawaited(store.deleteImmediately('host-1:t1'));
          async.flushMicrotasks();

          expect(store.draftFor('host-1:t1'), isNull);
          expect(repo.saveCalls, 1);
          expect(repo.stored, isEmpty);

          async.elapse(debounce + const Duration(milliseconds: 50));
          async.flushMicrotasks();
          // Debounce timer was cancelled, so no redundant follow-up save fired.
          expect(repo.saveCalls, 1);
        });
      },
    );

    test(
      'flush writes immediately, cancels debounce, and clear wipes without resurrection',
      () {
        fakeAsync((async) {
          final repo = _GatedDraftRepository();
          const debounce = Duration(milliseconds: 200);
          final store = ComposeDraftStore(
            repository: repo,
            debounceDuration: debounce,
          );
          addTearDown(store.dispose);
          unawaited(store.load());
          async.flushMicrotasks();

          store.setDraft('host-1:t1', 'hello');
          unawaited(store.flush());
          async.flushMicrotasks();
          expect(repo.saveCalls, 1);
          expect(repo.stored, <String, String>{'host-1:t1': 'hello'});

          // Queue a new debounced edit then clear before it fires.
          store.setDraft('host-1:t2', 'secret');
          unawaited(store.clear());
          async.flushMicrotasks();
          expect(store.drafts, isEmpty);
          expect(repo.clearCalls, 1);
          expect(repo.stored, isEmpty);

          async.elapse(debounce + const Duration(milliseconds: 50));
          async.flushMicrotasks();
          expect(repo.saveCalls, 1);
          expect(repo.stored, isEmpty);
        });
      },
    );

    test(
      'preserves edits, removals, and unrelated disk entries across pre-load race',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(repository: repo);
        addTearDown(store.dispose);

        final loadFuture = store.load();
        expect(store.isLoaded, isFalse);

        // Mutate before disk load resolves.
        store.setDraft('host-1:t1', 'fresh local edit');
        store.removeDraft('host-1:removed');

        // Start a flush before load completes: it must await load first so
        // unrelated keys from disk are merged rather than clobbered.
        final flushFuture = store.flush();

        gate.complete(<String, String>{
          'host-1:kept': 'from disk',
          'host-1:t1': 'stale disk value',
          'host-1:removed': 'should be gone',
        });

        await loadFuture;
        await flushFuture;

        expect(store.isLoaded, isTrue);
        expect(store.drafts, <String, String>{
          'host-1:kept': 'from disk',
          'host-1:t1': 'fresh local edit',
        });
        expect(repo.stored, <String, String>{
          'host-1:kept': 'from disk',
          'host-1:t1': 'fresh local edit',
        });
      },
    );

    test('clear before load completes ignores stale disk data', () async {
      final gate = Completer<Map<String, String>>();
      final repo = _GatedDraftRepository()..loadGate = gate;
      final store = ComposeDraftStore(repository: repo);
      addTearDown(store.dispose);

      final loadFuture = store.load();
      final clearFuture = store.clear();

      gate.complete(<String, String>{'host-1:t1': 'old disk draft'});
      await loadFuture;
      await clearFuture;

      expect(store.isLoaded, isTrue);
      expect(store.drafts, isEmpty);
      expect(repo.stored, isEmpty);
    });

    test(
      'migrateDraft moves to empty target and refuses to overwrite existing target',
      () {
        final store = ComposeDraftStore();
        addTearDown(store.dispose);

        store.setDraft('host-1:', 'typed before hydration');
        final moved = store.migrateDraft(
          fromScopeKey: 'host-1:',
          toScopeKey: 'host-1:tab-1',
          liveText: 'typed before hydration',
        );
        expect(moved, isTrue);
        expect(store.draftFor('host-1:'), isNull);
        expect(store.draftFor('host-1:tab-1'), 'typed before hydration');

        // When target already has a saved draft, migrateDraft must not overwrite.
        store.setDraft('host-1:', 'temporary');
        final blocked = store.migrateDraft(
          fromScopeKey: 'host-1:',
          toScopeKey: 'host-1:tab-1',
          liveText: 'temporary',
        );
        expect(blocked, isFalse);
        expect(store.draftFor('host-1:tab-1'), 'typed before hydration');
      },
    );

    test(
      'pre-load migrateDraft yields to existing disk draft on load completion',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(
          repository: repo,
          debounceDuration: const Duration(milliseconds: 50),
        );
        addTearDown(store.dispose);

        final loadFuture = store.load();
        store.setDraft('host-1:', 'brief');
        final migrated = store.migrateDraft(
          fromScopeKey: 'host-1:',
          toScopeKey: 'host-1:tab-1',
          liveText: 'brief',
        );
        expect(migrated, isTrue);

        gate.complete(<String, String>{
          'host-1:tab-1': 'saved disk draft',
          'host-1:tab-2': 'other tab',
        });
        await loadFuture;

        expect(store.draftFor('host-1:tab-1'), 'saved disk draft');
        expect(store.draftFor('host-1:tab-2'), 'other tab');
        expect(store.draftFor('host-1:'), isNull);
      },
    );

    test(
      'pre-load migrateDraft keeps migrated text when disk has no target draft',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(repository: repo);
        addTearDown(store.dispose);

        final loadFuture = store.load();
        store.migrateDraft(
          fromScopeKey: 'host-1:',
          toScopeKey: 'host-1:tab-1',
          liveText: 'typed early',
        );

        gate.complete(<String, String>{'host-1:tab-2': 'other tab'});
        await loadFuture;

        expect(store.draftFor('host-1:tab-1'), 'typed early');
        expect(store.draftFor('host-1:tab-2'), 'other tab');
      },
    );

    test('clear notifies listeners synchronously and stops after removal', () async {
      final store = ComposeDraftStore();
      addTearDown(store.dispose);

      var calls = 0;
      void listener() => calls += 1;
      store.addClearListener(listener);

      store.setDraft('host-1:t1', 'secret');
      await store.clear();
      expect(calls, 1);

      store.removeClearListener(listener);
      await store.clear();
      expect(calls, 1);
    });

    test(
      'removeDraft before load avoids unnecessary save when key absent on disk',
      () {
        fakeAsync((async) {
          final gate = Completer<Map<String, String>>();
          final repo = _GatedDraftRepository()..loadGate = gate;
          const debounce = Duration(milliseconds: 30);
          final store = ComposeDraftStore(
            repository: repo,
            debounceDuration: debounce,
          );
          addTearDown(store.dispose);

          unawaited(store.load());
          store.removeDraft('host-1:');
          gate.complete(<String, String>{'host-1:tab-1': 'kept'});
          async.flushMicrotasks();
          async.elapse(debounce + const Duration(milliseconds: 50));
          async.flushMicrotasks();

          expect(repo.saveCalls, 0);
          expect(store.draftFor('host-1:tab-1'), 'kept');
        });
      },
    );

    test(
      'removeDraft before load followed by flush persists deletion when key exists on disk',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(
          repository: repo,
          debounceDuration: const Duration(seconds: 5),
        );
        addTearDown(store.dispose);

        final loadFuture = store.load();
        store.removeDraft('host-1:tab-1');
        final flushFuture = store.flush();

        gate.complete(<String, String>{
          'host-1:tab-1': 'stale draft',
          'host-1:tab-2': 'kept draft',
        });
        await loadFuture;
        await flushFuture;

        expect(repo.saveCalls, 1);
        expect(repo.stored, <String, String>{'host-1:tab-2': 'kept draft'});
        expect(store.drafts, <String, String>{'host-1:tab-2': 'kept draft'});
      },
    );

    test(
      'removeDraft before load followed by flush writes nothing when key absent on disk',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(repository: repo);
        addTearDown(store.dispose);

        final loadFuture = store.load();
        store.removeDraft('host-1:absent');
        final flushFuture = store.flush();

        gate.complete(<String, String>{'host-1:tab-1': 'kept'});
        await loadFuture;
        await flushFuture;

        expect(repo.saveCalls, 0);
        expect(store.drafts, <String, String>{'host-1:tab-1': 'kept'});
      },
    );

    test(
      'removeDraft before load followed by dispose still persists deletion on disk',
      () async {
        final gate = Completer<Map<String, String>>();
        final repo = _GatedDraftRepository()..loadGate = gate;
        final store = ComposeDraftStore(
          repository: repo,
          debounceDuration: const Duration(seconds: 5),
        );

        final loadFuture = store.load();
        store.removeDraft('host-1:tab-1');
        store.dispose();

        gate.complete(<String, String>{
          'host-1:tab-1': 'should delete',
          'host-1:tab-2': 'kept',
        });
        await loadFuture;
        // Let the enqueued flush settle after load finishes.
        await Future<void>.delayed(Duration.zero);
        await Future<void>.delayed(Duration.zero);

        expect(repo.saveCalls, 1);
        expect(repo.stored, <String, String>{'host-1:tab-2': 'kept'});
      },
    );
  });
}

import 'dart:io';
import 'dart:isolate';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/native/tunn_ffi_worker.dart';
import 'package:tunn_app/core/native/tunn_native_library.dart';

import '../../support/native_test_helpers.dart';

int _isolateLoadCount = 0;

String _countingLoader() {
  _isolateLoadCount++;
  return 'loaded-$_isolateLoadCount';
}

String? _countingNullLoader() {
  _isolateLoadCount++;
  return null;
}

class _UnsendableError implements Exception {
  _UnsendableError(this.port);

  final ReceivePort port;

  @override
  String toString() => 'UnsendableError(custom)';
}

void main() {
  group('TunnFfiWorkerPool', () {
    test('validates constructor arguments', () {
      expect(
        () => TunnFfiWorkerPool<String>(load: _countingLoader, maxWorkers: 0),
        throwsArgumentError,
      );
      expect(
        () => TunnFfiWorkerPool<String>(
          load: _countingLoader,
          idleTimeout: const Duration(milliseconds: -1),
        ),
        throwsArgumentError,
      );
    });

    test(
      'reuses the same worker isolate and invokes load() only once',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 4,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final first = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
            lib: lib,
          );
        });
        expect(first.loadCount, 1);
        expect(first.lib, 'loaded-1');
        expect(pool.workerCount, 1);
        expect(pool.idleWorkerCount, 1);

        final second = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
            lib: lib,
          );
        });
        expect(second.isolateId, first.isolateId);
        expect(second.loadCount, 1);
        expect(second.lib, 'loaded-1');
        expect(pool.workerCount, 1);
        expect(pool.idleWorkerCount, 1);
      },
    );

    test(
      'caches null from load() without re-probing on subsequent calls',
      () async {
        final pool = TunnFfiWorkerPool<String?>(
          load: _countingNullLoader,
          maxWorkers: 2,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final first = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
            lib: lib,
          );
        });
        expect(first.lib, isNull);
        expect(first.loadCount, 1);

        final second = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
            lib: lib,
          );
        });
        expect(second.isolateId, first.isolateId);
        expect(second.lib, isNull);
        expect(second.loadCount, 1);
      },
    );

    test(
      'does not head-of-line block a fast call behind a slow blocking call',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 4,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final completionOrder = <String>[];
        final slowFuture = pool.run((lib) {
          sleep(const Duration(milliseconds: 300));
          return Isolate.current.hashCode;
        }).then((id) {
          completionOrder.add('slow');
          return id;
        });

        // Give the slow task a moment to claim worker 1.
        await Future<void>.delayed(const Duration(milliseconds: 20));

        final sw = Stopwatch()..start();
        final fastId = await pool.run((lib) => Isolate.current.hashCode);
        sw.stop();
        completionOrder.add('fast');

        final slowId = await slowFuture;

        expect(fastId, isNot(slowId));
        expect(completionOrder, ['fast', 'slow']);
        expect(sw.elapsedMilliseconds, lessThan(250));
        expect(pool.workerCount, 2);
      },
    );

    test(
      'bounds concurrent workers to maxWorkers and queues excess tasks',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 2,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final futures = List<Future<int>>.generate(4, (index) {
          return pool.run((lib) {
            sleep(const Duration(milliseconds: 80));
            return Isolate.current.hashCode;
          });
        });

        expect(pool.workerCount, lessThanOrEqualTo(2));
        expect(pool.queuedTaskCount, greaterThan(0));

        final isolateIds = await Future.wait(futures);
        expect(isolateIds, hasLength(4));
        expect(isolateIds.toSet().length, lessThanOrEqualTo(2));
        expect(pool.workerCount, lessThanOrEqualTo(2));
        expect(pool.queuedTaskCount, 0);
        expect(pool.idleWorkerCount, pool.workerCount);
      },
    );

    test(
      'reclaims idle workers after idleTimeout and spawns a fresh worker later',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 2,
          idleTimeout: const Duration(milliseconds: 80),
        );
        addTearDown(pool.close);

        final first = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
          );
        });
        expect(first.loadCount, 1);
        expect(pool.workerCount, 1);
        expect(pool.idleWorkerCount, 1);

        // Wait for the idle timer to expire and the worker isolate to exit.
        await Future<void>.delayed(const Duration(milliseconds: 220));
        expect(pool.workerCount, 0);
        expect(pool.idleWorkerCount, 0);

        final second = await pool.run((lib) {
          return (
            isolateId: Isolate.current.hashCode,
            loadCount: _isolateLoadCount,
          );
        });
        expect(second.loadCount, 1);
        expect(pool.workerCount, 1);
      },
    );

    test(
      'propagates exceptions with stack trace and keeps worker healthy',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 1,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final firstId = await pool.run((lib) => Isolate.current.hashCode);

        StackTrace? caughtStack;
        Object? caughtError;
        try {
          await pool.run<void>((lib) {
            throw const FormatException('boom from worker');
          });
        } catch (error, stackTrace) {
          caughtError = error;
          caughtStack = stackTrace;
        }

        expect(caughtError, isA<FormatException>());
        expect(caughtError.toString(), contains('boom from worker'));
        expect(caughtStack, isNotNull);
        expect(caughtStack.toString(), isNotEmpty);

        // Unsendable error object falls back to StateError without hanging.
        await expectLater(
          pool.run<void>((lib) {
            final port = ReceivePort();
            try {
              throw _UnsendableError(port);
            } finally {
              port.close();
            }
          }),
          throwsA(
            isA<StateError>().having(
              (e) => e.message,
              'message',
              contains('UnsendableError(custom)'),
            ),
          ),
        );

        // Worker is still alive and reused.
        final afterId = await pool.run((lib) => Isolate.current.hashCode);
        expect(afterId, firstId);
        expect(pool.workerCount, 1);
      },
    );

    test(
      'handles unsendable closure without leaking worker or wedging pool',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 1,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        // Warm the single worker so send happens on an existing worker.
        final workerId = await pool.run((lib) => Isolate.current.hashCode);
        expect(pool.idleWorkerCount, 1);

        final unsendable = ReceivePort();
        addTearDown(unsendable.close);

        await expectLater(
          pool.run((lib) => unsendable.hashCode),
          throwsArgumentError,
        );

        expect(pool.workerCount, 1);
        expect(pool.idleWorkerCount, 1);

        final reusedId = await pool.run((lib) => Isolate.current.hashCode);
        expect(reusedId, workerId);
      },
    );

    test(
      'recovers when a worker isolate exits unexpectedly mid-task',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 1,
          idleTimeout: const Duration(seconds: 10),
        );
        addTearDown(pool.close);

        final failingFuture = pool.run<String>((lib) {
          Isolate.current.kill(priority: Isolate.immediate);
          sleep(const Duration(seconds: 5));
          return 'unreachable';
        });

        // Queue a second task behind the dying worker.
        final recoveryFuture = pool.run((lib) => 'recovered:$lib');

        await expectLater(failingFuture, throwsStateError);
        expect(await recoveryFuture, 'recovered:loaded-1');
        expect(pool.workerCount, 1);
      },
    );

    test(
      'close() fails queued tasks, rejects new calls, and drains in-flight work',
      () async {
        final pool = TunnFfiWorkerPool<String>(
          load: _countingLoader,
          maxWorkers: 1,
          idleTimeout: const Duration(seconds: 10),
        );

        // Warm worker so the in-flight task is actively running before close().
        await pool.run((lib) => lib);

        final inFlight = pool.run((lib) {
          sleep(const Duration(milliseconds: 120));
          return 'completed:$lib';
        });
        final queued = pool.run((lib) => 'never-runs');

        expect(pool.queuedTaskCount, 1);

        final closeFuture = pool.close();
        // Idempotent second call.
        final closeFuture2 = pool.close();
        expect(pool.isClosed, isTrue);

        await expectLater(queued, throwsStateError);
        await expectLater(pool.run((lib) => 'rejected'), throwsStateError);
        expect(await inFlight, 'completed:loaded-1');

        await Future.wait([closeFuture, closeFuture2]);
        expect(pool.workerCount, 0);
        expect(pool.idleWorkerCount, 0);
        expect(pool.queuedTaskCount, 0);
      },
    );
  });

  group('TunnFfiWorkerPool.instance native integration', () {
    test('runs isolateResetRelay and isolateSocksReset via shared pool',
        () async {
      final existingDylib = findBuiltLibtunnDylib();
      if (existingDylib == null) {
        markTestSkipped('libtunn is not built in this environment');
        return;
      }

      final relayReply = await isolateResetRelay();
      expect(relayReply, isNotNull);
      expect(relayReply, contains('"ok":true'));

      final socksReply = await isolateSocksReset('127.0.0.1:0');
      expect(socksReply, contains('"error"'));
    });
  });
}

import 'dart:async';
import 'dart:collection';
import 'dart:isolate';

import 'package:tunn_app/core/native/tunn_native_library.dart';

/// A reusable, bounded, on-demand pool of worker isolates that each load and
/// cache a native handle [T] once for the lifetime of that worker.
///
/// Using a pool avoids both the per-call isolate spawn + dylib probe overhead
/// of `Isolate.run` and the head-of-line blocking of a single serialized
/// worker isolate when long-running FFI calls (such as `tunn_ping`,
/// `tunn_netcheck`, or `tunn_room_info`) overlap with fast resume-time calls
/// (such as `tunn_relay_reset` or `tunn_socks_reset`).
///
/// Workers are spawned lazily on demand up to [maxWorkers], reused immediately
/// when idle, and reclaimed gracefully after [idleTimeout] of inactivity.
class TunnFfiWorkerPool<T> {
  TunnFfiWorkerPool({
    required this._load,
    this.maxWorkers = defaultMaxWorkers,
    this.idleTimeout = defaultIdleTimeout,
  }) {
    if (maxWorkers < 1) {
      throw ArgumentError.value(maxWorkers, 'maxWorkers', 'must be at least 1');
    }
    if (idleTimeout < Duration.zero) {
      throw ArgumentError.value(
        idleTimeout,
        'idleTimeout',
        'must be non-negative',
      );
    }
  }

  /// Default upper bound on concurrent worker isolates. Eight workers allow
  /// `tunn_ping`, `tunn_netcheck`, `tunn_room_info`, `tunn_relay_exec`,
  /// `tunn_relay_reset`, and `tunn_socks_reset` to run concurrently with
  /// headroom.
  static const int defaultMaxWorkers = 8;

  /// Default idle duration after which an unused worker isolate is shut down.
  static const Duration defaultIdleTimeout = Duration(seconds: 60);

  /// Process-wide pool shared by all blocking `libtunn` FFI operations.
  static final TunnFfiWorkerPool<TunnNativeLibrary?> instance =
      TunnFfiWorkerPool<TunnNativeLibrary?>(load: TunnNativeLibrary.tryLoad);

  final T Function() _load;

  /// Maximum number of worker isolates that may exist concurrently.
  final int maxWorkers;

  /// How long an idle worker stays alive waiting for the next task before
  /// shutting down.
  final Duration idleTimeout;

  final List<_Worker<T>> _workers = <_Worker<T>>[];
  final List<_Worker<T>> _idleWorkers = <_Worker<T>>[];
  final Queue<_QueuedTask<T>> _queue = Queue<_QueuedTask<T>>();

  int _nextTaskId = 0;
  bool _closed = false;
  Completer<void>? _closeCompleter;

  /// Total number of live and spawning worker isolates currently owned by the
  /// pool.
  int get workerCount => _workers.length;

  /// Number of workers currently parked idle and ready for immediate reuse.
  int get idleWorkerCount => _idleWorkers.length;

  /// Number of tasks currently waiting in the FIFO queue for a worker.
  int get queuedTaskCount => _queue.length;

  /// Whether [close] has been called on this pool.
  bool get isClosed => _closed;

  /// Runs [task] on a pooled worker isolate, passing that worker's cached [T]
  /// handle.
  ///
  /// [task] and everything it captures must be sendable across Dart isolates.
  /// Throws a [StateError] asynchronously if the pool has been closed.
  Future<R> run<R>(FutureOr<R> Function(T library) task) {
    if (_closed) {
      return Future<R>.error(
        StateError('Cannot run task on a closed TunnFfiWorkerPool.'),
      );
    }

    final pending = _PendingTask<T, R>(++_nextTaskId, task);

    if (_idleWorkers.isNotEmpty) {
      final worker = _idleWorkers.removeLast();
      worker.idleTimer?.cancel();
      worker.idleTimer = null;
      if (!_tryDispatch(worker, pending)) {
        _onWorkerAvailable(worker);
      }
      return pending.completer.future;
    }

    _queue.addLast(pending);
    if (_workers.length < maxWorkers) {
      _spawnWorker();
    }
    return pending.completer.future;
  }

  /// Closes the pool idempotently.
  ///
  /// Queued tasks that have not started are failed immediately with a
  /// [StateError]. Idle workers are shut down immediately; busy workers are
  /// shut down as soon as their in-flight task finishes. The returned future
  /// completes once every worker isolate has exited.
  Future<void> close() {
    if (_closeCompleter != null) {
      return _closeCompleter!.future;
    }

    _closed = true;
    final completer = Completer<void>();
    _closeCompleter = completer;

    while (_queue.isNotEmpty) {
      final task = _queue.removeFirst();
      task.completeError(
        StateError('TunnFfiWorkerPool was closed before the task started.'),
        StackTrace.current,
      );
    }

    final idle = _idleWorkers.toList(growable: false);
    _idleWorkers.clear();
    for (final worker in idle) {
      _shutdownWorker(worker);
    }

    if (_workers.isEmpty && !completer.isCompleted) {
      completer.complete();
    }
    return completer.future;
  }

  void _spawnWorker() {
    // Run port creation, listeners, and Isolate.spawn in Zone.root so callers
    // running inside a FakeAsync / testWidgets zone do not inherit pending
    // timers or port callbacks.
    Zone.root.run(() {
      final replyPort = ReceivePort();
      final exitPort = ReceivePort();
      final errorPort = ReceivePort();

      final worker = _Worker<T>(
        replyPort: replyPort,
        exitPort: exitPort,
        errorPort: errorPort,
      );
      _workers.add(worker);

      replyPort.listen((Object? message) {
        _handleWorkerMessage(worker, message);
      });

      errorPort.listen((Object? message) {
        _handleWorkerError(worker, message);
      });

      exitPort.listen((Object? _) {
        _handleWorkerExit(worker);
      });

      unawaited(
        Isolate.spawn<_WorkerInit<T>>(
          _workerEntryPoint,
          _WorkerInit<T>(replyPort: replyPort.sendPort, load: _load),
          onExit: exitPort.sendPort,
          onError: errorPort.sendPort,
          debugName: 'tunn_ffi_worker',
        ).then(
          (Isolate isolate) {
            worker.isolate = isolate;
            if (worker.isClosed) {
              isolate.kill(priority: Isolate.immediate);
            }
          },
          onError: (Object error, StackTrace stackTrace) {
            _handleSpawnFailure(worker, error, stackTrace);
          },
        ),
      );
    });
  }

  void _handleSpawnFailure(
    _Worker<T> worker,
    Object error,
    StackTrace stackTrace,
  ) {
    if (worker.isClosed) {
      return;
    }
    worker.isClosed = true;
    worker.idleTimer?.cancel();
    worker.idleTimer = null;
    _idleWorkers.remove(worker);
    _workers.remove(worker);
    worker.closePorts();

    if (_closed) {
      _maybeCompleteClose();
      return;
    }

    // If no other workers exist to drain the queue, fail all queued tasks so
    // callers do not hang indefinitely.
    if (_workers.isEmpty) {
      while (_queue.isNotEmpty) {
        _queue.removeFirst().completeError(error, stackTrace);
      }
    }
  }

  void _handleWorkerMessage(_Worker<T> worker, Object? message) {
    if (worker.isClosed) {
      return;
    }

    if (message is SendPort) {
      worker.commandPort = message;
      if (_closed || worker.shutdownRequested) {
        _shutdownWorker(worker);
        return;
      }
      _onWorkerAvailable(worker);
      return;
    }

    if (message is _WorkerReply) {
      final task = worker.currentTask;
      if (task == null || task.id != message.id) {
        return;
      }
      worker.currentTask = null;

      if (message.hasError) {
        task.completeError(
          message.error ?? StateError('Unknown worker isolate error.'),
          message.stackTrace ?? StackTrace.current,
        );
      } else {
        task.completeValue(message.value);
      }

      _onWorkerAvailable(worker);
    }
  }

  void _handleWorkerError(_Worker<T> worker, Object? message) {
    if (message is List && message.length >= 2) {
      worker.lastIsolateError = message[0]?.toString();
      final stackText = message[1]?.toString();
      if (stackText != null && stackText.isNotEmpty) {
        worker.lastIsolateStack = StackTrace.fromString(stackText);
      }
    } else if (message != null) {
      worker.lastIsolateError = message.toString();
    }
  }

  void _handleWorkerExit(_Worker<T> worker) {
    if (worker.isClosed) {
      return;
    }
    worker.isClosed = true;
    worker.idleTimer?.cancel();
    worker.idleTimer = null;
    _idleWorkers.remove(worker);
    _workers.remove(worker);
    worker.closePorts();

    final task = worker.currentTask;
    if (task != null) {
      worker.currentTask = null;
      final detail = worker.lastIsolateError;
      final error = StateError(
        detail == null || detail.isEmpty
            ? 'FFI worker isolate exited unexpectedly.'
            : 'FFI worker isolate exited unexpectedly: $detail',
      );
      task.completeError(error, worker.lastIsolateStack ?? StackTrace.current);
    }

    if (_closed) {
      _maybeCompleteClose();
      return;
    }

    if (_queue.isNotEmpty && _workers.length < maxWorkers) {
      _spawnWorker();
    }
  }

  bool _tryDispatch(_Worker<T> worker, _QueuedTask<T> task) {
    final port = worker.commandPort;
    if (port == null || worker.isClosed) {
      task.completeError(
        StateError('FFI worker isolate is not ready.'),
        StackTrace.current,
      );
      return false;
    }

    worker.currentTask = task;
    try {
      port.send(_WorkerRequest<T>(task.id, task.run));
      return true;
    } catch (error, stackTrace) {
      worker.currentTask = null;
      task.completeError(error, stackTrace);
      return false;
    }
  }

  void _onWorkerAvailable(_Worker<T> worker) {
    while (!worker.isClosed) {
      if (_closed || worker.shutdownRequested) {
        _shutdownWorker(worker);
        return;
      }
      if (_queue.isEmpty) {
        _parkIdle(worker);
        return;
      }
      final task = _queue.removeFirst();
      if (_tryDispatch(worker, task)) {
        return;
      }
    }
  }

  void _parkIdle(_Worker<T> worker) {
    if (worker.isClosed || _closed || worker.shutdownRequested) {
      _shutdownWorker(worker);
      return;
    }
    _idleWorkers.add(worker);
    worker.idleTimer?.cancel();
    worker.idleTimer = Zone.root.createTimer(idleTimeout, () {
      worker.idleTimer = null;
      if (worker.isClosed || worker.currentTask != null) {
        return;
      }
      _idleWorkers.remove(worker);
      _shutdownWorker(worker);
    });
  }

  void _shutdownWorker(_Worker<T> worker) {
    if (worker.isClosed) {
      return;
    }
    worker.shutdownRequested = true;
    worker.idleTimer?.cancel();
    worker.idleTimer = null;
    _idleWorkers.remove(worker);

    final port = worker.commandPort;
    if (port != null) {
      try {
        port.send(_shutdownSentinel);
      } catch (_) {
        worker.isolate?.kill(priority: Isolate.immediate);
      }
    }
  }

  void _maybeCompleteClose() {
    final completer = _closeCompleter;
    if (completer != null && !completer.isCompleted && _workers.isEmpty) {
      completer.complete();
    }
  }
}

abstract interface class _QueuedTask<T> {
  int get id;
  FutureOr<Object?> Function(T library) get run;
  void completeValue(Object? value);
  void completeError(Object error, StackTrace stackTrace);
}

final class _PendingTask<T, R> implements _QueuedTask<T> {
  _PendingTask(this.id, this.run);

  @override
  final int id;

  @override
  final FutureOr<R> Function(T library) run;

  final Completer<R> completer = Completer<R>();

  @override
  void completeValue(Object? value) {
    if (!completer.isCompleted) {
      completer.complete(value as R);
    }
  }

  @override
  void completeError(Object error, StackTrace stackTrace) {
    if (!completer.isCompleted) {
      completer.completeError(error, stackTrace);
    }
  }
}

final class _Worker<T> {
  _Worker({
    required this.replyPort,
    required this.exitPort,
    required this.errorPort,
  });

  final ReceivePort replyPort;
  final ReceivePort exitPort;
  final ReceivePort errorPort;

  Isolate? isolate;
  SendPort? commandPort;
  _QueuedTask<T>? currentTask;
  Timer? idleTimer;
  bool shutdownRequested = false;
  bool isClosed = false;
  String? lastIsolateError;
  StackTrace? lastIsolateStack;

  void closePorts() {
    replyPort.close();
    exitPort.close();
    errorPort.close();
  }
}

final class _WorkerInit<T> {
  const _WorkerInit({required this.replyPort, required this.load});

  final SendPort replyPort;
  final T Function() load;
}

final class _WorkerRequest<T> {
  const _WorkerRequest(this.id, this.run);

  final int id;
  final FutureOr<Object?> Function(T library) run;
}

final class _WorkerReply {
  const _WorkerReply.ok(this.id, this.value)
    : hasError = false,
      error = null,
      stackTrace = null;

  const _WorkerReply.error(this.id, this.error, this.stackTrace)
    : hasError = true,
      value = null;

  final int id;
  final bool hasError;
  final Object? value;
  final Object? error;
  final StackTrace? stackTrace;
}

final class _ShutdownSentinel {
  const _ShutdownSentinel();
}

const _ShutdownSentinel _shutdownSentinel = _ShutdownSentinel();

Future<void> _workerEntryPoint<T>(_WorkerInit<T> init) async {
  final commandPort = ReceivePort();
  init.replyPort.send(commandPort.sendPort);

  var loaded = false;
  late T cachedLibrary;

  await for (final Object? message in commandPort) {
    if (message is _ShutdownSentinel) {
      break;
    }
    if (message is! _WorkerRequest<T>) {
      continue;
    }

    try {
      if (!loaded) {
        cachedLibrary = init.load();
        loaded = true;
      }
      final raw = message.run(cachedLibrary);
      final value = raw is Future<Object?> ? await raw : raw;
      try {
        init.replyPort.send(_WorkerReply.ok(message.id, value));
      } catch (sendError, sendStack) {
        init.replyPort.send(
          _WorkerReply.error(
            message.id,
            StateError(
              'Worker result is not sendable across isolates: $sendError',
            ),
            StackTrace.fromString(sendStack.toString()),
          ),
        );
      }
    } catch (error, stackTrace) {
      try {
        init.replyPort.send(_WorkerReply.error(message.id, error, stackTrace));
      } catch (_) {
        init.replyPort.send(
          _WorkerReply.error(
            message.id,
            StateError(error.toString()),
            StackTrace.fromString(stackTrace.toString()),
          ),
        );
      }
    }
  }

  commandPort.close();
}

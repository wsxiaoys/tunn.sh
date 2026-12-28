import 'dart:async';

import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

void main() {
  test('exponential backoff retries up to maxAttempts and then reports closed', () {
    fakeAsync((async) {
      var status = TerminalConnectionStatus.disconnected;
      var connectCalls = 0;
      var closedCalls = 0;
      final writes = <String>[];
      var notifications = 0;

      final coordinator = TerminalReconnectCoordinator(
        initialDelay: const Duration(milliseconds: 5),
        maxDelay: const Duration(milliseconds: 10),
        maxAttempts: 2,
        getStatus: () => status,
        isSessionAlive: () => false,
        closeSessionForReconnect: () async => closedCalls += 1,
        markReconnectDisconnected: () =>
            status = TerminalConnectionStatus.disconnected,
        connect: () async {
          connectCalls += 1;
          status = TerminalConnectionStatus.failed;
        },
        writeTerminal: writes.add,
        onNotifyListeners: () => notifications += 1,
        onAppPaused: () {},
        onResumeAliveSession: ({required bool isActive}) {},
        onPrepareResumeReconnect: () {},
      );

      try {
        coordinator.scheduleAutoReconnect();
        expect(coordinator.isReconnecting, isTrue);
        expect(coordinator.reconnectAttempt, 1);

        async.elapse(const Duration(milliseconds: 60));

        expect(connectCalls, 2);
        expect(closedCalls, 2);
        expect(coordinator.isReconnecting, isFalse);
        expect(writes, contains('\r\nConnection closed.\r\n'));
        expect(notifications, greaterThanOrEqualTo(1));
      } finally {
        coordinator.dispose();
      }
    });
  });

  test('onUserDisconnect cancels pending reconnect and blocks rescheduling', () {
    fakeAsync((async) {
      var connectCalls = 0;
      final coordinator = TerminalReconnectCoordinator(
        initialDelay: const Duration(milliseconds: 10),
        maxDelay: const Duration(milliseconds: 20),
        maxAttempts: 3,
        getStatus: () => TerminalConnectionStatus.disconnected,
        isSessionAlive: () => false,
        closeSessionForReconnect: () async {},
        markReconnectDisconnected: () {},
        connect: () async => connectCalls += 1,
        writeTerminal: (_) {},
        onNotifyListeners: () {},
        onAppPaused: () {},
        onResumeAliveSession: ({required bool isActive}) {},
        onPrepareResumeReconnect: () {},
      );

      try {
        coordinator.scheduleAutoReconnect();
        expect(coordinator.isReconnecting, isTrue);

        coordinator.onUserDisconnect();
        expect(coordinator.userDisconnected, isTrue);
        expect(coordinator.isReconnecting, isFalse);

        coordinator.scheduleAutoReconnect();
        async.elapse(const Duration(milliseconds: 30));
        expect(connectCalls, 0);
      } finally {
        coordinator.dispose();
      }
    });
  });

  test('handleAppResumed resumes alive session in place without reconnecting', () async {
    var resumedAlive = false;
    var lastIsActive = false;
    var connectCalls = 0;
    final coordinator = TerminalReconnectCoordinator(
      initialDelay: const Duration(milliseconds: 10),
      maxDelay: const Duration(milliseconds: 20),
      maxAttempts: 3,
      getStatus: () => TerminalConnectionStatus.connected,
      isSessionAlive: () => true,
      closeSessionForReconnect: () async {},
      markReconnectDisconnected: () {},
      connect: () async => connectCalls += 1,
      writeTerminal: (_) {},
      onNotifyListeners: () {},
      onAppPaused: () {},
      onResumeAliveSession: ({required bool isActive}) {
        resumedAlive = true;
        lastIsActive = isActive;
      },
      onPrepareResumeReconnect: () {},
    );

    await coordinator.handleAppResumed(isActive: false);
    expect(resumedAlive, isTrue);
    expect(lastIsActive, isFalse);
    expect(connectCalls, 0);

    coordinator.dispose();
  });

  test(
    'handleAppResumed skips reconnect for inactive disconnected or failed tab',
    () async {
      for (final initialStatus in [
        TerminalConnectionStatus.disconnected,
        TerminalConnectionStatus.failed,
      ]) {
        var status = initialStatus;
        var connectCalls = 0;
        var closedCalls = 0;
        final coordinator = TerminalReconnectCoordinator(
          initialDelay: const Duration(milliseconds: 10),
          maxDelay: const Duration(milliseconds: 20),
          maxAttempts: 3,
          getStatus: () => status,
          isSessionAlive: () => false,
          closeSessionForReconnect: () async => closedCalls += 1,
          markReconnectDisconnected: () =>
              status = TerminalConnectionStatus.disconnected,
          connect: () async {
            connectCalls += 1;
            status = TerminalConnectionStatus.connected;
          },
          writeTerminal: (_) {},
          onNotifyListeners: () {},
          onAppPaused: () {},
          onResumeAliveSession: ({required bool isActive}) {},
          onPrepareResumeReconnect: () {},
        );
        addTearDown(coordinator.dispose);

        await coordinator.handleAppResumed(isActive: false);
        expect(connectCalls, 0);
        expect(closedCalls, 0);
        expect(coordinator.isReconnecting, isFalse);
        expect(status, initialStatus);
      }
    },
  );

  test(
    'handleAppResumed reconnects active disconnected tab',
    () async {
      var status = TerminalConnectionStatus.disconnected;
      var connectCalls = 0;
      var prepared = false;
      final coordinator = TerminalReconnectCoordinator(
        initialDelay: const Duration(milliseconds: 10),
        maxDelay: const Duration(milliseconds: 20),
        maxAttempts: 3,
        getStatus: () => status,
        isSessionAlive: () => false,
        closeSessionForReconnect: () async {},
        markReconnectDisconnected: () =>
            status = TerminalConnectionStatus.disconnected,
        connect: () async {
          connectCalls += 1;
          status = TerminalConnectionStatus.connected;
        },
        writeTerminal: (_) {},
        onNotifyListeners: () {},
        onAppPaused: () {},
        onResumeAliveSession: ({required bool isActive}) {},
        onPrepareResumeReconnect: () => prepared = true,
      );
      addTearDown(coordinator.dispose);

      await coordinator.handleAppResumed();
      expect(prepared, isTrue);
      expect(connectCalls, 1);
      expect(status, TerminalConnectionStatus.connected);
    },
  );

  test(
    'handleResumeHardTimeout tears down, resets relay, and runs one fresh connect on success',
    () async {
      var status = TerminalConnectionStatus.connected;
      final events = <String>[];
      final coordinator = TerminalReconnectCoordinator(
        initialDelay: const Duration(milliseconds: 10),
        maxDelay: const Duration(milliseconds: 20),
        maxAttempts: 3,
        getStatus: () => status,
        isSessionAlive: () => true,
        closeSessionForReconnect: () async {
          events.add('close');
          status = TerminalConnectionStatus.disconnected;
        },
        markReconnectDisconnected: () =>
            status = TerminalConnectionStatus.disconnected,
        connect: () async {
          events.add('connect');
          status = TerminalConnectionStatus.connected;
        },
        writeTerminal: (_) {},
        onNotifyListeners: () {},
        onAppPaused: () {},
        onResumeAliveSession: ({required bool isActive}) {},
        onPrepareResumeReconnect: () {},
        resetRelay: () async {
          events.add('resetRelay');
        },
      );
      addTearDown(coordinator.dispose);

      await coordinator.handleResumeHardTimeout();
      expect(events, ['close', 'resetRelay', 'connect']);
      expect(status, TerminalConnectionStatus.connected);
      expect(coordinator.isReconnecting, isFalse);
      expect(coordinator.reconnectAttempt, 0);
    },
  );

  test(
    'handleResumeHardTimeout settles directly in failed without backoff loop and notifies after isReconnecting clears',
    () {
      fakeAsync((async) {
        var status = TerminalConnectionStatus.connected;
        var connectCalls = 0;
        var resetRelayCalls = 0;
        final observedWhileNotified = <(TerminalConnectionStatus, bool)>[];

        late final TerminalReconnectCoordinator coordinator;
        coordinator = TerminalReconnectCoordinator(
          initialDelay: const Duration(milliseconds: 10),
          maxDelay: const Duration(milliseconds: 20),
          maxAttempts: 6,
          getStatus: () => status,
          isSessionAlive: () => true,
          closeSessionForReconnect: () async {
            status = TerminalConnectionStatus.disconnected;
          },
          markReconnectDisconnected: () =>
              status = TerminalConnectionStatus.disconnected,
          connect: () async {
            connectCalls += 1;
            status = TerminalConnectionStatus.failed;
          },
          writeTerminal: (_) {},
          onNotifyListeners: () {
            observedWhileNotified.add((status, coordinator.isReconnecting));
          },
          onAppPaused: () {},
          onResumeAliveSession: ({required bool isActive}) {},
          onPrepareResumeReconnect: () {},
          resetRelay: () async => resetRelayCalls += 1,
        );

        try {
          unawaited(coordinator.handleResumeHardTimeout());
          async.flushMicrotasks();

          expect(resetRelayCalls, 1);
          expect(connectCalls, 1);
          expect(status, TerminalConnectionStatus.failed);
          expect(coordinator.isReconnecting, isFalse);
          expect(coordinator.reconnectAttempt, 0);
          expect(
            observedWhileNotified,
            contains((TerminalConnectionStatus.failed, false)),
          );

          // Advancing well past backoff delays must not trigger extra attempts.
          async.elapse(const Duration(seconds: 60));
          expect(connectCalls, 1);
          expect(coordinator.isReconnecting, isFalse);
        } finally {
          coordinator.dispose();
        }
      });
    },
  );
}

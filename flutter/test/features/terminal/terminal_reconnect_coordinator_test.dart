import 'package:fake_async/fake_async.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_reconnect_coordinator.dart';
import 'package:tunn_app/features/terminal/presentation/terminal_session_controller.dart';

import '../../support/test_doubles.dart';

void main() {
  test('exponential backoff retries up to maxAttempts and then reports closed', () {
    fakeAsync((async) {
      var status = TerminalConnectionStatus.disconnected;
      var connectCalls = 0;
      var closedCalls = 0;
      final writes = <String>[];
      var notifications = 0;

      final coordinator = TerminalReconnectCoordinator(
        connectivity: null,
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
        onRehome: () {},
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
        connectivity: null,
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
        onRehome: () {},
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
      connectivity: null,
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
      onRehome: () {},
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

  test('attaches connectivity for roaming sessions and invokes onRehome', () async {
    final connectivity = FakeNetworkConnectivity();
    addTearDown(connectivity.close);
    var rehomes = 0;

    final coordinator = TerminalReconnectCoordinator(
      connectivity: connectivity,
      initialDelay: const Duration(milliseconds: 10),
      maxDelay: const Duration(milliseconds: 20),
      maxAttempts: 3,
      getStatus: () => TerminalConnectionStatus.connected,
      isSessionAlive: () => true,
      closeSessionForReconnect: () async {},
      markReconnectDisconnected: () {},
      connect: () async {},
      writeTerminal: (_) {},
      onNotifyListeners: () {},
      onRehome: () => rehomes += 1,
      onAppPaused: () {},
      onResumeAliveSession: ({required bool isActive}) {},
      onPrepareResumeReconnect: () {},
    );

    coordinator.attachConnectivity(FakeRoamingTerminalSession());
    connectivity.emit();
    await Future<void>.delayed(Duration.zero);
    expect(rehomes, 1);

    await coordinator.detachConnectivity();
    connectivity.emit();
    await Future<void>.delayed(Duration.zero);
    expect(rehomes, 1);

    coordinator.dispose();
  });
}

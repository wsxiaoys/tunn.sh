import 'dart:async';

import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/presentation/trusted_keys_page.dart';
import 'package:flutter/material.dart';
import 'package:flutter_test/flutter_test.dart';

/// A verifier whose `removeTrustedKey` waits on a test-controlled completer,
/// so a test can observe the page while the secure-storage delete is pending.
class _GatedVerifier implements HostKeyVerifier {
  _GatedVerifier(this.records);

  final List<HostKeyRecord> records;
  final List<String> removed = <String>[];
  Completer<void>? removeGate;

  @override
  Future<List<HostKeyRecord>> loadTrustedKeys() async => List.of(records);

  @override
  Future<void> saveTrustedKeys(List<HostKeyRecord> records) async {}

  @override
  Future<void> removeTrustedKey(String host, int port) async {
    removed.add('$host:$port');
    final gate = removeGate;
    if (gate != null) {
      await gate.future;
    }
    records.removeWhere((r) => r.host == host && r.port == port);
  }

  @override
  Future<bool> verify({
    required String host,
    required int port,
    required String type,
    required String fingerprint,
  }) async => false;
}

HostKeyRecord _record(String host) => HostKeyRecord(
  host: host,
  port: 22,
  type: 'ssh-ed25519',
  fingerprint: 'SHA256:$host',
  trustedAt: DateTime.utc(2026),
);

void main() {
  Future<void> pumpPage(WidgetTester tester, HostKeyVerifier verifier) async {
    await tester.pumpWidget(
      MaterialApp(home: TrustedKeysPage(verifier: verifier)),
    );
    await tester.pumpAndSettle();
  }

  /// Forgets the [index]-th tile (tiles are sorted by host).
  Future<void> forget(WidgetTester tester, int index) async {
    await tester.tap(find.byTooltip('Forget').at(index));
    await tester.pumpAndSettle();
    await tester.tap(find.widgetWithText(FilledButton, 'Forget'));
    await tester.pump();
  }

  testWidgets('forgetting a key drops its tile at once, with no spinner', (
    tester,
  ) async {
    final verifier = _GatedVerifier([_record('alpha'), _record('beta')]);
    verifier.removeGate = Completer<void>();
    await pumpPage(tester, verifier);
    expect(find.text('alpha:22'), findsOneWidget);
    expect(find.text('beta:22'), findsOneWidget);

    await forget(tester, 0);

    // The storage delete is still pending; the list is already updated and
    // never collapsed into a full-page spinner.
    expect(verifier.removed, ['alpha:22']);
    expect(find.text('alpha:22'), findsNothing);
    expect(find.text('beta:22'), findsOneWidget);
    expect(find.byType(CircularProgressIndicator), findsNothing);

    verifier.removeGate!.complete();
    await tester.pump();
    expect(find.byType(CircularProgressIndicator), findsNothing);
    await tester.pumpAndSettle();
    expect(find.text('alpha:22'), findsNothing);
    expect(find.text('beta:22'), findsOneWidget);
  });

  testWidgets('a failed delete puts the tile back and says so', (
    tester,
  ) async {
    final verifier = _GatedVerifier([
      _record('alpha'),
      _record('beta'),
      _record('gamma'),
    ]);
    verifier.removeGate = Completer<void>();
    await pumpPage(tester, verifier);

    await forget(tester, 1);
    expect(find.text('beta:22'), findsNothing);

    verifier.removeGate!.completeError(StateError('keychain locked'));
    await tester.pump();
    await tester.pump();

    expect(find.text('beta:22'), findsOneWidget);
    expect(find.textContaining('Could not forget beta:22'), findsOneWidget);
    // Back in its original slot, between alpha and gamma.
    final alpha = tester.getTopLeft(find.text('alpha:22')).dy;
    final beta = tester.getTopLeft(find.text('beta:22')).dy;
    final gamma = tester.getTopLeft(find.text('gamma:22')).dy;
    expect(alpha < beta && beta < gamma, isTrue);
  });
}

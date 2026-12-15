import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/bastion_ssh_socket.dart';

import '../../support/core_doubles.dart';

void main() {
  test('forwards traffic through the tunnel socket', () async {
    final tunnel = FakeSshSocket();
    final bastion = BastionSshSocket(tunnel: tunnel, closeBastion: () {});

    bastion.sink.add([1, 2, 3]);
    expect(tunnel.written, [
      [1, 2, 3],
    ]);

    final received = bastion.stream.first;
    tunnel.receive([4, 5, 6]);
    expect(await received, [4, 5, 6]);
    expect(bastion.done, tunnel.done);

    await bastion.close();
    expect(tunnel.closed, isTrue);
  });

  test('closing the tunnel also closes the bastion connection', () async {
    final tunnel = FakeSshSocket();
    var bastionClosed = false;
    final bastion = BastionSshSocket(
      tunnel: tunnel,
      closeBastion: () => bastionClosed = true,
    );

    await bastion.close();

    expect(tunnel.closed, isTrue);
    expect(bastionClosed, isTrue);
  });

  test('destroying the tunnel also closes the bastion connection', () {
    final tunnel = FakeSshSocket();
    var bastionClosed = false;
    final bastion = BastionSshSocket(
      tunnel: tunnel,
      closeBastion: () => bastionClosed = true,
    );

    bastion.destroy();

    expect(tunnel.destroyed, isTrue);
    expect(bastionClosed, isTrue);
  });

  test('close times out and destroys a stuck tunnel', () async {
    final tunnel = FakeSshSocket()..completeClose = false;
    var bastionClosed = false;
    final bastion = BastionSshSocket(
      tunnel: tunnel,
      closeBastion: () => bastionClosed = true,
      closeTimeout: const Duration(milliseconds: 20),
    );

    await bastion.close();

    expect(tunnel.destroyed, isTrue);
    expect(bastionClosed, isTrue);
  });

  test('close and destroy are idempotent', () async {
    final tunnel = FakeSshSocket();
    var bastionCloseCount = 0;
    final bastion = BastionSshSocket(
      tunnel: tunnel,
      closeBastion: () => bastionCloseCount += 1,
    );

    await bastion.close();
    await bastion.close();
    bastion.destroy();

    expect(bastionCloseCount, 1);
  });
}

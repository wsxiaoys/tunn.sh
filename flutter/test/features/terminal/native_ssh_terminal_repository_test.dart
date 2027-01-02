import 'dart:async';
import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/features/room/data/native_dial_probe.dart';
import 'package:tunn_app/features/sftp/data/native_ssh_sftp_repository.dart';
import 'package:tunn_app/features/terminal/data/native_ssh_terminal_repository.dart';
import 'package:tunn_app/features/terminal/domain/term_state.dart';

import '../../support/core_doubles.dart';
import '../../support/test_ssh_key.dart';

void main() {
  const nodeTarget = RoomTarget(
    id: 'node-1',
    name: 'gpu',
    host: 'gpu.tunn',
    port: 22,
    privateKey: testEd25519PrivateKeyPem,
    relayHost: 'relay.example.com',
    relayPort: 2222,
    relayHostKey: testEd25519PublicKeyOpenSsh,
    hostKey: testEd25519PublicKeyOpenSsh,
    roomId: 'calm-otter-42',
  );

  group('NativeSshTerminalRepository & NativeSshTerminalSession', () {
    test(
      'connects terminal session, buffers early stdout, updates tunnelRoute, and supports send/resize/rehome/unixHttp/ptyRequest/openSftp/close',
      () async {
        late ReceivePort sessionPort;
        final portsByNativeId = <int, ReceivePort>{};
        var portCount = 0;

        String encodeHttpReply(int status, Object body) => jsonEncode({
          'status': status,
          'body_b64': base64Encode(utf8.encode(jsonEncode(body))),
          'content_type': 'application/json',
        });

        final backend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              sessionPort.sendPort.send(
                '{"event":"status","state":"ready","route":"direct","rtt_ms":9,"link":"up"}',
              );
              sessionPort.sendPort.send(
                '{"event":"ready","initial_tab_accepted":true}',
              );
              // Push early PTY banner before stdout listener attaches.
              sessionPort.sendPort.send(
                Uint8List.fromList(utf8.encode('welcome\r\n')),
              );
            });
            return '{"id":101}';
          },
          onUnixHttp: (sessId, req, dartPort, dartApi) {
            final targetPort = portsByNativeId[dartPort]!;
            final path = req['path']! as String;
            scheduleMicrotask(() {
              if (path == '/ext/app/v1/muxer/tabs') {
                targetPort.sendPort.send(
                  encodeHttpReply(200, {
                    'muxer': 'hc',
                    'home': '/home/dev',
                    'tabs': [
                      {
                        'id': 'tab-7',
                        'title': 'shell',
                        'cwd': '/home/dev/app',
                        'active': true,
                      },
                    ],
                  }),
                );
              } else if (path == '/v1/status') {
                targetPort.sendPort.send(
                  encodeHttpReply(200, {
                    'stats': {'cpu': 12, 'mem': 34, 'disk': 56},
                    'extensions': {
                      'app': {'transport': 'yamux'},
                    },
                  }),
                );
              } else if (path.startsWith('/ext/app/v1/git/status')) {
                targetPort.sendPort.send(
                  encodeHttpReply(200, {
                    'is_repo': true,
                    'git_available': true,
                    'repo': '/home/dev/app',
                    'branch': {'name': 'main'},
                    'changes': <Object?>[],
                  }),
                );
              }
            });
            return '{"ok":true}';
          },
          onPtyRequest: (sessId, req, dartPort, dartApi) {
            final targetPort = portsByNativeId[dartPort]!;
            scheduleMicrotask(() {
              targetPort.sendPort.send('{"ok":true}');
            });
            return '{"ok":true}';
          },
          onSftpOpen: (sessId) => '{"sftp_id":88}',
        );

        final sftpRepo = NativeSshSftpRepository(backend, dartApi: nullptr);
        final termRepo = NativeSshTerminalRepository(
          backend,
          openSharedSftp: sftpRepo.openShared,
          dartApi: nullptr,
          createReceivePort: () {
            portCount += 1;
            final p = ReceivePort();
            portsByNativeId[p.sendPort.nativePort] = p;
            if (portCount == 1) {
              sessionPort = p;
            }
            return p;
          },
        );

        final session =
            await termRepo.connect(
                  nodeTarget,
                  columns: 100,
                  rows: 32,
                  initialTabId: 'tab-7',
                  keepSize: true,
                )
                as NativeSshTerminalSession;

        expect(session.isAlive, isTrue);
        expect(session.initialTabAccepted, isTrue);
        expect(session.tunnelRoute.value?.kind, 'direct');
        expect(session.tunnelRoute.value?.rtt, const Duration(milliseconds: 9));

        final connectReq = backend.connectCalls.single.request;
        expect(connectReq['mode'], 'terminal');
        expect(connectReq['cols'], 100);
        expect(connectReq['rows'], 32);
        expect(connectReq['initial_tab'], 'tab-7');
        expect(connectReq['keep_size'], isTrue);
        expect(connectReq['host_keys'], [testEd25519PublicKeyOpenSsh]);

        // Early stdout chunk buffered before listener attaches.
        final firstChunk = await session.stdout.first.timeout(
          const Duration(seconds: 2),
        );
        expect(utf8.decode(firstChunk), 'welcome\r\n');

        await session.send(utf8.encode('ls\n'));
        expect(utf8.decode(backend.writes.single.data), 'ls\n');

        session.resize(120, 40, 960, 640);
        expect(backend.resizes.single, (
          sessionId: 101,
          cols: 120,
          rows: 40,
          pxW: 960,
          pxH: 640,
        ));

        await session.rehome();
        expect(backend.probes, [101]);

        // daemon.sock HTTP control plane works end-to-end via NodeDaemonHttpClient.
        final state = await session.fetchState();
        expect(state, isA<TermState>());
        expect(state!.cwd, '/home/dev/app');
        expect(state.tabs.single.cwd, '~/app');
        expect(state.stats?.cpu, 12);

        final gitStatus = await session.fetchGitStatus('/home/dev/app');
        expect(gitStatus?.isRepo, isTrue);
        expect(gitStatus?.branch?.name, 'main');

        await session.focus();
        expect(backend.ptyRequestCalls.single.request['name'], 'focus@tunn.sh');

        // Shared SFTP opens and closes without closing terminal session 101.
        final sharedSftp = await session.openSftp();
        await sharedSftp.close();
        expect(backend.sftpOpens, [101]);
        expect(backend.sftpCloses, [88]);
        expect(backend.closes, isEmpty);

        await session.close();
        expect(session.isAlive, isFalse);
        expect(backend.closes, [101]);
      },
    );

    test(
      'invokes onStatusRoute before ready completes on pre-ready route transitions',
      () async {
        late ReceivePort sessionPort;
        final observed = <String>[];

        final backend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              sessionPort.sendPort.send(
                '{"event":"status","state":"ready","route":"relay","rtt_ms":240,"link":"up"}',
              );
              sessionPort.sendPort.send(
                '{"event":"status","state":"ready","route":"direct-wan","rtt_ms":120,"link":"up"}',
              );
              sessionPort.sendPort.send(
                '{"event":"ready","initial_tab_accepted":true}',
              );
            });
            return '{"id":102}';
          },
        );

        final termRepo = NativeSshTerminalRepository(
          backend,
          dartApi: nullptr,
          createReceivePort: () {
            sessionPort = ReceivePort();
            return sessionPort;
          },
          onStatusRoute: (route) => observed.add(route.kind),
        );

        final session =
            await termRepo.connect(nodeTarget, columns: 80, rows: 24)
                as NativeSshTerminalSession;

        expect(observed, [TunnelRouteKind.relay, TunnelRouteKind.directWan]);
        expect(session.tunnelRoute.value?.kind, TunnelRouteKind.directWan);
        await session.close();
      },
    );

    test(
      'fails closed when backend is null, key is empty, or remote closes with host_key_mismatch',
      () async {
        final unavailable = NativeSshTerminalRepository(null);
        await expectLater(
          unavailable.connect(nodeTarget, columns: 80, rows: 24),
          throwsA(isA<AppFailure>()),
        );

        final emptyKeyBackend = FakeTunnSshBackend();
        final repoEmptyKey = NativeSshTerminalRepository(
          emptyKeyBackend,
          dartApi: nullptr,
        );
        await expectLater(
          repoEmptyKey.connect(
            nodeTarget.copyWith(privateKey: ''),
            columns: 80,
            rows: 24,
          ),
          throwsA(isA<AppFailure>()),
        );
        expect(emptyKeyBackend.connectCalls, isEmpty);

        late ReceivePort port;
        final mismatchBackend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(() {
              port.sendPort.send(
                '{"event":"closed","code":"host_key_mismatch","error":"ssh: host key mismatch (got ssh-ed25519 SHA256:bad)"}',
              );
            });
            return '{"id":55}';
          },
        );
        final repoMismatch = NativeSshTerminalRepository(
          mismatchBackend,
          dartApi: nullptr,
          createReceivePort: () => port = ReceivePort(),
        );
        await expectLater(
          repoMismatch.connect(nodeTarget, columns: 80, rows: 24),
          throwsA(
            isA<AppFailure>().having(
              (e) => '${e.cause}',
              'cause',
              contains('host key mismatch'),
            ),
          ),
        );
        expect(mismatchBackend.closes, [55]);
      },
    );

    test(
      'completes session.done with TunnSshException on post-ready TunnSshClosedEvent with error',
      () async {
        for (final entry in [
          (
            payload:
                '{"event":"closed","error":"ssh: unexpected EOF","code":"transport_closed"}',
            expectedCode: 'transport_closed',
            expectedMessage: 'ssh: unexpected EOF',
          ),
          (
            payload: '{"event":"closed","error":"connection reset by peer"}',
            expectedCode: 'transport_closed',
            expectedMessage: 'connection reset by peer',
          ),
        ]) {
          late ReceivePort port;
          final backend = FakeTunnSshBackend(
            onConnect: (req, dartPort, dartApi) {
              scheduleMicrotask(() => port.sendPort.send('{"event":"ready"}'));
              return '{"id":201}';
            },
          );
          final repo = NativeSshTerminalRepository(
            backend,
            dartApi: nullptr,
            createReceivePort: () => port = ReceivePort(),
          );
          final session = await repo.connect(nodeTarget, columns: 80, rows: 24);
          expect(session.isAlive, isTrue);

          final doneExpectation = expectLater(
            session.done,
            throwsA(
              isA<TunnSshException>()
                  .having((e) => e.code, 'code', entry.expectedCode)
                  .having((e) => e.message, 'message', entry.expectedMessage),
            ),
          );

          port.sendPort.send(entry.payload);
          await doneExpectation;
          expect(session.isAlive, isFalse);
          await session.close();
        }
      },
    );

    test(
      'suppresses unhandled Zone error when post-ready TunnSshClosedEvent error arrives before done is listened to, and still delivers it to later listeners',
      () async {
        final uncaught = <Object>[];
        await runZonedGuarded<Future<void>>(() async {
          late ReceivePort port;
          final backend = FakeTunnSshBackend(
            onConnect: (req, dartPort, dartApi) {
              scheduleMicrotask(() => port.sendPort.send('{"event":"ready"}'));
              return '{"id":202}';
            },
          );
          final repo = NativeSshTerminalRepository(
            backend,
            dartApi: nullptr,
            createReceivePort: () => port = ReceivePort(),
          );
          final session = await repo.connect(nodeTarget, columns: 80, rows: 24);

          // Emit mid-session error with nobody awaiting or listening to session.done.
          port.sendPort.send(
            '{"event":"closed","error":"network reset","code":"transport_closed"}',
          );
          await pumpEventQueue();
          expect(session.isAlive, isFalse);

          // A subsequent stream listener on session.done still receives the error.
          final receivedError = Completer<Object>();
          final sub = session.done.asStream().listen(
            (_) {},
            onError: (Object error) {
              if (!receivedError.isCompleted) {
                receivedError.complete(error);
              }
            },
          );
          addTearDown(sub.cancel);

          final error = await receivedError.future.timeout(
            const Duration(seconds: 2),
          );
          expect(
            error,
            isA<TunnSshException>()
                .having((e) => e.code, 'code', 'transport_closed')
                .having((e) => e.message, 'message', 'network reset'),
          );
          await session.close();
        }, (error, _) => uncaught.add(error));
        expect(uncaught, isEmpty);
      },
    );

    test(
      'completes session.done cleanly on post-ready TunnSshClosedEvent without error and on local session.close()',
      () async {
        // Clean remote shell exit (no error).
        late ReceivePort cleanPort;
        final cleanBackend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(
              () => cleanPort.sendPort.send('{"event":"ready"}'),
            );
            return '{"id":203}';
          },
        );
        final cleanRepo = NativeSshTerminalRepository(
          cleanBackend,
          dartApi: nullptr,
          createReceivePort: () => cleanPort = ReceivePort(),
        );
        final cleanSession = await cleanRepo.connect(
          nodeTarget,
          columns: 80,
          rows: 24,
        );
        cleanPort.sendPort.send('{"event":"closed"}');
        await cleanSession.done.timeout(const Duration(seconds: 2));
        expect(cleanSession.isAlive, isFalse);
        await cleanSession.close();

        // Local user-initiated session.close() completes cleanly even if
        // backend.close triggers a closed event carrying an error.
        late ReceivePort localPort;
        final localBackend = FakeTunnSshBackend(
          onConnect: (req, dartPort, dartApi) {
            scheduleMicrotask(
              () => localPort.sendPort.send('{"event":"ready"}'),
            );
            return '{"id":204}';
          },
          onClose: (_) {
            localPort.sendPort.send(
              '{"event":"closed","error":"local close","code":"transport_closed"}',
            );
          },
        );
        final localRepo = NativeSshTerminalRepository(
          localBackend,
          dartApi: nullptr,
          createReceivePort: () => localPort = ReceivePort(),
        );
        final localSession = await localRepo.connect(
          nodeTarget,
          columns: 80,
          rows: 24,
        );
        await localSession.close();
        await localSession.done.timeout(const Duration(seconds: 2));
        expect(localSession.isAlive, isFalse);
      },
    );
  });

  group('NativeDialProbe', () {
    test(
      'uses mode=probe, updates route on status events, and records closeError',
      () async {
        late ReceivePort port;
        final backend = FakeTunnSshBackend(connectReply: '{"id":909}');
        final probe = NativeDialProbe(
          backend,
          dartApi: nullptr,
          createReceivePort: () => port = ReceivePort(),
        );

        final session = await probe.connect(
          relayHost: 'relay.example.com',
          relayPort: 2222,
          targetNode: 'gpu',
          keyPem: testEd25519PrivateKeyPem,
          relayHostKey: testEd25519PublicKeyOpenSsh,
          timeout: const Duration(seconds: 10),
        );

        final req = backend.connectCalls.single.request;
        expect(req['mode'], 'probe');
        expect(req['relay'], 'relay.example.com:2222');
        expect(req['target'], 'gpu.tunn');
        expect(req['timeout_ms'], 10000);

        port.sendPort.send(
          '{"event":"status","state":"ready","route":"peer-relay","rtt_ms":21,"amp":true,"link":"up"}',
        );
        await pumpEventQueue();
        expect(session.route?.value?.kind, 'peer-relay');
        expect(session.route?.value?.amp, isTrue);

        port.sendPort.send(
          '{"event":"closed","code":"transport_closed","error":"peer disconnected"}',
        );
        await session.done.timeout(const Duration(seconds: 2));
        expect(session.closeError, 'peer disconnected');

        await session.close();
        expect(backend.closes, [909]);
      },
    );
  });
}

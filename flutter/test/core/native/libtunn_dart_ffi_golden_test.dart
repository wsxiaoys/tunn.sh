import 'dart:convert';
import 'dart:ffi';
import 'dart:isolate';
import 'dart:typed_data';

import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/agent_status.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/tunnel_route.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/native/tunn_relay_exec.dart';
import 'package:tunn_app/core/platform/network_bridge.g.dart';
import 'package:tunn_app/core/ssh/ssh_error_formatter.dart';
import 'package:tunn_app/core/ssh/tunn_ssh_protocol.dart';
import 'package:tunn_app/features/browser/data/tunn_socks_proxy.dart';
import 'package:tunn_app/features/room/data/native_room_client.dart';
import 'package:tunn_app/features/room/data/native_room_watch.dart';
import 'package:tunn_app/features/room/data/native_ssh_key_service.dart';
import 'package:tunn_app/features/room/data/pairing_client.dart';
import 'package:tunn_app/features/room/data/room_agents_codec.dart';
import 'package:tunn_app/features/room/domain/pairing_client.dart';
import 'package:tunn_app/features/room/domain/pairing_link.dart';
import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';
import 'package:tunn_app/features/sftp/data/native_ssh_sftp_repository.dart';
import 'package:tunn_app/features/sftp/domain/sftp_entry.dart';
import 'package:tunn_app/features/terminal/data/native_network_connectivity.dart';

import '../../support/core_doubles.dart';
import '../../support/golden_vectors.dart';

class _WatchStartFakeBackend implements TunnDialBackend {
  _WatchStartFakeBackend(this.watchStartReply);

  final String watchStartReply;
  String? stoppedWatchId;

  @override
  String roomWatchStart({
    required String relay,
    required String keyPem,
    required String relayHostKey,
    required int port,
    required Pointer<Void> dartApi,
  }) => watchStartReply;

  @override
  void roomWatchStop(String id) {
    stoppedWatchId = id;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

class _PairStartFakeBackend implements TunnDialBackend {
  _PairStartFakeBackend(this.startReply);

  final String startReply;
  String? stoppedPairId;

  @override
  String pairStart({
    required String link,
    required String keyPem,
    required String label,
    required int port,
    required Pointer<Void> dartApi,
  }) => startReply;

  @override
  void pairStop(String id) {
    stoppedPairId = id;
  }

  @override
  dynamic noSuchMethod(Invocation invocation) => super.noSuchMethod(invocation);
}

List<Map<String, Object?>> _rows(Map<String, Object?> doc, String key) =>
    (doc[key]! as List<Object?>)
        .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
        .toList();

void main() {
  final doc = loadGoldenContractDoc('libtunn_dart_ffi');

  group('libtunn_dart_ffi.json contract vectors', () {
    test('envelope metadata matches', () {
      expect(doc['version'], 1);
      expect(doc['contract'], 'libtunn_dart_ffi');
    });

    test('ssh_connect_request matches TunnSshConnectRequest wire schema', () {
      final want = (doc['ssh_connect_request']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final req = TunnSshConnectRequest(
        mode: want['mode']! as String,
        relay: want['relay']! as String,
        target: want['target']! as String,
        port: want['port']! as String,
        keySpec: want['key_spec']! as String,
        relayHostKey: want['relay_host_key']! as String,
        hostKeys: (want['host_keys']! as List<Object?>).cast<String>(),
        room: want['room']! as String,
        timeoutMs: want['timeout_ms']! as int,
        cols: want['cols']! as int,
        rows: want['rows']! as int,
        initialTab: want['initial_tab']! as String,
        keepSize: want['keep_size']! as bool,
      );
      expect(req.toJson(), want);
    });

    test('ssh_connect replies match parseTunnSshConnect', () {
      final rows = _rows(doc, 'ssh_connect');
      expect(rows.length, greaterThanOrEqualTo(2));
      for (final row in rows) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final raw = jsonEncode(wire);
        if (expectOk) {
          expect(
            parseTunnSshConnect(raw),
            wire['id'],
            reason: 'ssh_connect/$name',
          );
        } else {
          expect(
            () => parseTunnSshConnect(raw),
            throwsA(
              isA<TunnSshException>()
                  .having((e) => e.code, 'code', wire['code'])
                  .having((e) => e.message, 'message', wire['error']),
            ),
            reason: 'ssh_connect/$name',
          );
        }
      }
    });

    test('ssh_events match parseTunnSshEvent', () {
      final rows = _rows(doc, 'ssh_events');
      expect(rows.length, greaterThanOrEqualTo(8));
      for (final row in rows) {
        final name = row['name']! as String;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final ev = parseTunnSshEvent(jsonEncode(wire));
        expect(ev, isNotNull, reason: 'ssh_events/$name');
        switch (name) {
          case 'status_ready_direct':
            final route = (ev! as TunnSshStatusEvent).route!;
            expect(route.kind, 'direct');
            expect(route.rtt, const Duration(milliseconds: 12));
            expect(route.link, TunnelLink.up);
          case 'ready_terminal':
            final r = ev! as TunnSshReadyEvent;
            expect(r.initialTabAccepted, isTrue);
            expect(r.sftpId, isNull);
          case 'ready_sftp':
            final r = ev! as TunnSshReadyEvent;
            expect(r.sftpId, 7);
          case 'ready_probe':
            expect(ev, isA<TunnSshReadyEvent>());
          case 'stderr_chunk':
            expect(utf8.decode((ev! as TunnSshStderrEvent).bytes), 'warning\n');
          case 'closed_clean':
            final c = ev! as TunnSshClosedEvent;
            expect(c.error, isNull);
            expect(c.code, isNull);
          case 'closed_host_key_mismatch':
            final c = ev! as TunnSshClosedEvent;
            expect(c.code, 'host_key_mismatch');
            expect(c.error, wire['error']);
          case 'closed_timeout':
            final c = ev! as TunnSshClosedEvent;
            expect(c.code, 'timeout');
            expect(c.error, wire['error']);
          default:
            fail('unhandled ssh_events case: $name');
        }
      }
    });

    test(
      'ssh_sftp_op_requests and ssh_sftp_transfer_request match typed encoders',
      () {
        final opRows = _rows(doc, 'ssh_sftp_op_requests');
        expect(opRows, hasLength(7));
        for (final row in opRows) {
          final name = row['name']! as String;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final TunnSshSftpOpRequest req = switch (name) {
            'list' => TunnSshSftpOpRequest.list(wire['path']! as String),
            'stat' => TunnSshSftpOpRequest.stat(wire['path']! as String),
            'resolve' => TunnSshSftpOpRequest.resolve(wire['path']! as String),
            'read' => TunnSshSftpOpRequest.read(
              wire['path']! as String,
              maxBytes: wire['max_bytes'] as int?,
            ),
            'mkdir' => TunnSshSftpOpRequest.mkdir(wire['path']! as String),
            'rename' => TunnSshSftpOpRequest.rename(
              from: wire['from']! as String,
              to: wire['to']! as String,
            ),
            'delete_dir' => TunnSshSftpOpRequest.delete(
              wire['path']! as String,
              isDir: wire['is_dir']! as bool,
            ),
            _ => fail('unhandled ssh_sftp_op_requests case: $name'),
          };
          expect(req.toJson(), wire, reason: 'ssh_sftp_op_requests/$name');
          expect(
            jsonDecode(req.toJsonString()),
            wire,
            reason: 'ssh_sftp_op_requests/$name json',
          );
        }
        expect(const TunnSshSftpOpRequest.read('/home/dev/notes.md').toJson(), {
          'op': 'read',
          'path': '/home/dev/notes.md',
        });

        final transferRows = _rows(doc, 'ssh_sftp_transfer_request');
        expect(transferRows, hasLength(2));
        for (final row in transferRows) {
          final name = row['name']! as String;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final TunnSshSftpTransferRequest req = switch (name) {
            'download_to_file' => TunnSshSftpTransferRequest.downloadToFile(
              remotePath: wire['remote_path']! as String,
              localPath: wire['local_path']! as String,
              maxBytes: wire['max_bytes'] as int?,
            ),
            'upload_from_file' => TunnSshSftpTransferRequest.uploadFromFile(
              remotePath: wire['remote_path']! as String,
              localPath: wire['local_path']! as String,
            ),
            _ => fail('unhandled ssh_sftp_transfer_request case: $name'),
          };
          expect(req.toJson(), wire, reason: 'ssh_sftp_transfer_request/$name');
          expect(
            jsonDecode(req.toJsonString()),
            wire,
            reason: 'ssh_sftp_transfer_request/$name json',
          );
        }
        expect(
          const TunnSshSftpTransferRequest.downloadToFile(
            remotePath: '/home/dev/report.pdf',
            localPath: '/tmp/cache/report.pdf',
          ).toJson(),
          {
            'op': 'download_to_file',
            'remote_path': '/home/dev/report.pdf',
            'local_path': '/tmp/cache/report.pdf',
          },
        );
      },
    );

    test(
      'ssh_unix_http_* and ssh_pty_request_* match request builders and parsers',
      () {
        final httpReqWire =
            (doc['ssh_unix_http_request']! as Map<Object?, Object?>)
                .cast<String, Object?>();
        final httpReq = TunnSshUnixHttpRequest(
          socket: httpReqWire['socket']! as String,
          method: httpReqWire['method']! as String,
          path: httpReqWire['path']! as String,
          bodyB64: httpReqWire['body_b64']! as String,
          contentType: httpReqWire['content_type']! as String,
          timeoutMs: httpReqWire['timeout_ms']! as int,
          maxResponseBytes: httpReqWire['max_response_bytes']! as int,
        );
        expect(httpReq.toJson(), httpReqWire);
        expect(jsonDecode(httpReq.toJsonString()), httpReqWire);

        for (final row in _rows(doc, 'ssh_unix_http_start')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(() => parseTunnSshUnixHttpStart(raw), returnsNormally);
          } else {
            expect(
              () => parseTunnSshUnixHttpStart(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }

        for (final row in _rows(doc, 'ssh_unix_http_reply')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            final parsed = parseTunnSshUnixHttpReply(raw);
            expect(parsed.status, wire['status']);
            expect(base64Encode(parsed.body), wire['body_b64']);
            expect(parsed.contentType, wire['content_type']);
          } else {
            expect(
              () => parseTunnSshUnixHttpReply(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }

        final ptyReqWire = (doc['ssh_pty_request']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final ptyReq = TunnSshPtyRequest.select(
          'tab-1',
          timeoutMs: ptyReqWire['timeout_ms']! as int,
        );
        expect(ptyReq.toJson(), ptyReqWire);
        expect(jsonDecode(ptyReq.toJsonString()), ptyReqWire);

        for (final row in _rows(doc, 'ssh_pty_request_start')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(() => parseTunnSshPtyRequestStart(raw), returnsNormally);
          } else {
            expect(
              () => parseTunnSshPtyRequestStart(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }

        for (final row in _rows(doc, 'ssh_pty_request_reply')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            final parsed = parseTunnSshPtyRequestReply(raw);
            expect(parsed.ok, isTrue);
            expect(parsed.accepted, wire['accepted']);
          } else {
            expect(
              () => parseTunnSshPtyRequestReply(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }
      },
    );

    test(
      'ssh_sftp_open, ssh_sftp_op_replies, and ssh_sftp_transfer match parsers',
      () {
        for (final row in _rows(doc, 'ssh_sftp_open')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(parseTunnSshSftpOpen(raw), wire['sftp_id']);
          } else {
            expect(
              () => parseTunnSshSftpOpen(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }

        for (final row in _rows(doc, 'ssh_sftp_op_replies')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            final parsed = parseTunnSshSftpOp(raw);
            if (name == 'list_ok') {
              final entries = (parsed['entries']! as List<Object?>)
                  .map((e) => NativeSshSftpSession.parseSftpEntry(e! as Map))
                  .toList();
              expect(entries, hasLength(2));
              expect(entries[0].kind, SftpEntryKind.directory);
              expect(entries[0].permissions, 0x1ed); // 0755
              expect(entries[1].kind, SftpEntryKind.file);
              expect(entries[1].permissions, 0x1a4); // 0644
            } else if (name == 'stat_ok') {
              final entry = NativeSshSftpSession.parseSftpEntry(
                parsed['entry']! as Map,
              );
              expect(entry.name, 'notes.md');
              expect(entry.size, 12);
            }
          } else {
            expect(
              () => parseTunnSshSftpOp(raw),
              throwsA(
                isA<TunnSshException>()
                    .having((e) => e.code, 'code', wire['code'])
                    .having((e) => e.bytesRead, 'bytesRead', wire['bytes_read'])
                    .having((e) => e.maxBytes, 'maxBytes', wire['max_bytes']),
              ),
              reason: 'ssh_sftp_op_replies/$name',
            );
          }
        }

        for (final row in _rows(doc, 'ssh_sftp_transfer_start')) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(parseTunnSshSftpTransferStart(raw), wire['transfer_id']);
          } else {
            expect(
              () => parseTunnSshSftpTransferStart(raw),
              throwsA(
                isA<TunnSshException>().having(
                  (e) => e.code,
                  'code',
                  wire['code'],
                ),
              ),
            );
          }
        }

        for (final row in _rows(doc, 'ssh_sftp_transfer_events')) {
          final name = row['name']! as String;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final ev = parseTunnSshSftpTransferEvent(jsonEncode(wire));
          expect(ev, isNotNull, reason: 'ssh_sftp_transfer_events/$name');
          if (name == 'progress') {
            final p = ev! as TunnSshSftpTransferProgressEvent;
            expect(p.bytes, wire['bytes']);
            expect(p.total, wire['total']);
          } else if (name == 'done') {
            expect((ev! as TunnSshSftpTransferDoneEvent).bytes, wire['bytes']);
          } else {
            final e = ev! as TunnSshSftpTransferErrorEvent;
            expect(e.code, wire['code']);
            expect(e.bytesRead, wire['bytes_read']);
            expect(e.maxBytes, wire['max_bytes']);
          }
        }
      },
    );

    test('socks_inputs match encodeSocksNodes and origin list encoding', () {
      final inputs = (doc['socks_inputs']! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final wantNodes = inputs['nodes']! as List<Object?>;
      final firstNode = (wantNodes.first! as Map<Object?, Object?>)
          .cast<String, Object?>();
      final encodedNodes = jsonDecode(
        encodeSocksNodes([
          SocksNode(
            name: firstNode['name']! as String,
            hostKey: firstNode['host_key']! as String,
          ),
        ]),
      );
      expect(encodedNodes, wantNodes);

      final wantOrigins = (inputs['origins']! as List<Object?>).cast<String>();
      expect(jsonDecode(jsonEncode(wantOrigins)), wantOrigins);
    });

    test(
      'socks_start, socks_ack, socks_set_exit, socks_set_exit_route, and socks_reset match parsers',
      () {
        for (final row in _rows(doc, 'socks_start')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(
              parseTunnSocksStart(raw).addr,
              wire['addr'],
              reason: 'socks_start/$name',
            );
          } else {
            expect(
              () => parseTunnSocksStart(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'socks_start/$name',
            );
          }
        }

        for (final row in _rows(doc, 'socks_ack')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(
              () => parseTunnSocksAck(raw),
              returnsNormally,
              reason: 'socks_ack/$name',
            );
          } else {
            expect(
              () => parseTunnSocksAck(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'socks_ack/$name',
            );
          }
        }

        for (final row in _rows(doc, 'socks_set_exit')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(
              parseTunnSocksSetExit(raw),
              wire['status'],
              reason: 'socks_set_exit/$name',
            );
          } else {
            expect(
              () => parseTunnSocksSetExit(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'socks_set_exit/$name',
            );
          }
        }

        for (final row in _rows(doc, 'socks_set_exit_route')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(
              parseTunnSocksSetExitRoute(raw),
              wire['route'],
              reason: 'socks_set_exit_route/$name',
            );
          } else {
            expect(
              () => parseTunnSocksSetExitRoute(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'socks_set_exit_route/$name',
            );
          }
        }

        const current = TunnSocksEndpoint(addr: '127.0.0.1:54321');
        for (final section in const ['socks_reset', 'socks_resume']) {
          for (final row in _rows(doc, section)) {
            final name = row['name']! as String;
            final expectOk = row['expect_ok']! as bool;
            final wire = (row['wire']! as Map<Object?, Object?>)
                .cast<String, Object?>();
            final raw = jsonEncode(wire);
            if (expectOk) {
              expect(
                parseTunnSocksReset(raw, current).addr,
                wire['addr'],
                reason: '$section/$name',
              );
            } else {
              expect(
                () => parseTunnSocksReset(raw, current),
                throwsA(
                  isA<AppFailure>().having(
                    (e) => e.cause,
                    'cause',
                    wire['error'],
                  ),
                ),
                reason: '$section/$name',
              );
            }
          }
        }
      },
    );

    test(
      'room_info_reply, room_watch_start, relay_exec, and relay_reset match Dart parsers',
      () {
        for (final row in _rows(doc, 'room_info_reply')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            final info = parseTunnRoomInfo(raw);
            expect(info.room, 'calm-otter-42', reason: 'room_info_reply/$name');
            expect(info.nodes.map((n) => n.name), ['workstation-a']);
            if (wire.containsKey('relay_host_key')) {
              expect(info.relayHostKey, wire['relay_host_key']);
            } else {
              expect(info.relayHostKey, isEmpty);
            }
          } else {
            expect(
              () => parseTunnRoomInfo(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'room_info_reply/$name',
            );
          }
        }

        const identity = RoomIdentity(
          privateKeyPem: 'TEST-KEY',
          publicKeyOpenSsh: 'ssh-ed25519 AAAA',
          fingerprintSha256: 'SHA256:test',
        );
        const relay = RelayConfig(host: 'tunn.sh');
        for (final row in _rows(doc, 'room_watch_start')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final backend = _WatchStartFakeBackend(jsonEncode(wire));
          final watch = NativeRoomWatch(
            backend,
            dartApi: Pointer<Void>.fromAddress(1),
            createReceivePort: ReceivePort.new,
          );
          final handle = watch.start(relay: relay, identity: identity);
          handle.stop();
          if (expectOk) {
            expect(
              backend.stoppedWatchId,
              wire['id'],
              reason: 'room_watch_start/$name',
            );
          } else {
            expect(
              backend.stoppedWatchId,
              isNull,
              reason: 'room_watch_start/$name',
            );
          }
        }

        for (final row in _rows(doc, 'relay_exec')) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          final raw = jsonEncode(wire);
          if (expectOk) {
            expect(
              parseTunnRelayExec(raw),
              wire['stdout'],
              reason: 'relay_exec/$name',
            );
          } else {
            expect(
              () => parseTunnRelayExec(raw),
              throwsA(
                isA<AppFailure>().having(
                  (e) => e.cause,
                  'cause',
                  wire['error'],
                ),
              ),
              reason: 'relay_exec/$name',
            );
          }
        }

        final resetRows = _rows(doc, 'relay_reset');
        expect(resetRows, hasLength(1));
        final resetWire = (resetRows.first['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        expect(resetWire['ok'], isTrue);
      },
    );

    test(
      'hardware_key_spec matches encodeHardwareKeySpec and P-256 validator',
      () {
        final rows = _rows(doc, 'hardware_key_spec');
        expect(rows.length, greaterThanOrEqualTo(4));
        for (final row in rows) {
          final name = row['name']! as String;
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          if (expectOk) {
            final keyId = wire['hw_key_id']! as String;
            final pub = wire['hw_public_key_openssh']! as String;
            expect(
              jsonDecode(
                encodeHardwareKeySpec(keyId: keyId, publicKeyOpenSsh: pub),
              ),
              wire,
              reason: 'hardware_key_spec/$name',
            );
            expect(
              parseP256OpenSshPublicKeyUncompressed(pub),
              isNotNull,
              reason: 'hardware_key_spec/$name',
            );
          } else if (name == 'error_unknown_field') {
            expect(
              wire.keys,
              isNot(unorderedEquals(['hw_key_id', 'hw_public_key_openssh'])),
            );
          } else if (name == 'error_non_p256_key') {
            expect(
              parseP256OpenSshPublicKeyUncompressed(
                wire['hw_public_key_openssh']! as String,
              ),
              isNull,
              reason: 'hardware_key_spec/$name',
            );
          } else if (name == 'error_empty_key_id') {
            expect((wire['hw_key_id']! as String).trim(), isEmpty);
          }
        }
      },
    );

    test('pair_start and pair_events match NativePairingClient', () async {
      const identity = RoomIdentity(
        privateKeyPem: 'TEST-KEY',
        publicKeyOpenSsh: 'ssh-ed25519 AAAA',
        fingerprintSha256: 'SHA256:test',
      );
      final link = PairingLink.parse('https://app.tunn.sh/#t=abc123');

      for (final row in _rows(doc, 'pair_start')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final backend = _PairStartFakeBackend(jsonEncode(wire));
        final client = NativePairingClient(
          backend,
          dartApi: Pointer<Void>.fromAddress(1),
        );
        final session = client.start(link: link, identity: identity);
        if (expectOk) {
          session.cancel();
          await expectLater(
            session.result,
            throwsA(
              isA<PairingFailure>().having(
                (e) => e.cancelled,
                'cancelled',
                isTrue,
              ),
            ),
            reason: 'pair_start/$name',
          );
          expect(backend.stoppedPairId, wire['id'], reason: 'pair_start/$name');
        } else {
          await expectLater(
            session.result,
            throwsA(
              isA<PairingFailure>()
                  .having((e) => e.cancelled, 'cancelled', isFalse)
                  .having(
                    (e) => e.message.toLowerCase(),
                    'message',
                    (wire['error']! as String).toLowerCase(),
                  ),
            ),
            reason: 'pair_start/$name',
          );
        }
      }

      for (final row in _rows(doc, 'pair_events')) {
        final name = row['name']! as String;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final port = ReceivePort();
        final backend = _PairStartFakeBackend('{"id":"p1"}');
        final client = NativePairingClient(
          backend,
          dartApi: Pointer<Void>.fromAddress(1),
          createReceivePort: () => port,
        );
        String? pendingFp;
        final session = client.start(
          link: link,
          identity: identity,
          onPending: (fp) => pendingFp = fp,
        );
        port.sendPort.send(jsonEncode(wire));

        switch (name) {
          case 'pending':
            await Future<void>.delayed(Duration.zero);
            expect(pendingFp, wire['fingerprint'], reason: 'pair_events/$name');
            session.cancel();
            await expectLater(session.result, throwsA(isA<PairingFailure>()));
          case 'welcome_with_jump':
            final welcome = await session.result;
            expect(welcome.room, 'calm-otter-42');
            expect(welcome.name, 'iphone');
            expect(welcome.jump, 'relay.example.com:2222');
          case 'welcome_without_jump':
            final welcome = await session.result;
            expect(welcome.room, 'calm-otter-42');
            expect(welcome.name, 'iphone');
            expect(welcome.jump, isNull);
          case 'error_with_code':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.code, 'code', 'expired')
                    .having((e) => e.cancelled, 'cancelled', isFalse)
                    .having((e) => e.message, 'message', 'Token expired'),
              ),
            );
          case 'error_plain':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.code, 'code', isNull)
                    .having((e) => e.cancelled, 'cancelled', isFalse)
                    .having((e) => e.message, 'message', 'Dial failed'),
              ),
            );
          case 'error_cancelled':
            await expectLater(
              session.result,
              throwsA(
                isA<PairingFailure>()
                    .having((e) => e.cancelled, 'cancelled', isTrue)
                    .having((e) => e.message, 'message', 'Pairing cancelled.'),
              ),
            );
          default:
            fail('unhandled pair_events case: $name');
        }
      }
    });

    test('ed25519_generate request and replies match NativeSshKeyService', () {
      final wantReq =
          (doc['ed25519_generate_request']! as Map<Object?, Object?>)
              .cast<String, Object?>();
      for (final row in _rows(doc, 'ed25519_generate')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        String? sentRequest;
        final service = NativeSshKeyService((req) {
          sentRequest = req;
          return jsonEncode(wire);
        });
        if (expectOk) {
          final generated = service.generateEd25519(
            comment: wantReq['comment']! as String,
            passphrase: wantReq['passphrase']! as String,
          );
          expect(
            jsonDecode(sentRequest!),
            wantReq,
            reason: 'ed25519_generate/$name',
          );
          expect(generated.privateKeyPem, wire['private_key_pem']);
          expect(
            generated.details.publicKeyOpenSsh,
            wire['public_key_openssh'],
          );
          expect(
            generated.details.fingerprintSha256,
            wire['fingerprint_sha256'],
          );
        } else {
          expect(
            () => service.generateEd25519(comment: 'tunn-ios'),
            throwsA(
              isA<AppFailure>().having((e) => e.cause, 'cause', wire['error']),
            ),
            reason: 'ed25519_generate/$name',
          );
        }
      }
    });

    test(
      'netiface_inputs and netiface_set match NativeNetworkConnectivity encoding',
      () {
        final wantInputs = (doc['netiface_inputs']! as List<Object?>)
            .map((e) => (e! as Map<Object?, Object?>).cast<String, Object?>())
            .toList();
        final snapshot = BridgeNetworkInterfacesSnapshot(
          interfaces: [
            for (final item in wantInputs)
              BridgeNetworkInterface(
                name: item['name']! as String,
                addrs: (item['addrs']! as List<Object?>).cast<String>(),
                isDefault: item['is_default']! as bool,
                isUp: item['is_up']! as bool,
                isLoopback: item['is_loopback']! as bool,
                isPointToPoint: item['is_point_to_point']! as bool,
              ),
          ],
        );
        expect(
          jsonDecode(
            NativeNetworkConnectivity.encodeInterfacesSnapshot(snapshot),
          ),
          wantInputs,
        );

        final rows = _rows(doc, 'netiface_set');
        expect(rows, hasLength(2));
        for (final row in rows) {
          final expectOk = row['expect_ok']! as bool;
          final wire = (row['wire']! as Map<Object?, Object?>)
              .cast<String, Object?>();
          if (expectOk) {
            expect(wire['ok'], isTrue);
          } else {
            expect(wire['error'], isA<String>());
            expect(wire['error']! as String, isNotEmpty);
          }
        }
      },
    );

    test('open_room_agents_blob replies match CryptoRoomAgentsDecoder', () {
      const blob = RoomAgentsBlob(
        ct: 'dGVzdA==',
        sig: 'c2ln',
        keys: {'SHA256:test': 'a2V5'},
      );
      final seed = Uint8List(32);

      for (final row in _rows(doc, 'open_room_agents_blob')) {
        final name = row['name']! as String;
        final expectOk = row['expect_ok']! as bool;
        final wire = (row['wire']! as Map<Object?, Object?>)
            .cast<String, Object?>();
        final decoder = CryptoRoomAgentsDecoder(
          backend: FakeTunnDialBackend(
            '{}',
            openRoomAgentsBlobReply: jsonEncode(wire),
          ),
        );
        final agents = decoder.tryOpenRoomAgentsBlob(
          blob: blob,
          roomId: 'calm-otter-42',
          hostKey: 'ssh-ed25519 AAAA',
          recipientSeed: seed,
        );
        if (!expectOk) {
          expect(agents, isNull, reason: 'open_room_agents_blob/$name');
          continue;
        }
        expect(agents, isNotNull, reason: 'open_room_agents_blob/$name');
        if (name == 'ok_empty') {
          expect(agents, isEmpty);
        } else if (name == 'ok_with_agent') {
          expect(agents, hasLength(1));
          final a = agents!.single;
          expect(a.tab, 't-1');
          expect(a.title, 'Claude');
          expect(a.app, 'claude');
          expect(a.workspace, '/home/dev/app');
          expect(a.workspaceLabel, 'app');
          expect(a.cwd, '~/Projects/app');
          expect(a.cwdLabel, 'app');
          expect(a.state, AgentState.blocked);
          expect(a.kind, AgentBlockedKind.permission);
          expect(a.status.msg, 'Allow command?');
          expect(a.status.prevMsg, isTrue);
          expect(a.status.progress, 45);
          expect(a.since, '2026-12-06T08:01:00Z');
          expect(a.snippet, 'line 1\nline 2');
        } else {
          fail('unhandled open_room_agents_blob case: $name');
        }
      }
    });
  });
}

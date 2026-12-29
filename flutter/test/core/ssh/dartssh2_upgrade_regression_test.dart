import 'dart:async';
import 'dart:convert';
import 'dart:io';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter_test/flutter_test.dart';
import 'package:tunn_app/core/ssh/ssh_client_factory.dart';
import 'package:tunn_app/core/ssh/tcp_ssh_socket.dart';

import '../../support/test_ssh_key.dart';

// POSIX / IANA socket option constants for TCP_NODELAY (Linux, macOS, Windows).
const int _ipprotoTcp = 6;
const int _tcpNoDelayOpt = 1;

void main() {
  group('dartssh2_conduit upgrade regressions', () {
    test(
      'SSHAlgorithms defaults prefer mlkem768x25519-sha256 and advertise it first in KEXINIT',
      () async {
        const defaults = SSHAlgorithms();
        final kexNames = defaults.kex.map((k) => k.name).toList();
        expect(kexNames, contains('mlkem768x25519-sha256'));
        expect(kexNames.first, 'mlkem768x25519-sha256');

        // Also confirm the wire SSH_MSG_KEXINIT packet advertises it first.
        final socket = _InMemorySshSocket();
        final transport = SSHTransport(socket);
        addTearDown(() async {
          transport.close();
          await socket.close();
        });

        final wireKexInit = await _readFirstWireKexInit(socket);
        final advertisedKex = _parseKexInitAlgorithms(wireKexInit).first;
        expect(advertisedKex, isNotEmpty);
        expect(advertisedKex.first, 'mlkem768x25519-sha256');
      },
    );

    test(
      'AES-128-GCM end-to-end handshake, verifySshHostKey, all payload lengths 1..48, and rekey succeed',
      () async {
        final socket = _InMemorySshSocket();
        final peer = _AeadTestSshPeer(socket);
        final received = <Uint8List>[];
        final ready = Completer<void>();
        final verifiedHostKeys = <(String, Uint8List)>[];

        final transport = SSHTransport(
          socket,
          algorithms: const SSHAlgorithms(
            kex: [SSHKexType.dh14Sha256],
            hostkey: [SSHHostkeyType.ed25519],
            cipher: [SSHCipherType.aes128gcm],
          ),
          onVerifyHostKey: (type, fingerprint) {
            verifiedHostKeys.add((type, fingerprint));
            return verifySshHostKey(
              testEd25519PublicKeyOpenSsh,
              type,
              fingerprint,
            );
          },
          onReady: () {
            if (!ready.isCompleted) {
              ready.complete();
            }
          },
          onPacket: received.add,
        );
        addTearDown(() async {
          transport.close();
          await peer.close();
          await socket.close();
        });

        await ready.future.timeout(const Duration(seconds: 5));
        await peer.waitForClientNewKeys().timeout(const Duration(seconds: 5));

        expect(verifiedHostKeys, hasLength(1));
        expect(verifiedHostKeys.single.$1, 'ssh-ed25519');

        // Sweep payload lengths 1..48 (RFC 5647 AEAD alignment: length 11 has
        // 4 bytes of padding, which pre-b7f257ba rejects as Invalid padding length).
        final batch1 = <Uint8List>[
          for (var len = 1; len <= 48; len++)
            Uint8List.fromList([250, ...List<int>.filled(len - 1, len)]),
        ];
        for (final payload in batch1) {
          peer.sendPacket(payload);
        }
        await _pumpUntil(() => received.length == batch1.length || transport.isClosed);

        // If transport closed with an error (e.g. Invalid padding length), surface it.
        if (transport.isClosed) {
          await transport.done;
        }
        expect(received, batch1);

        // Perform an encrypted rekey over AES-128-GCM and sweep lengths 1..48 again.
        received.clear();
        await peer.rekey().timeout(const Duration(seconds: 5));

        final batch2 = <Uint8List>[
          for (var len = 1; len <= 48; len++)
            Uint8List.fromList([251, ...List<int>.filled(len - 1, (len * 3) & 0xff)]),
        ];
        for (final payload in batch2) {
          peer.sendPacket(payload);
        }
        await _pumpUntil(() => received.length == batch2.length || transport.isClosed);

        if (transport.isClosed) {
          await transport.done;
        }
        expect(received, batch2);
      },
    );
  });

  group('TcpSshSocket TCP_NODELAY', () {
    test('enables SocketOption.tcpNoDelay on connected TCP sockets', () async {
      final server = await ServerSocket.bind(InternetAddress.loopbackIPv4, 0);
      addTearDown(server.close);
      final serverSub = server.listen((client) {
        addTearDown(client.destroy);
      });
      addTearDown(serverSub.cancel);

      final socket = await TcpSshSocket.connect('127.0.0.1', server.port);
      addTearDown(socket.destroy);

      final raw = socket.getRawOptionForTesting(
        RawSocketOption(_ipprotoTcp, _tcpNoDelayOpt, Uint8List(4)),
      );
      final enabled = ByteData.sublistView(raw).getInt32(0, Endian.host) != 0;
      expect(enabled, isTrue, reason: 'Expected TCP_NODELAY to be enabled');
    });
  });
}

Future<void> _pumpUntil(
  bool Function() predicate, {
  Duration timeout = const Duration(seconds: 5),
}) async {
  final deadline = DateTime.now().add(timeout);
  while (!predicate()) {
    if (DateTime.now().isAfter(deadline)) {
      break;
    }
    await Future<void>.delayed(const Duration(milliseconds: 5));
  }
}

/// Captures the client's initial cleartext SSH_MSG_KEXINIT payload from [socket].
Future<Uint8List> _readFirstWireKexInit(_InMemorySshSocket socket) async {
  final buffer = <int>[];
  var bannerConsumed = false;
  final completer = Completer<Uint8List>();

  final sub = socket.outgoing.listen((chunk) {
    if (completer.isCompleted) return;
    buffer.addAll(chunk);
    if (!bannerConsumed) {
      final lf = buffer.indexOf(0x0a);
      if (lf == -1) return;
      buffer.removeRange(0, lf + 1);
      bannerConsumed = true;
    }
    if (buffer.length < 4) return;
    final bytes = Uint8List.fromList(buffer);
    final packetLen = ByteData.sublistView(bytes).getUint32(0);
    if (buffer.length < 4 + packetLen) return;
    final padLen = bytes[4];
    final payloadLen = packetLen - padLen - 1;
    completer.complete(Uint8List.sublistView(bytes, 5, 5 + payloadLen));
  });
  try {
    return await completer.future.timeout(const Duration(seconds: 5));
  } finally {
    await sub.cancel();
  }
}

/// Parses the 10 name-lists from an SSH_MSG_KEXINIT payload.
List<List<String>> _parseKexInitAlgorithms(Uint8List payload) {
  expect(payload.isNotEmpty && payload[0] == 20, isTrue);
  var offset = 1 + 16; // msgId + 16-byte cookie
  final view = ByteData.sublistView(payload);
  final lists = <List<String>>[];
  for (var i = 0; i < 10; i++) {
    final len = view.getUint32(offset);
    offset += 4;
    final raw = ascii.decode(Uint8List.sublistView(payload, offset, offset + len));
    offset += len;
    lists.add(raw.isEmpty ? const <String>[] : raw.split(','));
  }
  return lists;
}

class _InMemorySshSocket implements SSHSocket {
  final StreamController<Uint8List> _incoming = StreamController<Uint8List>();
  final StreamController<List<int>> _outgoing = StreamController<List<int>>();
  final Completer<void> _done = Completer<void>();

  Stream<List<int>> get outgoing => _outgoing.stream;

  void deliverFromPeer(Uint8List data) {
    if (!_incoming.isClosed) {
      _incoming.add(data);
    }
  }

  @override
  Stream<Uint8List> get stream => _incoming.stream;

  @override
  StreamSink<List<int>> get sink => _outgoing.sink;

  @override
  Future<void> get done => _done.future;

  @override
  Future<void> close() async {
    if (!_incoming.isClosed) {
      await _incoming.close();
    }
    if (!_outgoing.isClosed) {
      await _outgoing.close();
    }
    if (!_done.isCompleted) {
      _done.complete();
    }
  }

  @override
  void destroy() {
    unawaited(close());
  }
}

/// Minimal pure-Dart SSH-2.0 server peer supporting DH Group 14 SHA-256,
/// Ed25519 host key, and RFC 5647 AES-128-GCM (including encrypted rekey).
class _AeadTestSshPeer {
  _AeadTestSshPeer(this._socket)
    : _hostKeyPair = SSHKeyPair.fromPem(testEd25519PrivateKeyPem).single {
    _sub = _socket.outgoing.listen(_onClientBytes);
  }

  static const String _serverVersion = 'SSH-2.0-TunnAeadTestPeer';
  static final BigInt _group14Prime = BigInt.parse(
    'FFFFFFFFFFFFFFFFC90FDAA22168C234C4C6628B80DC1CD1'
    '29024E088A67CC74020BBEA63B139B22514A08798E3404DD'
    'EF9519B3CD3A431B302B0A6DF25F14374FE1356D6D51C245'
    'E485B576625E7EC6F44C42E9A637ED6B0BFF5CB6F406B7ED'
    'EE386BFB5A899FA5AE9F24117C4B1FE649286651ECE45B3D'
    'C2007CB8A163BF0598DA48361C55D39A69163FA8FD24CF5F'
    '83655D23DCA3AD961C62F356208552BB9ED529077096966D'
    '670C354E4ABC9804F1746C08CA18217C32905E462E36CE3B'
    'E39E772C180E86039B2783A2EC07A28FB5C55DF06F4C52C9'
    'DE2BCBF6955817183995497CEA956AE515D2261898FA0510'
    '15728E5A8AACAA68FFFFFFFFFFFFFFFF',
    radix: 16,
  );

  final _InMemorySshSocket _socket;
  final SSHKeyPair _hostKeyPair;
  StreamSubscription<List<int>>? _sub;
  final List<int> _rxBuf = <int>[];

  String? _clientVersion;
  Uint8List? _clientKexInit;
  Uint8List? _serverKexInit;
  Uint8List? _sessionId;

  // Active encryption state (server -> client) and decryption state (client -> server).
  Uint8List? _s2cKey;
  Uint8List? _s2cIv;
  int _s2cSeq = 0;

  Uint8List? _c2sKey;
  Uint8List? _c2sIv;
  int _c2sSeq = 0;

  // Pending keys computed during KEX, activated on NEWKEYS.
  Uint8List? _pendingC2sKey;
  Uint8List? _pendingC2sIv;
  int _kexRound = 0;
  Completer<void> _clientNewKeysCompleter = Completer<void>();

  Future<void> waitForClientNewKeys() => _clientNewKeysCompleter.future;

  Future<void> rekey() async {
    _clientNewKeysCompleter = Completer<void>();
    _sendServerKexInit();
    await _clientNewKeysCompleter.future;
  }

  Future<void> close() async {
    await _sub?.cancel();
  }

  void sendPacket(Uint8List payload) {
    if (_s2cKey == null) {
      // Cleartext SSH packet (8-byte alignment including 4-byte length field).
      var padLen = 8 - ((4 + 1 + payload.length) % 8);
      if (padLen < 4) padLen += 8;
      final packetLen = 1 + payload.length + padLen;
      final out = Uint8List(4 + packetLen);
      ByteData.sublistView(out).setUint32(0, packetLen);
      out[4] = padLen;
      out.setRange(5, 5 + payload.length, payload);
      _socket.deliverFromPeer(out);
      return;
    }

    // RFC 5647 AES-128-GCM packet: length is AAD and NOT part of block alignment.
    var padLen = 16 - ((1 + payload.length) % 16);
    if (padLen < 4) padLen += 16;
    final packetLen = 1 + payload.length + padLen;
    final aad = Uint8List(4)..buffer.asByteData().setUint32(0, packetLen);
    final plaintext = Uint8List(packetLen)
      ..[0] = padLen
      ..setRange(1, 1 + payload.length, payload);
    for (var i = 0; i < padLen; i++) {
      plaintext[1 + payload.length + i] = (i * 17 + 3) & 0xff;
    }

    final nonce = _aeadNonce(_s2cIv!, _s2cSeq++);
    final encrypted = _aes128GcmEncrypt(_s2cKey!, nonce, aad, plaintext);
    final wire = Uint8List(4 + encrypted.length)
      ..setRange(0, 4, aad)
      ..setRange(4, 4 + encrypted.length, encrypted);
    _socket.deliverFromPeer(wire);
  }

  void _sendServerKexInit() {
    final w = _SshWriter()
      ..writeUint8(20)
      ..writeBytes(Uint8List.fromList(List<int>.generate(16, (i) => i + _kexRound)))
      ..writeNameList(const ['diffie-hellman-group14-sha256'])
      ..writeNameList(const ['ssh-ed25519'])
      ..writeNameList(const ['aes128-gcm@openssh.com'])
      ..writeNameList(const ['aes128-gcm@openssh.com'])
      ..writeNameList(const ['hmac-sha2-256'])
      ..writeNameList(const ['hmac-sha2-256'])
      ..writeNameList(const ['none'])
      ..writeNameList(const ['none'])
      ..writeNameList(const <String>[])
      ..writeNameList(const <String>[])
      ..writeUint8(0)
      ..writeUint32(0);
    _serverKexInit = w.takeBytes();
    sendPacket(_serverKexInit!);
  }

  void _onClientBytes(List<int> chunk) {
    _rxBuf.addAll(chunk);

    if (_clientVersion == null) {
      final lf = _rxBuf.indexOf(0x0a);
      if (lf == -1) return;
      final end = lf > 0 && _rxBuf[lf - 1] == 0x0d ? lf - 1 : lf;
      _clientVersion = ascii.decode(_rxBuf.sublist(0, end));
      _rxBuf.removeRange(0, lf + 1);
      _socket.deliverFromPeer(ascii.encode('$_serverVersion\r\n'));
      _sendServerKexInit();
    }

    while (true) {
      final payload = _tryReadClientPacket();
      if (payload == null) break;
      _handleClientPacket(payload);
    }
  }

  Uint8List? _tryReadClientPacket() {
    if (_rxBuf.length < 4) return null;
    final hdr = Uint8List.fromList(_rxBuf.sublist(0, 4));
    final packetLen = ByteData.sublistView(hdr).getUint32(0);

    if (_c2sKey == null) {
      if (_rxBuf.length < 4 + packetLen) return null;
      final frame = Uint8List.fromList(_rxBuf.sublist(0, 4 + packetLen));
      _rxBuf.removeRange(0, 4 + packetLen);
      final padLen = frame[4];
      return Uint8List.sublistView(frame, 5, 4 + packetLen - padLen);
    }

    const tagLen = 16;
    if (_rxBuf.length < 4 + packetLen + tagLen) return null;
    final aad = Uint8List.fromList(_rxBuf.sublist(0, 4));
    final ciphertext = Uint8List.fromList(_rxBuf.sublist(4, 4 + packetLen));
    final tag = Uint8List.fromList(_rxBuf.sublist(4 + packetLen, 4 + packetLen + tagLen));
    _rxBuf.removeRange(0, 4 + packetLen + tagLen);

    final nonce = _aeadNonce(_c2sIv!, _c2sSeq++);
    final plaintext = _aes128GcmDecrypt(_c2sKey!, nonce, aad, ciphertext, tag);
    final padLen = plaintext[0];
    return Uint8List.sublistView(plaintext, 1, packetLen - padLen);
  }

  void _handleClientPacket(Uint8List payload) {
    final msgId = payload[0];
    if (msgId == 20) {
      _clientKexInit = payload;
      return;
    }
    if (msgId == 30) {
      _handleKexDhInit(payload);
      return;
    }
    if (msgId == 21) {
      _c2sKey = _pendingC2sKey;
      _c2sIv = _pendingC2sIv;
      _c2sSeq = 0;
      if (!_clientNewKeysCompleter.isCompleted) {
        _clientNewKeysCompleter.complete();
      }
    }
  }

  void _handleKexDhInit(Uint8List payload) {
    _kexRound += 1;
    final eLen = ByteData.sublistView(payload).getUint32(1);
    final eBytes = Uint8List.sublistView(payload, 5, 5 + eLen);
    final e = _decodePositiveBigInt(eBytes);

    final y = BigInt.from(0x123456789abcdef + _kexRound * 9973);
    final f = BigInt.two.modPow(y, _group14Prime);
    final sharedSecret = e.modPow(y, _group14Prime);

    final hostKeyBlob = _hostKeyPair.toPublicKey().encode();
    final hashInput = _SshWriter()
      ..writeString(ascii.encode(_clientVersion!))
      ..writeString(ascii.encode(_serverVersion))
      ..writeString(_clientKexInit!)
      ..writeString(_serverKexInit!)
      ..writeString(hostKeyBlob)
      ..writeMpint(e)
      ..writeMpint(f)
      ..writeMpint(sharedSecret);
    final exchangeHash = Uint8List.fromList(
      sha256.convert(hashInput.takeBytes()).bytes,
    );
    _sessionId ??= exchangeHash;

    final signature = _hostKeyPair.sign(exchangeHash).encode();
    final reply = _SshWriter()
      ..writeUint8(31)
      ..writeString(hostKeyBlob)
      ..writeMpint(f)
      ..writeString(signature);
    sendPacket(reply.takeBytes());

    // Send SSH_MSG_NEWKEYS and switch server -> client keys immediately after.
    sendPacket(Uint8List.fromList(const [21]));

    _pendingC2sIv = _deriveKey(sharedSecret, exchangeHash, 0x41, _sessionId!, 12); // 'A'
    _s2cIv = _deriveKey(sharedSecret, exchangeHash, 0x42, _sessionId!, 12); // 'B'
    _pendingC2sKey = _deriveKey(sharedSecret, exchangeHash, 0x43, _sessionId!, 16); // 'C'
    _s2cKey = _deriveKey(sharedSecret, exchangeHash, 0x44, _sessionId!, 16); // 'D'
    _s2cSeq = 0;
  }

  static Uint8List _deriveKey(
    BigInt sharedSecret,
    Uint8List exchangeHash,
    int letter,
    Uint8List sessionId,
    int length,
  ) {
    final out = BytesBuilder(copy: false);
    while (out.length < length) {
      final w = _SshWriter()
        ..writeMpint(sharedSecret)
        ..writeBytes(exchangeHash);
      if (out.isEmpty) {
        w
          ..writeUint8(letter)
          ..writeBytes(sessionId);
      } else {
        w.writeBytes(out.toBytes());
      }
      out.add(sha256.convert(w.takeBytes()).bytes);
    }
    return Uint8List.sublistView(out.takeBytes(), 0, length);
  }
}

class _SshWriter {
  final BytesBuilder _buf = BytesBuilder(copy: false);

  void writeUint8(int v) => _buf.addByte(v & 0xff);

  void writeUint32(int v) {
    final b = Uint8List(4)..buffer.asByteData().setUint32(0, v);
    _buf.add(b);
  }

  void writeBytes(Uint8List bytes) => _buf.add(bytes);

  void writeString(Uint8List bytes) {
    writeUint32(bytes.length);
    _buf.add(bytes);
  }

  void writeNameList(List<String> names) {
    writeString(ascii.encode(names.join(',')));
  }

  void writeMpint(BigInt value) {
    if (value == BigInt.zero) {
      writeUint32(0);
      return;
    }
    final bytes = _encodePositiveBigInt(value);
    if ((bytes[0] & 0x80) != 0) {
      writeUint32(bytes.length + 1);
      writeUint8(0);
      writeBytes(bytes);
    } else {
      writeString(bytes);
    }
  }

  Uint8List takeBytes() => _buf.takeBytes();
}

BigInt _decodePositiveBigInt(Uint8List bytes) {
  var result = BigInt.zero;
  for (final b in bytes) {
    result = (result << 8) | BigInt.from(b);
  }
  return result;
}

Uint8List _encodePositiveBigInt(BigInt value) {
  final hex = value.toRadixString(16);
  final padded = hex.length.isOdd ? '0$hex' : hex;
  final out = Uint8List(padded.length ~/ 2);
  for (var i = 0; i < out.length; i++) {
    out[i] = int.parse(padded.substring(i * 2, i * 2 + 2), radix: 16);
  }
  return out;
}

Uint8List _aeadNonce(Uint8List iv12, int sequence) {
  final nonce = Uint8List.fromList(iv12);
  final view = ByteData.sublistView(nonce);
  view.setUint64(4, view.getUint64(4) + sequence);
  return nonce;
}

Uint8List _aes128Block(Uint8List key, Uint8List block16) {
  final cipher = SSHCipherType.aes128ctr.createCipher(
    key,
    block16,
    forEncryption: true,
  );
  return cipher.process(Uint8List(16));
}

Uint8List _aes128Gctr(
  Uint8List key,
  Uint8List nonce12,
  int startCounter,
  Uint8List input,
) {
  final out = Uint8List(input.length);
  final counterBlock = Uint8List(16)..setRange(0, 12, nonce12);
  var counter = startCounter;
  for (var offset = 0; offset < input.length; offset += 16) {
    ByteData.sublistView(counterBlock).setUint32(12, counter++);
    final ks = _aes128Block(key, counterBlock);
    final n = (input.length - offset < 16) ? input.length - offset : 16;
    for (var i = 0; i < n; i++) {
      out[offset + i] = input[offset + i] ^ ks[i];
    }
  }
  return out;
}

Uint8List _gf128Mul(Uint8List x, Uint8List y) {
  final z = Uint8List(16);
  final v = Uint8List.fromList(y);
  for (var i = 0; i < 128; i++) {
    if ((x[i >> 3] & (0x80 >> (i & 7))) != 0) {
      for (var b = 0; b < 16; b++) {
        z[b] ^= v[b];
      }
    }
    final lsb = v[15] & 1;
    for (var b = 15; b > 0; b--) {
      v[b] = (v[b] >> 1) | ((v[b - 1] & 1) << 7);
    }
    v[0] >>= 1;
    if (lsb != 0) {
      v[0] ^= 0xe1;
    }
  }
  return z;
}

Uint8List _ghash(Uint8List h, Uint8List aad, Uint8List ciphertext) {
  var y = Uint8List(16);

  void absorb(Uint8List data) {
    for (var offset = 0; offset < data.length; offset += 16) {
      final block = Uint8List(16);
      final n = (data.length - offset < 16) ? data.length - offset : 16;
      for (var i = 0; i < n; i++) {
        block[i] = data[offset + i];
      }
      for (var i = 0; i < 16; i++) {
        y[i] ^= block[i];
      }
      y = _gf128Mul(y, h);
    }
  }

  absorb(aad);
  absorb(ciphertext);

  final lengths = Uint8List(16);
  ByteData.sublistView(lengths)
    ..setUint64(0, aad.length * 8)
    ..setUint64(8, ciphertext.length * 8);
  for (var i = 0; i < 16; i++) {
    y[i] ^= lengths[i];
  }
  return _gf128Mul(y, h);
}

Uint8List _aes128GcmEncrypt(
  Uint8List key,
  Uint8List nonce12,
  Uint8List aad,
  Uint8List plaintext,
) {
  final h = _aes128Block(key, Uint8List(16));
  final j0 = Uint8List(16)
    ..setRange(0, 12, nonce12)
    ..[15] = 1;
  final tagMask = _aes128Block(key, j0);
  final ciphertext = _aes128Gctr(key, nonce12, 2, plaintext);
  final s = _ghash(h, aad, ciphertext);
  final out = Uint8List(ciphertext.length + 16)
    ..setRange(0, ciphertext.length, ciphertext);
  for (var i = 0; i < 16; i++) {
    out[ciphertext.length + i] = s[i] ^ tagMask[i];
  }
  return out;
}

Uint8List _aes128GcmDecrypt(
  Uint8List key,
  Uint8List nonce12,
  Uint8List aad,
  Uint8List ciphertext,
  Uint8List tag,
) {
  final h = _aes128Block(key, Uint8List(16));
  final j0 = Uint8List(16)
    ..setRange(0, 12, nonce12)
    ..[15] = 1;
  final tagMask = _aes128Block(key, j0);
  final s = _ghash(h, aad, ciphertext);
  for (var i = 0; i < 16; i++) {
    if ((s[i] ^ tagMask[i]) != tag[i]) {
      throw StateError('AES-128-GCM tag mismatch');
    }
  }
  return _aes128Gctr(key, nonce12, 2, ciphertext);
}

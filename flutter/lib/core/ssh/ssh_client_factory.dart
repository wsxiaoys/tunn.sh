import 'dart:async';
import 'dart:convert';
import 'dart:typed_data';

import 'package:crypto/crypto.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart' show debugPrint, visibleForTesting;
import 'package:tunn_app/core/app_failure.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/domain/room_target.dart';
import 'package:tunn_app/core/native/tunn_dial_library.dart';
import 'package:tunn_app/core/platform/pigeon_hardware_key_service.dart';
import 'package:tunn_app/core/ssh/bastion_ssh_socket.dart';
import 'package:tunn_app/core/ssh/native_tunn_dial.dart';
import 'package:tunn_app/core/ssh/tcp_ssh_socket.dart';
import 'package:tunn_app/core/ssh/tunn_dial.dart';

/// Resolves the relay target a node hops through, by id.
typedef BastionHostResolver = RoomTarget? Function(String id);

/// Connects a direct TCP [SSHSocket] to [host]:[port] within [timeout].
typedef TcpSshSocketConnector =
    Future<SSHSocket> Function(
      String host,
      int port, {
      required Duration timeout,
    });

class SshClientFactory {
  SshClientFactory({
    this.resolveBastionHost,
    TunnDial? tunnDial,
    this.hardwareKeyService,
    @visibleForTesting TcpSshSocketConnector? tcpConnect,
    @visibleForTesting void Function(String message)? log,
  }) : _tunnDial = tunnDial ?? defaultTunnDial(),
       _tcpConnect = tcpConnect ?? TcpSshSocket.connect,
       _log = log ?? debugPrint;

  final BastionHostResolver? resolveBastionHost;
  final TunnDial? _tunnDial;
  final HardwareKeyService? hardwareKeyService;
  final TcpSshSocketConnector _tcpConnect;
  final void Function(String message) _log;

  HardwareKeyService get _resolvedHardwareKeyService =>
      hardwareKeyService ?? defaultHardwareKeyService();

  Future<SSHClient> connect(RoomTarget host) async {
    SSHSocket? socket;
    try {
      socket = await _socketFor(host);
      return SSHClient(
        socket,
        username: host.username.trim(),
        identities: _identitiesFor(host),
        onVerifyHostKey: (type, fingerprint) async =>
            verifySshHostKey(host.hostKey, type, fingerprint),
      );
    } catch (_) {
      socket?.destroy();
      rethrow;
    }
  }

  Future<SSHSocket> _socketFor(RoomTarget host) async {
    final referencedBastion = _referencedBastionProfile(host);
    // A room node is named `<node>.tunn` and hops through the relay. When
    // the embedded Go dial bridge is available, reach it directly (LAN/WAN,
    // falling back to the relay); otherwise use the bastion two-hop.
    if (referencedBastion != null) {
      final direct = await _tryTunnDial(host, referencedBastion);
      if (direct != null) {
        return direct;
      }
      return _socketThroughBastion(host, referencedBastion);
    }
    return _tcpConnect(
      host.host.trim(),
      host.port,
      timeout: Duration(seconds: host.connectionTimeoutSeconds),
    );
  }

  /// The embedded Go `dial` path for a tunn node, or null when this is not a
  /// tunn target, the bridge is absent, or there is no private key to
  /// authenticate with. A dial failure degrades to the bastion (the two-hop
  /// still works), so the app keeps connecting on a stale bridge or a
  /// symmetric NAT with no direct path.
  Future<SSHSocket?> _tryTunnDial(RoomTarget host, RoomTarget relay) async {
    final dial = _tunnDial;
    if (dial == null) {
      return null;
    }
    final target = tunnTargetForHost(
      host.host.trim(),
      relayHost: relay.host,
      relayPort: relay.port,
      port: host.port,
      relayHostKey: relay.hostKey,
      room: host.roomId.trim().isNotEmpty ? host.roomId : relay.roomId,
    );
    final keySpec = host.libtunnKeySpec;
    if (target == null || keySpec.isEmpty) {
      return null;
    }
    try {
      return await dial.connect(
        target,
        keyPem: keySpec,
        timeout: Duration(seconds: host.connectionTimeoutSeconds),
      );
    } catch (error, stackTrace) {
      if (_isHostKeyVerificationError(error)) {
        _log(
          '[ssh] tunnDial host-key verification failed for ${target.target}: '
          '$error',
        );
        rethrow;
      }
      _log(
        '[ssh] tunnDial failed for ${target.target}, falling back to bastion: '
        '$error\n$stackTrace',
      );
      return null;
    }
  }

  /// Resolves [RoomTarget.bastionHostId] to a direct connection profile.
  ///
  /// The returned target has its own bastion cleared so hopping stays single
  /// level.
  RoomTarget? _referencedBastionProfile(RoomTarget host) {
    final id = host.bastionHostId.trim();
    if (id.isEmpty) {
      return null;
    }
    final resolved = resolveBastionHost?.call(id);
    if (resolved == null) {
      throw const AppFailure(
        'The bastion machine for this host is no longer available.',
      );
    }
    if (resolved.id == host.id) {
      throw const AppFailure('A machine cannot use itself as its own bastion.');
    }
    return resolved.copyWith(bastionHostId: '');
  }

  @visibleForTesting
  RoomTarget? referencedBastionProfileForTesting(RoomTarget host) =>
      _referencedBastionProfile(host);

  /// Exercises the embedded dial path for [host] the way [_socketFor] does,
  /// resolving the relay bastion first. Returns null when the host is not a
  /// tunn node or the bridge declines.
  @visibleForTesting
  Future<SSHSocket?> tunnDialForTesting(RoomTarget host) async {
    final relay = _referencedBastionProfile(host);
    if (relay == null) {
      return null;
    }
    return _tryTunnDial(host, relay);
  }

  Future<SSHSocket> _socketThroughBastion(
    RoomTarget host,
    RoomTarget bastion,
  ) async {
    SSHClient? bastionClient;
    try {
      bastionClient = await connect(bastion);
      final tunnel = await bastionClient
          .forwardLocal(host.host.trim(), host.port)
          .timeout(
            Duration(seconds: host.connectionTimeoutSeconds),
            onTimeout: () => throw TimeoutException(
              'Timed out opening the SSH tunnel through '
              '${bastion.endpoint}.',
            ),
          );
      final client = bastionClient;
      bastionClient = null;
      return BastionSshSocket(tunnel: tunnel, closeBastion: client.close);
    } catch (error) {
      bastionClient?.close();
      if (error is AppFailure) {
        rethrow;
      }
      throw AppFailure(
        'Could not reach ${host.host.trim()}:${host.port} through the bastion '
        '${bastion.endpoint}.',
        error,
      );
    }
  }

  @visibleForTesting
  List<SSHKeyPair>? identitiesForTesting(RoomTarget host) =>
      _identitiesFor(host);

  List<SSHKeyPair>? _identitiesFor(RoomTarget host) {
    if (host.isHardwareKey) {
      return <SSHKeyPair>[_hardwareKeyPairFor(host)];
    }
    final key = host.privateKey.trim();
    if (key.isEmpty) {
      return null;
    }
    try {
      return SSHKeyPair.fromPem(
        key,
        host.passphrase.isEmpty ? null : host.passphrase,
      );
    } catch (error) {
      throw AppFailure('Private key could not be loaded.', error);
    }
  }

  SSHCallbackKeyPair _hardwareKeyPairFor(RoomTarget host) {
    final uncompressedPub = parseP256OpenSshPublicKeyUncompressed(
      host.hardwarePublicKeyOpenSsh,
    );
    if (uncompressedPub == null) {
      throw const AppFailure('Hardware public key could not be loaded.');
    }
    final keyId = host.hardwareKeyId.trim();
    final signerService = _resolvedHardwareKeyService;
    final publicKey = _HardwareEcdsaP256PublicKey(uncompressedPub);
    return SSHCallbackKeyPair(
      name: 'ecdsa-sha2-nistp256',
      type: 'ecdsa-sha2-nistp256',
      publicKey: publicKey,
      signer: (Uint8List data) async {
        final derSig = await signerService.signHardwareKey(keyId, data);
        final parsed = parseEcdsaP256SignatureDer(derSig);
        return _HardwareEcdsaP256Signature(parsed.r, parsed.s);
      },
    );
  }
}

TunnDial? _cachedDefaultTunnDial;
bool _defaultTunnDialResolved = false;

/// The process-wide embedded dial bridge, loaded once from `libtunn.dylib`.
/// Null when the dylib is absent (dev/CI), so tunn nodes fall back to the relay
/// bastion and the app still runs.
TunnDial? defaultTunnDial() {
  if (!_defaultTunnDialResolved) {
    _defaultTunnDialResolved = true;
    final library = TunnDialLibrary.tryLoad();
    _cachedDefaultTunnDial = library == null ? null : NativeTunnDial(library);
  }
  return _cachedDefaultTunnDial;
}

/// Seeds the process-wide embedded dial bridge from an already-loaded
/// `TunnNativeLibrary` so the main isolate probes `libtunn` only once (passing
/// `null` records that the engine is absent without re-probing).
void configureDefaultTunnDial(TunnDial? dial) {
  _defaultTunnDialResolved = true;
  _cachedDefaultTunnDial = dial;
}

/// Replaces the cached bridge. A test injects a fake, or `null` to force the
/// bastion path.
@visibleForTesting
void setDefaultTunnDialForTesting(TunnDial? dial) {
  configureDefaultTunnDial(dial);
}

/// Verifies a server's presented SSH host key ([presentedType] and the 16-byte
/// MD5 [presentedFingerprint] passed to `dartssh2`'s `onVerifyHostKey`)
/// against [expectedAuthorizedKey] (an OpenSSH `authorized_keys` line such as
/// `ssh-ed25519 AAAA…`).
///
/// Fails closed (`false`) when [expectedAuthorizedKey] is empty unless
/// [allowUnpinned] is explicitly `true`. When [expectedAuthorizedKey] is
/// non-empty, fails closed (`false`) if the expected key is malformed, the key
/// type does not match, or the MD5 digest of the expected key blob differs from
/// [presentedFingerprint].
bool verifySshHostKey(
  String expectedAuthorizedKey,
  String presentedType,
  Uint8List presentedFingerprint, {
  bool allowUnpinned = false,
}) {
  final trimmed = expectedAuthorizedKey.trim();
  if (trimmed.isEmpty) {
    return allowUnpinned;
  }
  final parts = trimmed.split(RegExp(r'\s+'));
  if (parts.length < 2) {
    return false;
  }
  final expectedType = parts[0];
  final typeMatches =
      expectedType == presentedType ||
      (expectedType == 'ssh-rsa' &&
          (presentedType == 'rsa-sha2-256' ||
              presentedType == 'rsa-sha2-512'));
  if (!typeMatches) {
    return false;
  }
  final Uint8List keyBlob;
  try {
    keyBlob = base64Decode(parts[1]);
  } on FormatException {
    return false;
  }
  if (keyBlob.isEmpty) {
    return false;
  }
  final expectedDigest = md5.convert(keyBlob).bytes;
  if (expectedDigest.length != presentedFingerprint.length) {
    return false;
  }
  var diff = 0;
  for (var i = 0; i < expectedDigest.length; i++) {
    diff |= expectedDigest[i] ^ presentedFingerprint[i];
  }
  return diff == 0;
}

bool _isHostKeyVerificationError(Object error) {
  final lower = error.toString().toLowerCase();
  return lower.contains('host key mismatch') ||
      lower.contains('hostkey mismatch') ||
      lower.contains('knownhosts: key mismatch') ||
      lower.contains('host key verification failed') ||
      lower.contains('hostkey verification failed');
}

class _HardwareEcdsaP256PublicKey implements SSHHostKey {
  _HardwareEcdsaP256PublicKey(this.uncompressedPub65);

  final Uint8List uncompressedPub65;

  @override
  Uint8List encode() => encodeSshEcdsaP256PublicKeyBlob(uncompressedPub65);
}

class _HardwareEcdsaP256Signature implements SSHSignature {
  _HardwareEcdsaP256Signature(this.r, this.s);

  final BigInt r;
  final BigInt s;

  @override
  Uint8List encode() => encodeSshEcdsaP256SignatureBlob(r, s);
}

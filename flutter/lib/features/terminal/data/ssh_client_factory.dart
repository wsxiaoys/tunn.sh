import 'dart:async';

import 'package:conduit/core/app_failure.dart';
import 'package:conduit/features/room/domain/room_target.dart';
import 'package:conduit/features/terminal/data/bastion_ssh_socket.dart';
import 'package:conduit/features/terminal/data/native_tunn_dial.dart';
import 'package:conduit/features/terminal/data/ssh_fingerprint.dart';
import 'package:conduit/features/terminal/data/tcp_ssh_socket.dart';
import 'package:conduit/features/terminal/data/tunn_dial_library.dart';
import 'package:conduit/features/terminal/domain/host_key_verifier.dart';
import 'package:conduit/features/terminal/domain/tunn_dial.dart';
import 'package:dartssh2/dartssh2.dart';
import 'package:flutter/foundation.dart' show Uint8List, visibleForTesting;

/// Resolves the relay target a node hops through, by id.
typedef BastionHostResolver = RoomTarget? Function(String id);

class SshClientFactory {
  SshClientFactory(
    this._hostKeyVerifier, {
    this.resolveBastionHost,
    TunnDial? tunnDial,
  }) : _tunnDial = tunnDial ?? defaultTunnDial();

  final HostKeyVerifier _hostKeyVerifier;
  final BastionHostResolver? resolveBastionHost;
  final TunnDial? _tunnDial;

  Future<SSHClient> connect(RoomTarget host) async {
    SSHSocket? socket;
    try {
      socket = await _socketFor(host);
      return SSHClient(
        socket,
        username: host.username.trim(),
        identities: _identitiesFor(host),
        onVerifyHostKey: (type, fingerprint) {
          return _hostKeyVerifier.verify(
            host: host.host.trim(),
            port: host.port,
            type: type,
            fingerprint: _formatFingerprint(fingerprint),
          );
        },
      );
    } catch (_) {
      socket?.destroy();
      rethrow;
    }
  }

  Future<SSHSocket> _socketFor(RoomTarget host) async {
    final referencedBastion = _referencedBastionProfile(host);
    // A room node is named `tunn.sh+<node>` and hops through the relay. When
    // the embedded Go dial bridge is available, reach it directly (LAN/WAN,
    // falling back to the relay); otherwise use the bastion two-hop.
    if (referencedBastion != null) {
      final direct = await _tryTunnDial(host, referencedBastion);
      if (direct != null) {
        return direct;
      }
      return _socketThroughBastion(host, referencedBastion);
    }
    return TcpSshSocket.connect(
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
      relayPort: relay.port,
      port: host.port,
    );
    final key = host.privateKey.trim();
    if (target == null || key.isEmpty) {
      return null;
    }
    try {
      return await dial.connect(
        target,
        keyPem: key,
        timeout: Duration(seconds: host.connectionTimeoutSeconds),
      );
    } catch (_) {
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

  List<SSHKeyPair>? _identitiesFor(RoomTarget host) {
    final key = host.privateKey.trim();
    if (key.isEmpty) {
      return null;
    }
    try {
      return SSHKeyPair.fromPem(key, host.passphrase.isEmpty ? null : host.passphrase);
    } catch (error) {
      throw AppFailure('Private key could not be loaded.', error);
    }
  }

  @visibleForTesting
  String formatFingerprintForTesting(Uint8List bytes) =>
      _formatFingerprint(bytes);

  String _formatFingerprint(Uint8List bytes) => formatSshFingerprint(bytes);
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

/// Replaces the cached bridge. A test injects a fake, or `null` to force the
/// bastion path.
@visibleForTesting
void setDefaultTunnDialForTesting(TunnDial? dial) {
  _defaultTunnDialResolved = true;
  _cachedDefaultTunnDial = dial;
}

import 'dart:convert';
import 'dart:typed_data';

import 'package:tunn_app/features/room/domain/room_identity.dart';
import 'package:tunn_app/features/room/domain/room_info.dart';

const String _ed25519KeyType = 'ssh-ed25519';

/// Pure-domain interface for extracting an identity's Ed25519 seed and
/// verifying/unsealing a node's sealed [PresenceBlob].
///
/// The concrete crypto implementation lives in
/// `features/room/data/room_agents_codec.dart` so `domain/` stays free of
/// third-party SSH/crypto packages.
abstract interface class RoomAgentsDecoder {
  /// Extracts the 32-byte Ed25519 seed from [identity]'s unencrypted OpenSSH
  /// private key PEM, or null if the PEM cannot be parsed as an Ed25519 key.
  Uint8List? identitySeed32(RoomIdentity identity);

  /// Verifies, unseals, decrypts, and validates a node's sealed
  /// [PresenceBlob].
  ///
  /// Returns `null` on any signature, key-unseal, decryption, or outer JSON
  /// failure so callers can distinguish a verified empty agent list (`[]`)
  /// from an unverified/failed blob (`null`).
  List<RoomAgent>? tryOpenPresenceBlob({
    required PresenceBlob blob,
    required String roomId,
    required String hostKey,
    required Uint8List recipientSeed,
  });

  /// Verifies, unseals, decrypts, and validates a node's sealed
  /// [PresenceBlob] using a hardware-backed NIST P-256 key specifier
  /// (`{"hw_key_id":…,"hw_public_key_openssh":…}`) routed through native ECDH.
  List<RoomAgent>? tryOpenPresenceBlobWithHardwareKey({
    required PresenceBlob blob,
    required String roomId,
    required String hostKey,
    required String hardwareKeySpec,
  });
}

/// Extension decoding sealed [RoomNode.agentsPresence] entries across a [RoomInfo].
extension RoomInfoAgentsDecoding on RoomInfo {
  /// Returns a copy of this room where every node with a sealed
  /// [RoomNode.agentsPresence] has its [RoomNode.agents] populated by verifying,
  /// unsealing, decrypting, and validating the blob against [identity].
  ///
  /// Any node whose blob fails verification/decryption or is not addressed to
  /// [identity] yields an empty agent list (fail closed). Nodes without a blob
  /// keep their existing [RoomNode.agents] (empty for JSON-parsed nodes).
  RoomInfo withDecodedAgents(
    RoomIdentity identity, {
    required RoomAgentsDecoder decoder,
  }) {
    final hardwareKeySpec = identity.isHardwareBacked
        ? identity.libtunnKeySpec
        : null;
    final seed = hardwareKeySpec == null
        ? decoder.identitySeed32(identity)
        : null;
    return RoomInfo(
      room: room,
      self: self,
      devices: devices,
      relayHostKey: relayHostKey,
      nodes: [
        for (final node in nodes)
          if (node.agentsPresence != null)
            _decodeNodeAgents(node, seed, hardwareKeySpec, decoder)
          else
            node,
      ],
    );
  }

  RoomNode _decodeNodeAgents(
    RoomNode node,
    Uint8List? seed,
    String? hardwareKeySpec,
    RoomAgentsDecoder decoder,
  ) {
    final List<RoomAgent>? decoded;
    if (hardwareKeySpec != null) {
      decoded = decoder.tryOpenPresenceBlobWithHardwareKey(
        blob: node.agentsPresence!,
        roomId: room,
        hostKey: node.hostKey,
        hardwareKeySpec: hardwareKeySpec,
      );
    } else if (seed != null) {
      decoded = decoder.tryOpenPresenceBlob(
        blob: node.agentsPresence!,
        roomId: room,
        hostKey: node.hostKey,
        recipientSeed: seed,
      );
    } else {
      return node.withAgents(const <RoomAgent>[], verified: false);
    }
    return node.withAgents(
      decoded ?? const <RoomAgent>[],
      verified: decoded != null,
    );
  }
}

/// Parses an OpenSSH `authorized_keys` line (`ssh-ed25519 <base64> [comment]`)
/// into its raw 32-byte Ed25519 public key, or null on any format error.
Uint8List? parseEd25519HostKey(String hostKey) {
  final parts = hostKey.trim().split(RegExp(r'\s+'));
  if (parts.length < 2 || parts[0] != _ed25519KeyType) {
    return null;
  }
  final Uint8List wire;
  try {
    wire = base64Decode(parts[1]);
  } catch (_) {
    return null;
  }
  // OpenSSH wire blob: uint32(11) || "ssh-ed25519" || uint32(32) || pub(32).
  if (wire.length != 4 + 11 + 4 + 32) {
    return null;
  }
  final view = ByteData.sublistView(wire);
  if (view.getUint32(0) != 11) {
    return null;
  }
  final keyTypeBytes = ascii.encode(_ed25519KeyType);
  for (var i = 0; i < 11; i++) {
    if (wire[4 + i] != keyTypeBytes[i]) {
      return null;
    }
  }
  if (view.getUint32(15) != 32) {
    return null;
  }
  return Uint8List.fromList(wire.sublist(19, 51));
}

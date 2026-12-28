import 'package:flutter/foundation.dart' show visibleForTesting;
import 'package:flutter/services.dart';
import 'package:tunn_app/core/domain/hardware_key_info.dart';
import 'package:tunn_app/core/platform/key_bridge.g.dart';

/// Production [HardwareKeyService] backed by Pigeon's [KeyBridge].
///
/// Degrades cleanly on platforms/builds without a registered native `KeyBridge`
/// host (e.g. Linux, Windows, Flutter widget tests): [isHardwareKeySupported]
/// returns `false` and [deleteHardwareKey] is a no-op.
class PigeonHardwareKeyService implements HardwareKeyService {
  PigeonHardwareKeyService({KeyBridge? bridge})
    : _bridge = bridge ?? KeyBridge();

  final KeyBridge _bridge;

  @override
  Future<bool> isHardwareKeySupported() async {
    try {
      return await _bridge.isHardwareKeySupported();
    } on MissingPluginException {
      return false;
    } on PlatformException {
      return false;
    }
  }

  @override
  Future<HardwareKeyMetadata> generateHardwareKey(String keyId) async {
    final info = await _bridge.generateHardwareKey(keyId);
    return _mapInfo(info);
  }

  @override
  Future<HardwareKeyMetadata?> getHardwarePublicKey(String keyId) async {
    try {
      final info = await _bridge.getHardwarePublicKey(keyId);
      return info == null ? null : _mapInfo(info);
    } on MissingPluginException {
      return null;
    }
  }

  @override
  Future<Uint8List> signHardwareKey(String keyId, Uint8List payload) {
    return _bridge.signHardwareKey(keyId, payload);
  }

  @override
  Future<Uint8List> ecdhHardwareKey(
    String keyId,
    Uint8List peerUncompressedPub65,
  ) {
    return _bridge.ecdhHardwareKey(keyId, peerUncompressedPub65);
  }

  @override
  Future<void> deleteHardwareKey(String keyId) async {
    try {
      await _bridge.deleteHardwareKey(keyId);
    } on MissingPluginException {
      // No native KeyBridge on this platform; nothing to delete.
    }
  }

  static HardwareKeyMetadata _mapInfo(HardwareKeyInfo info) =>
      HardwareKeyMetadata(
        keyId: info.keyId,
        publicKeyOpenSsh: info.publicKeyOpenSSH,
        fingerprintSha256: info.fingerprintSha256,
        backing: info.backing,
      );
}

HardwareKeyService? _defaultHardwareKeyService;

/// Process-wide default [HardwareKeyService] used when callers (such as
/// `SshClientFactory`) do not inject one explicitly.
HardwareKeyService defaultHardwareKeyService() =>
    _defaultHardwareKeyService ??= PigeonHardwareKeyService();

/// Replaces the process-wide default [HardwareKeyService].
void configureDefaultHardwareKeyService(HardwareKeyService? service) {
  _defaultHardwareKeyService = service;
}

/// Replaces the process-wide default [HardwareKeyService] in tests.
@visibleForTesting
void setDefaultHardwareKeyServiceForTesting(HardwareKeyService? service) {
  configureDefaultHardwareKeyService(service);
}

package sh.tunn.app

import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger

/**
 * Safe placeholder [KeyBridge] host implementation for Android until T-126
 * implements Android StrongBox / TEE Keystore backing.
 *
 * Reports `isHardwareKeySupported() == false` so Dart cleanly falls back to
 * software Ed25519 keys, and fails closed on hardware-key operations.
 */
class TunnKeyBridge : KeyBridge {
    private var messenger: BinaryMessenger? = null

    fun register(flutterEngine: FlutterEngine) {
        val binaryMessenger = flutterEngine.dartExecutor.binaryMessenger
        messenger = binaryMessenger
        KeyBridge.setUp(binaryMessenger, this)
    }

    fun detach() {
        messenger?.let { KeyBridge.setUp(it, null) }
        messenger = null
    }

    override suspend fun isHardwareKeySupported(): Boolean = false

    override suspend fun generateHardwareKey(keyId: String): HardwareKeyInfo {
        throw KeyBridgeError(
            code = "hardware_unsupported",
            message = "Android hardware keystore is not yet implemented.",
            details = null,
        )
    }

    override suspend fun getHardwarePublicKey(keyId: String): HardwareKeyInfo? = null

    override suspend fun signHardwareKey(keyId: String, payload: ByteArray): ByteArray {
        throw KeyBridgeError(
            code = "hardware_unsupported",
            message = "Android hardware keystore is not yet implemented.",
            details = null,
        )
    }

    override suspend fun ecdhHardwareKey(
        keyId: String,
        peerUncompressedPub65: ByteArray,
    ): ByteArray {
        throw KeyBridgeError(
            code = "hardware_unsupported",
            message = "Android hardware keystore is not yet implemented.",
            details = null,
        )
    }

    override suspend fun deleteHardwareKey(keyId: String) {
        // Safe no-op while Android hardware keystore is unimplemented.
    }
}

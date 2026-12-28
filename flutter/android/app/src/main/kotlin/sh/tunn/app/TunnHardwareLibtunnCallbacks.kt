package sh.tunn.app

import android.util.Log

/**
 * Registers Android hardware keystore signing and P-256 ECDH callbacks with
 * `libtunn.so` (`tunn_set_hardware_signer_callback` and
 * `tunn_set_hardware_ecdh_callback` from T-124) via JNI (`TunnVpnNative`).
 *
 * Called from both [MainActivity] (before Flutter/Dart makes any `libtunn` FFI
 * call) and [TunnVpnRuntime] (before `tunn_tun_start` parses any hardware key
 * specifier) so Go `libtunn` invokes [HardwareKeyStore] directly from arbitrary
 * Go OS threads without ever touching the Dart isolate.
 */
object TunnHardwareLibtunnCallbacks {
    private const val TAG = "TunnHwCallbacks"

    @Volatile
    internal var signHandler: (String, ByteArray) -> ByteArray = { keyId, payload ->
        HardwareKeyStore.signHardwareKey(keyId, payload)
    }

    @Volatile
    internal var ecdhHandler: (String, ByteArray) -> ByteArray = { keyId, peerPub ->
        HardwareKeyStore.ecdhHardwareKey(keyId, peerPub)
    }

    internal val callback: TunnHardwareKeyCallback = object : TunnHardwareKeyCallback {
        override fun sign(keyId: String, payload: ByteArray): ByteArray? {
            if (keyId.isEmpty()) return null
            return try {
                val rawSig = signHandler(keyId, payload)
                HardwareKeyStore.canonicalizeECDSAP256SignatureDER(rawSig)
            } catch (t: Throwable) {
                Log.w(TAG, "Hardware sign callback failed for keyId=$keyId", t)
                null
            }
        }

        override fun ecdh(keyId: String, peerUncompressedPub65: ByteArray): ByteArray? {
            if (keyId.isEmpty()) return null
            if (peerUncompressedPub65.size != HardwareKeyStore.P256_UNCOMPRESSED_PUBLIC_KEY_BYTE_LENGTH) {
                return null
            }
            return try {
                HardwareKeyStore.validateUncompressedP256PublicKey(peerUncompressedPub65)
                val shared = ecdhHandler(keyId, peerUncompressedPub65)
                if (shared.size != HardwareKeyStore.P256_SHARED_SECRET_BYTE_LENGTH) {
                    shared.fill(0)
                    null
                } else {
                    shared
                }
            } catch (t: Throwable) {
                Log.w(TAG, "Hardware ECDH callback failed for keyId=$keyId", t)
                null
            }
        }
    }

    /**
     * Registers both hardware signer and P-256 ECDH callbacks with `libtunn.so`.
     * Safe to call multiple times (idempotent).
     */
    internal fun register(nativeApi: TunnVpnNativeApi = TunnVpnNative): Boolean {
        return nativeApi.registerHardwareCallbacks(callback)
    }

    /**
     * Clears both hardware callbacks from `libtunn.so` (primarily for tests).
     */
    internal fun unregister(nativeApi: TunnVpnNativeApi = TunnVpnNative) {
        nativeApi.clearHardwareCallbacks()
    }

    internal fun resetHandlersForTesting() {
        signHandler = { keyId, payload ->
            HardwareKeyStore.signHardwareKey(keyId, payload)
        }
        ecdhHandler = { keyId, peerPub ->
            HardwareKeyStore.ecdhHardwareKey(keyId, peerPub)
        }
    }
}

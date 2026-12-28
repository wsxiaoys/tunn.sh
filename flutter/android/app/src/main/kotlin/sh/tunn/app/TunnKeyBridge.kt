package sh.tunn.app

import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.CoroutineDispatcher
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext

/**
 * Pigeon [KeyBridge] host implementation delegating to Android StrongBox / TEE
 * Keystore via [HardwareKeyStore] on [ioDispatcher] so Keystore binder IPC
 * never stalls the Flutter UI thread.
 */
class TunnKeyBridge internal constructor(
    private val store: HardwareKeyStoreApi = HardwareKeyStore,
    private val ioDispatcher: CoroutineDispatcher = Dispatchers.IO,
) : KeyBridge {
    constructor() : this(store = HardwareKeyStore, ioDispatcher = Dispatchers.IO)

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

    override suspend fun isHardwareKeySupported(): Boolean = withContext(ioDispatcher) {
        store.isHardwareKeySupported()
    }

    override suspend fun generateHardwareKey(keyId: String): HardwareKeyInfo = runBridgeCall {
        toBridgeInfo(store.generateHardwareKey(keyId))
    }

    override suspend fun getHardwarePublicKey(keyId: String): HardwareKeyInfo? = runBridgeCall {
        store.getHardwarePublicKey(keyId)?.let(::toBridgeInfo)
    }

    override suspend fun signHardwareKey(keyId: String, payload: ByteArray): ByteArray =
        runBridgeCall {
            store.signHardwareKey(keyId, payload)
        }

    override suspend fun ecdhHardwareKey(
        keyId: String,
        peerUncompressedPub65: ByteArray,
    ): ByteArray = runBridgeCall {
        store.ecdhHardwareKey(keyId, peerUncompressedPub65)
    }

    override suspend fun deleteHardwareKey(keyId: String) {
        runBridgeCall {
            store.deleteHardwareKey(keyId)
        }
    }

    private suspend fun <T> runBridgeCall(block: () -> T): T = withContext(ioDispatcher) {
        try {
            block()
        } catch (e: HardwareKeyStoreException) {
            throw KeyBridgeError(
                code = e.code,
                message = e.message,
                details = null,
            )
        } catch (e: KeyBridgeError) {
            throw e
        } catch (e: Throwable) {
            throw KeyBridgeError(
                code = "hardware_key_error",
                message = e.message ?: e.javaClass.simpleName,
                details = null,
            )
        }
    }

    private fun toBridgeInfo(record: HardwareKeyRecord): HardwareKeyInfo = HardwareKeyInfo(
        keyId = record.keyId,
        publicKeyOpenSSH = record.publicKeyOpenSSH,
        fingerprintSha256 = record.fingerprintSha256,
        backing = record.backing,
    )
}

package sh.tunn.app

import android.net.VpnService
import android.os.ParcelFileDescriptor
import android.util.Log
import androidx.annotation.Keep

/**
 * Callback invoked from JNI when Go reports a TUN exit status transition.
 */
@Keep
fun interface TunnVpnStatusCallback {
    @Keep
    fun onStatusChanged(tunId: String, node: String, status: String)
}

/**
 * Callback invoked synchronously from JNI (on arbitrary Go OS threads) when
 * `libtunn.so` needs a NIST P-256 ECDSA signature (canonical ASN.1 DER X9.62)
 * or a 32-byte raw P-256 ECDH shared secret from Android Keystore.
 *
 * Returning `null` signals an error to the C trampoline without relying on
 * JNI exception propagation.
 */
@Keep
interface TunnHardwareKeyCallback {
    @Keep
    fun sign(keyId: String, payload: ByteArray): ByteArray?

    @Keep
    fun ecdh(keyId: String, peerUncompressedPub65: ByteArray): ByteArray?
}

/**
 * Abstraction over the JNI calls into `libtunn_vpn_jni.so` / `libtunn.so` so
 * JVM unit tests can substitute a fake without loading native shared libraries.
 */
internal interface TunnVpnNativeApi {
    fun registerProtect(vpnService: VpnService): Boolean
    fun clearProtect()
    fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean
    fun clearStatusCallback()
    fun registerHardwareCallbacks(callback: TunnHardwareKeyCallback): Boolean = true
    fun clearHardwareCallbacks() {}
    fun networkConfig(): String
    fun startJson(fd: Int, keyPEM: String, configJSON: String): String
    fun stop(id: String): String
    fun updateNodes(id: String, nodesJSON: String): String
    fun setExit(id: String, nodeName: String): String
    fun setRoutePolicy(id: String, policy: String): String
    fun setRewriteHosts(id: String, originsJSON: String): String
    fun setUpstreamDNS(id: String, upstreamDNS: String): String = """{"ok":true}"""
    fun notifyNetworkChange(id: String): String = """{"ok":true}"""
    fun status(id: String): String
    fun setPlatformInterfaces(interfacesJSON: String): String = """{"ok":true}"""
    fun setNat64Prefix(prefix: String): String = """{"ok":true}"""
}

/**
 * Production JNI bridge to `libtunn_vpn_jni.so`, which dynamically resolves
 * `tunn_tun_*` and `tunn_set_hardware_*` symbols from `libtunn.so`.
 */
object TunnVpnNative : TunnVpnNativeApi {
    private const val TAG = "TunnVpnNative"

    @Volatile
    private var librariesLoaded = false
    private val loadLock = Any()

    private fun ensureLoaded(): Boolean {
        if (librariesLoaded) return true
        synchronized(loadLock) {
            if (librariesLoaded) return true
            return try {
                // Load Go's libtunn.so first so dlopen("libtunn.so") in the JNI
                // bridge resolves the already-loaded image cleanly.
                System.loadLibrary("tunn")
                System.loadLibrary("tunn_vpn_jni")
                librariesLoaded = true
                true
            } catch (t: Throwable) {
                Log.e(TAG, "Failed to load native VPN libraries", t)
                false
            }
        }
    }

    override fun registerProtect(vpnService: VpnService): Boolean {
        if (!ensureLoaded()) return false
        return nativeRegisterProtect(vpnService)
    }

    override fun clearProtect() {
        if (!librariesLoaded) return
        nativeClearProtect()
    }

    override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean {
        if (!ensureLoaded()) return false
        return nativeRegisterStatusCallback(callback)
    }

    override fun clearStatusCallback() {
        if (!librariesLoaded) return
        nativeClearStatusCallback()
    }

    override fun registerHardwareCallbacks(callback: TunnHardwareKeyCallback): Boolean {
        if (!ensureLoaded()) return false
        return nativeRegisterHardwareCallbacks(callback)
    }

    override fun clearHardwareCallbacks() {
        if (!librariesLoaded) return
        nativeClearHardwareCallbacks()
    }

    override fun networkConfig(): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeNetworkConfig()
    }

    override fun startJson(fd: Int, keyPEM: String, configJSON: String): String {
        if (!ensureLoaded()) {
            if (fd >= 0) {
                runCatching { ParcelFileDescriptor.adoptFd(fd).close() }
            }
            return """{"error":"native VPN libraries unavailable"}"""
        }
        return nativeStartJson(fd = fd, keyPEM = keyPEM, configJSON = configJSON)
    }

    override fun stop(id: String): String {
        if (!ensureLoaded()) return """{"ok":true}"""
        return nativeStop(id)
    }

    override fun updateNodes(id: String, nodesJSON: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeUpdateNodes(id, nodesJSON)
    }

    override fun setExit(id: String, nodeName: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetExit(id, nodeName)
    }

    override fun setRoutePolicy(id: String, policy: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetRoutePolicy(id, policy)
    }

    override fun setRewriteHosts(id: String, originsJSON: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetRewriteHosts(id, originsJSON)
    }

    override fun setUpstreamDNS(id: String, upstreamDNS: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetUpstreamDNS(id, upstreamDNS)
    }

    override fun notifyNetworkChange(id: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeNotifyNetworkChange(id)
    }

    override fun status(id: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeStatus(id)
    }

    override fun setPlatformInterfaces(interfacesJSON: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetPlatformInterfaces(interfacesJSON)
    }

    override fun setNat64Prefix(prefix: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeSetNat64Prefix(prefix)
    }

    private external fun nativeRegisterProtect(vpnService: VpnService): Boolean
    private external fun nativeClearProtect()
    private external fun nativeRegisterStatusCallback(callback: TunnVpnStatusCallback): Boolean
    private external fun nativeClearStatusCallback()
    private external fun nativeRegisterHardwareCallbacks(callback: TunnHardwareKeyCallback): Boolean
    private external fun nativeClearHardwareCallbacks()
    private external fun nativeNetworkConfig(): String
    private external fun nativeStartJson(fd: Int, keyPEM: String, configJSON: String): String
    private external fun nativeStop(id: String): String
    private external fun nativeUpdateNodes(id: String, nodesJSON: String): String
    private external fun nativeSetExit(id: String, nodeName: String): String
    private external fun nativeSetRoutePolicy(id: String, policy: String): String
    private external fun nativeSetRewriteHosts(id: String, originsJSON: String): String
    private external fun nativeSetUpstreamDNS(id: String, upstreamDNS: String): String
    private external fun nativeNotifyNetworkChange(id: String): String
    private external fun nativeStatus(id: String): String
    private external fun nativeSetPlatformInterfaces(interfacesJSON: String): String
    private external fun nativeSetNat64Prefix(prefix: String): String
}

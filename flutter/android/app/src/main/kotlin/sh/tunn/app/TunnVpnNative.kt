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
 * Abstraction over the JNI calls into `libtunn_vpn_jni.so` / `libtunn.so` so
 * JVM unit tests can substitute a fake without loading native shared libraries.
 */
internal interface TunnVpnNativeApi {
    fun registerProtect(vpnService: VpnService): Boolean
    fun clearProtect()
    fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean
    fun clearStatusCallback()
    fun start(
        fd: Int,
        mtu: Int,
        relay: String,
        keyPEM: String,
        hostKeyLine: String,
        nodesJSON: String,
        exitNode: String,
        routePolicy: String,
        upstreamDNS: String = "",
    ): String

    fun stop(id: String): String
    fun updateNodes(id: String, nodesJSON: String): String
    fun setExit(id: String, nodeName: String): String
    fun setRoutePolicy(id: String, policy: String): String
    fun setRewriteHosts(id: String, originsJSON: String): String
    fun notifyNetworkChange(id: String): String = """{"ok":true}"""
    fun status(id: String): String
}

/**
 * Production JNI bridge to `libtunn_vpn_jni.so`, which dynamically resolves
 * `tunn_tun_*` symbols from `libtunn.so`.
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

    override fun start(
        fd: Int,
        mtu: Int,
        relay: String,
        keyPEM: String,
        hostKeyLine: String,
        nodesJSON: String,
        exitNode: String,
        routePolicy: String,
        upstreamDNS: String,
    ): String {
        if (!ensureLoaded()) {
            if (fd >= 0) {
                runCatching { ParcelFileDescriptor.adoptFd(fd).close() }
            }
            return """{"error":"native VPN libraries unavailable"}"""
        }
        return nativeStart(
            fd = fd,
            mtu = mtu,
            relay = relay,
            keyPEM = keyPEM,
            hostKeyLine = hostKeyLine,
            nodesJSON = nodesJSON,
            exitNode = exitNode,
            routePolicy = routePolicy,
            upstreamDNS = upstreamDNS,
        )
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

    override fun notifyNetworkChange(id: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeNotifyNetworkChange(id)
    }

    override fun status(id: String): String {
        if (!ensureLoaded()) return """{"error":"native VPN libraries unavailable"}"""
        return nativeStatus(id)
    }

    private external fun nativeRegisterProtect(vpnService: VpnService): Boolean
    private external fun nativeClearProtect()
    private external fun nativeRegisterStatusCallback(callback: TunnVpnStatusCallback): Boolean
    private external fun nativeClearStatusCallback()
    private external fun nativeStart(
        fd: Int,
        mtu: Int,
        relay: String,
        keyPEM: String,
        hostKeyLine: String,
        nodesJSON: String,
        exitNode: String,
        routePolicy: String,
        upstreamDNS: String,
    ): String

    private external fun nativeStop(id: String): String
    private external fun nativeUpdateNodes(id: String, nodesJSON: String): String
    private external fun nativeSetExit(id: String, nodeName: String): String
    private external fun nativeSetRoutePolicy(id: String, policy: String): String
    private external fun nativeSetRewriteHosts(id: String, originsJSON: String): String
    private external fun nativeNotifyNetworkChange(id: String): String
    private external fun nativeStatus(id: String): String
}

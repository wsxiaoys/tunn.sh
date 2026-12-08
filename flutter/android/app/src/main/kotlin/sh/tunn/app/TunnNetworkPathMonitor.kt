package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Handler
import android.os.Looper
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.EventChannel

/**
 * Immutable snapshot of the active Android default network used to produce a
 * deterministic path fingerprint.
 */
data class NetworkPathSnapshot(
    val networkHandle: Long,
    val interfaceName: String,
    val linkAddresses: List<String>,
    val routes: List<String>,
    val capabilities: Set<String>,
) {
    fun fingerprint(): String {
        val sortedAddrs = linkAddresses.sorted().joinToString(",")
        val sortedRoutes = routes.sorted().joinToString(",")
        val sortedCaps = capabilities.sorted().joinToString(",")
        return "net=$networkHandle|if=$interfaceName|addr=$sortedAddrs|rt=$sortedRoutes|cap=$sortedCaps"
    }
}

/**
 * Abstraction over Android's main-thread [Handler] so [NetworkPathTracker]
 * debounce behavior can be unit-tested deterministically on the JVM.
 */
interface NetworkPathScheduler {
    fun schedule(delayMs: Long, task: Runnable)
    fun cancelAll()
}

private class MainHandlerScheduler(
    private val handler: Handler = Handler(Looper.getMainLooper()),
) : NetworkPathScheduler {
    private var pending: Runnable? = null

    @Synchronized
    override fun schedule(delayMs: Long, task: Runnable) {
        pending?.let { handler.removeCallbacks(it) }
        pending = task
        handler.postDelayed(task, delayMs)
    }

    @Synchronized
    override fun cancelAll() {
        pending?.let { handler.removeCallbacks(it) }
        pending = null
    }
}

/**
 * Pure state machine that coalesces Android's default-network callback burst
 * (`onAvailable` + `onCapabilitiesChanged` + `onLinkPropertiesChanged`) with a
 * 75 ms debounce, skips the initial baseline snapshot, and emits only when the
 * settled available network's fingerprint changes.
 */
class NetworkPathTracker(
    private val debounceMs: Long = DEFAULT_DEBOUNCE_MS,
    private val scheduler: NetworkPathScheduler,
    private val onEmit: (String) -> Unit,
) {
    private var currentHandle: Long? = null
    private var interfaceName: String = ""
    private var linkAddresses: List<String> = emptyList()
    private var routes: List<String> = emptyList()
    private var capabilities: Set<String> = emptySet()
    private var available: Boolean = false

    private var initialized: Boolean = false
    private var lastFingerprint: String? = null

    @Synchronized
    fun onAvailable(networkHandle: Long) {
        if (currentHandle != networkHandle) {
            resetCurrentNetworkLocked(networkHandle)
        }
        available = true
        scheduleSettleLocked()
    }

    @Synchronized
    fun onCapabilitiesChanged(networkHandle: Long, capabilities: Set<String>) {
        if (currentHandle != networkHandle) {
            resetCurrentNetworkLocked(networkHandle)
            available = true
        }
        this.capabilities = capabilities
        scheduleSettleLocked()
    }

    @Synchronized
    fun onLinkPropertiesChanged(
        networkHandle: Long,
        interfaceName: String,
        linkAddresses: List<String>,
        routes: List<String>,
    ) {
        if (currentHandle != networkHandle) {
            resetCurrentNetworkLocked(networkHandle)
            available = true
        }
        this.interfaceName = interfaceName
        this.linkAddresses = linkAddresses
        this.routes = routes
        scheduleSettleLocked()
    }

    @Synchronized
    fun onLost(networkHandle: Long) {
        if (currentHandle == null || currentHandle == networkHandle) {
            available = false
            currentHandle = null
            interfaceName = ""
            linkAddresses = emptyList()
            routes = emptyList()
            capabilities = emptySet()
            scheduler.cancelAll()
            if (initialized) {
                lastFingerprint = LOST_FINGERPRINT
            }
        }
    }

    @Synchronized
    fun markInitiallyOffline() {
        if (!initialized) {
            initialized = true
            lastFingerprint = LOST_FINGERPRINT
        }
    }

    @Synchronized
    fun reset() {
        scheduler.cancelAll()
        currentHandle = null
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptySet()
        available = false
        initialized = false
        lastFingerprint = null
    }

    private fun resetCurrentNetworkLocked(networkHandle: Long) {
        currentHandle = networkHandle
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptySet()
    }

    private fun scheduleSettleLocked() {
        scheduler.schedule(debounceMs, Runnable { settle() })
    }

    private fun settle() {
        val toEmit: String? = synchronized(this) {
            val handle = currentHandle
            if (!available || handle == null) {
                return@synchronized null
            }
            val fp = NetworkPathSnapshot(
                networkHandle = handle,
                interfaceName = interfaceName,
                linkAddresses = linkAddresses,
                routes = routes,
                capabilities = capabilities,
            ).fingerprint()
            if (!initialized) {
                initialized = true
                lastFingerprint = fp
                return@synchronized null
            }
            if (fp != lastFingerprint) {
                lastFingerprint = fp
                fp
            } else {
                null
            }
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    companion object {
        const val DEFAULT_DEBOUNCE_MS = 75L
        const val LOST_FINGERPRINT = "lost"
    }
}

/**
 * Streams Android default-network path changes to Dart over
 * `sh.tunn/network_path` using [ConnectivityManager.registerDefaultNetworkCallback].
 */
class TunnNetworkPathMonitor(context: Context) : EventChannel.StreamHandler {
    private val appContext = context.applicationContext
    private val mainHandler = Handler(Looper.getMainLooper())
    private val scheduler = MainHandlerScheduler(mainHandler)
    private var eventChannel: EventChannel? = null
    private var eventSink: EventChannel.EventSink? = null
    @Volatile
    private var callback: ConnectivityManager.NetworkCallback? = null

    private val tracker = NetworkPathTracker(
        debounceMs = NetworkPathTracker.DEFAULT_DEBOUNCE_MS,
        scheduler = scheduler,
        onEmit = { fingerprint ->
            eventSink?.success(fingerprint)
        },
    )

    fun register(flutterEngine: FlutterEngine) {
        detach()
        val channel = EventChannel(
            flutterEngine.dartExecutor.binaryMessenger,
            CHANNEL_NAME,
        )
        channel.setStreamHandler(this)
        eventChannel = channel
    }

    fun detach() {
        stopMonitoring()
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        eventSink = null
    }

    override fun onListen(arguments: Any?, events: EventChannel.EventSink?) {
        stopMonitoring()
        eventSink = events
        if (events == null) return

        val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            ?: return

        val cb = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                if (callback !== this) return
                tracker.onAvailable(network.networkHandle)
            }

            override fun onCapabilitiesChanged(
                network: Network,
                networkCapabilities: NetworkCapabilities,
            ) {
                if (callback !== this) return
                tracker.onCapabilitiesChanged(
                    network.networkHandle,
                    extractCapabilities(networkCapabilities),
                )
            }

            override fun onLinkPropertiesChanged(
                network: Network,
                linkProperties: LinkProperties,
            ) {
                if (callback !== this) return
                tracker.onLinkPropertiesChanged(
                    networkHandle = network.networkHandle,
                    interfaceName = linkProperties.interfaceName ?: "",
                    linkAddresses = linkProperties.linkAddresses.map { it.toString() },
                    routes = linkProperties.routes.map { route ->
                        val gw = route.gateway?.hostAddress ?: "direct"
                        val iface = route.`interface` ?: ""
                        "${route.destination}->$gw@$iface"
                    },
                )
            }

            override fun onLost(network: Network) {
                if (callback !== this) return
                tracker.onLost(network.networkHandle)
            }
        }

        try {
            callback = cb
            cm.registerDefaultNetworkCallback(cb)
            if (cm.activeNetwork == null) {
                tracker.markInitiallyOffline()
            }
        } catch (_: SecurityException) {
            // Missing ACCESS_NETWORK_STATE; keep stream silent rather than crashing.
            callback = null
        } catch (_: RuntimeException) {
            callback = null
        }
    }

    override fun onCancel(arguments: Any?) {
        stopMonitoring()
        eventSink = null
    }

    private fun stopMonitoring() {
        val cb = callback
        callback = null
        if (cb != null) {
            val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            try {
                cm?.unregisterNetworkCallback(cb)
            } catch (_: IllegalArgumentException) {
                // Callback already unregistered.
            }
        }
        tracker.reset()
    }

    companion object {
        const val CHANNEL_NAME = "sh.tunn/network_path"

        private fun extractCapabilities(caps: NetworkCapabilities): Set<String> {
            val out = LinkedHashSet<String>()
            if (caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) {
                out.add("INTERNET")
            }
            if (caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_VALIDATED)) {
                out.add("VALIDATED")
            }
            if (caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_CAPTIVE_PORTAL)) {
                out.add("CAPTIVE_PORTAL")
            }
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)) {
                out.add("WIFI")
            }
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)) {
                out.add("CELLULAR")
            }
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) {
                out.add("VPN")
            }
            if (caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET)) {
                out.add("ETHERNET")
            }
            return out
        }
    }
}

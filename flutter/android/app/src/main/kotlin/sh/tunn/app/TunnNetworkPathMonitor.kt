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
import org.json.JSONArray
import org.json.JSONObject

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
    private var interfacesChannel: EventChannel? = null
    private var interfacesSink: EventChannel.EventSink? = null
    @Volatile
    private var callback: ConnectivityManager.NetworkCallback? = null

    private val interfacesStreamHandler = object : EventChannel.StreamHandler {
        override fun onListen(arguments: Any?, events: EventChannel.EventSink?) {
            interfacesSink = events
            if (events == null) {
                stopMonitoringIfIdle()
                return
            }
            ensureMonitoring()
            emitInterfacesSnapshot()
        }

        override fun onCancel(arguments: Any?) {
            interfacesSink = null
            stopMonitoringIfIdle()
        }
    }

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

        val ifChannel = EventChannel(
            flutterEngine.dartExecutor.binaryMessenger,
            INTERFACES_CHANNEL_NAME,
        )
        ifChannel.setStreamHandler(interfacesStreamHandler)
        interfacesChannel = ifChannel
    }

    fun detach() {
        stopMonitoring()
        eventChannel?.setStreamHandler(null)
        eventChannel = null
        eventSink = null
        interfacesChannel?.setStreamHandler(null)
        interfacesChannel = null
        interfacesSink = null
    }

    override fun onListen(arguments: Any?, events: EventChannel.EventSink?) {
        eventSink = events
        if (events == null) {
            stopMonitoringIfIdle()
            return
        }
        ensureMonitoring()
    }

    override fun onCancel(arguments: Any?) {
        eventSink = null
        stopMonitoringIfIdle()
    }

    private fun ensureMonitoring() {
        if (callback != null) return
        val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            ?: return
        tracker.reset()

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
                emitInterfacesSnapshot()
            }

            override fun onLost(network: Network) {
                if (callback !== this) return
                tracker.onLost(network.networkHandle)
                emitInterfacesSnapshot()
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

    private fun stopMonitoringIfIdle() {
        if (eventSink == null && interfacesSink == null) {
            stopMonitoring()
        }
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

    private fun emitInterfacesSnapshot() {
        mainHandler.post {
            val sink = interfacesSink ?: return@post
            val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                ?: return@post
            sink.success(buildInterfacesJson(cm))
        }
    }

    @Suppress("DEPRECATION")
    private fun buildInterfacesJson(cm: ConnectivityManager): String {
        val arr = JSONArray()
        val activeNet = try {
            cm.activeNetwork
        } catch (_: SecurityException) {
            null
        } catch (_: RuntimeException) {
            null
        }
        val networks = LinkedHashSet<Network>()
        if (activeNet != null) {
            networks.add(activeNet)
        }
        try {
            cm.allNetworks.forEach { networks.add(it) }
        } catch (_: SecurityException) {
            // Fall back to activeNetwork only.
        } catch (_: RuntimeException) {
            // Fall back to activeNetwork only.
        }
        val seenNames = HashSet<String>()
        for (net in networks) {
            val lp = try {
                cm.getLinkProperties(net)
            } catch (_: RuntimeException) {
                null
            } ?: continue
            val name = lp.interfaceName ?: continue
            if (name.isEmpty() || !seenNames.add(name)) continue
            val caps = try {
                cm.getNetworkCapabilities(net)
            } catch (_: RuntimeException) {
                null
            }
            val addrs = JSONArray()
            for (la in lp.linkAddresses) {
                val host = la.address?.hostAddress ?: continue
                addrs.put("$host/${la.prefixLength}")
            }
            val obj = JSONObject()
            obj.put("name", name)
            obj.put("addrs", addrs)
            obj.put("is_default", net == activeNet)
            obj.put("is_up", true)
            obj.put("is_loopback", false)
            obj.put(
                "is_point_to_point",
                caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true,
            )
            arr.put(obj)
        }
        return arr.toString()
    }

    companion object {
        const val CHANNEL_NAME = "sh.tunn/network_path"
        const val INTERFACES_CHANNEL_NAME = "sh.tunn/network_interfaces"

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

package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Handler
import android.os.Looper
import io.flutter.embedding.engine.FlutterEngine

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
 * 75 ms debounce and emits raw [BridgeNetworkPathSnapshot] values.
 *
 * The first settled snapshot (or initial offline state) is emitted with
 * `isInitial = true` so Dart seeds its canonical baseline without triggering a
 * rebind; subsequent changes and `onLost` transitions are emitted with
 * `isInitial = false` only when raw snapshot fields change.
 */
class NetworkPathTracker(
    private val debounceMs: Long = DEFAULT_DEBOUNCE_MS,
    private val scheduler: NetworkPathScheduler,
    private val onEmit: (BridgeNetworkPathSnapshot) -> Unit,
) {
    private var currentHandle: Long? = null
    private var interfaceName: String = ""
    private var linkAddresses: List<String> = emptyList()
    private var routes: List<String> = emptyList()
    private var capabilities: List<String> = emptyList()
    private var available: Boolean = false

    private var initialized: Boolean = false
    private var lastSnapshot: BridgeNetworkPathSnapshot? = null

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
        this.capabilities = capabilities.toList()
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

    fun onLost(networkHandle: Long) {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            if (currentHandle != null && currentHandle != networkHandle) {
                return@synchronized null
            }
            available = false
            currentHandle = null
            interfaceName = ""
            linkAddresses = emptyList()
            routes = emptyList()
            capabilities = emptyList()
            scheduler.cancelAll()
            if (!initialized) {
                return@synchronized null
            }
            val lost = lostSnapshot(isInitial = false)
            if (lastSnapshot != lost) {
                lastSnapshot = lost
                lost
            } else {
                null
            }
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    fun markInitiallyOffline() {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            if (initialized) {
                return@synchronized null
            }
            initialized = true
            lastSnapshot = lostSnapshot(isInitial = false)
            lostSnapshot(isInitial = true)
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    @Synchronized
    fun currentBaselineSnapshot(): BridgeNetworkPathSnapshot? =
        lastSnapshot?.copy(isInitial = true)

    @Synchronized
    fun reset() {
        scheduler.cancelAll()
        currentHandle = null
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptyList()
        available = false
        initialized = false
        lastSnapshot = null
    }

    private fun resetCurrentNetworkLocked(networkHandle: Long) {
        currentHandle = networkHandle
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptyList()
    }

    private fun scheduleSettleLocked() {
        scheduler.schedule(debounceMs, Runnable { settle() })
    }

    private fun settle() {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            val handle = currentHandle
            if (!available || handle == null) {
                return@synchronized null
            }
            val normalized = BridgeNetworkPathSnapshot(
                status = BridgeNetworkPathStatus.SATISFIED,
                isInitial = false,
                networkHandle = handle,
                primaryInterface = null,
                interfaces = if (interfaceName.isEmpty()) emptyList() else listOf(interfaceName),
                gateways = emptyList(),
                linkAddresses = linkAddresses,
                routes = routes,
                capabilities = capabilities,
                isExpensive = null,
                isConstrained = null,
            )
            if (!initialized) {
                initialized = true
                lastSnapshot = normalized
                return@synchronized normalized.copy(isInitial = true)
            }
            if (normalized != lastSnapshot) {
                lastSnapshot = normalized
                normalized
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

        fun lostSnapshot(isInitial: Boolean): BridgeNetworkPathSnapshot =
            BridgeNetworkPathSnapshot(
                status = BridgeNetworkPathStatus.LOST,
                isInitial = isInitial,
                networkHandle = null,
                primaryInterface = null,
                interfaces = emptyList(),
                gateways = emptyList(),
                linkAddresses = emptyList(),
                routes = emptyList(),
                capabilities = emptyList(),
                isExpensive = null,
                isConstrained = null,
            )
    }
}

/**
 * Streams raw Android default-network path snapshots and interface lists to
 * Dart over Pigeon's `TunnNetworkEventApi` using
 * [ConnectivityManager.registerDefaultNetworkCallback].
 */
class TunnNetworkPathMonitor(context: Context) : NetworkPathEventsStreamHandler() {
    private val appContext = context.applicationContext
    private val mainHandler = Handler(Looper.getMainLooper())
    private val scheduler = MainHandlerScheduler(mainHandler)
    private var eventChannel: NetworkPathEventsEventChannel? = null
    private var eventSink: PigeonEventSink<BridgeNetworkPathSnapshot>? = null
    private var interfacesChannel: NetworkInterfacesEventsEventChannel? = null
    private var interfacesSink: PigeonEventSink<BridgeNetworkInterfacesSnapshot>? = null
    @Volatile
    private var callback: ConnectivityManager.NetworkCallback? = null

    private val interfacesStreamHandler = object : NetworkInterfacesEventsStreamHandler() {
        override fun onListen(
            p0: Any?,
            sink: PigeonEventSink<BridgeNetworkInterfacesSnapshot>,
        ) {
            interfacesSink = sink
            ensureMonitoring()
            emitInterfacesSnapshot()
        }

        override fun onCancel(p0: Any?) {
            interfacesSink = null
            stopMonitoringIfIdle()
        }
    }

    private val tracker = NetworkPathTracker(
        debounceMs = NetworkPathTracker.DEFAULT_DEBOUNCE_MS,
        scheduler = scheduler,
        onEmit = { snapshot ->
            if (Looper.myLooper() == Looper.getMainLooper()) {
                eventSink?.success(snapshot)
            } else {
                mainHandler.post {
                    eventSink?.success(snapshot)
                }
            }
        },
    )

    fun register(flutterEngine: FlutterEngine) {
        detach()
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        eventChannel = NetworkPathEventsStreamHandler.register(
            messenger = messenger,
            streamHandler = this,
        )
        interfacesChannel = NetworkInterfacesEventsStreamHandler.register(
            messenger = messenger,
            streamHandler = interfacesStreamHandler,
        )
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

    override fun onListen(
        p0: Any?,
        sink: PigeonEventSink<BridgeNetworkPathSnapshot>,
    ) {
        eventSink = sink
        val alreadyMonitoring = callback != null
        ensureMonitoring()
        if (alreadyMonitoring) {
            tracker.currentBaselineSnapshot()?.let { sink.success(it) }
        }
    }

    override fun onCancel(p0: Any?) {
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
            sink.success(buildInterfacesSnapshot(cm))
        }
    }

    @Suppress("DEPRECATION")
    private fun buildInterfacesSnapshot(cm: ConnectivityManager): BridgeNetworkInterfacesSnapshot {
        val out = ArrayList<BridgeNetworkInterface>()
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
            val addrs = ArrayList<String>()
            for (la in lp.linkAddresses) {
                val host = la.address?.hostAddress ?: continue
                addrs.add("$host/${la.prefixLength}")
            }
            out.add(
                BridgeNetworkInterface(
                    name = name,
                    addrs = addrs,
                    isDefault = net == activeNet,
                    isUp = true,
                    isLoopback = false,
                    isPointToPoint = caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true,
                ),
            )
        }
        return BridgeNetworkInterfacesSnapshot(interfaces = out)
    }

    companion object {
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

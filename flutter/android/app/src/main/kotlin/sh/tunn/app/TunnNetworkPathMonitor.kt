package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Handler
import android.os.Looper
import io.flutter.embedding.engine.FlutterEngine
import java.util.concurrent.atomic.AtomicLong

/**
 * Handle returned by [NetworkPathScheduler.schedule] to cancel a pending task.
 */
fun interface NetworkPathCancellable {
    fun cancel()
}

/**
 * Abstraction over Android's main-thread [Handler] so [NetworkPathTracker]
 * bounded coalescing behavior can be unit-tested deterministically on the JVM.
 */
interface NetworkPathScheduler {
    fun schedule(delayMs: Long, task: Runnable): NetworkPathCancellable
}

private class MainHandlerScheduler(
    private val handler: Handler = Handler(Looper.getMainLooper()),
) : NetworkPathScheduler {
    override fun schedule(delayMs: Long, task: Runnable): NetworkPathCancellable {
        handler.postDelayed(task, delayMs)
        return NetworkPathCancellable { handler.removeCallbacks(task) }
    }
}

/**
 * Pure bounded trailing-edge burst coalescer for Android's default-network
 * callback burst (`onAvailable` + `onCapabilitiesChanged` +
 * `onLinkPropertiesChanged`).
 *
 * Each callback resets the trailing quiet window ([debounceMs]) while keeping
 * a bounded [maxWaitMs] cap from the first callback in the burst so continuous
 * callback storms can never starve emission. Baseline seeding and deduplication
 * live solely in Dart (`NativeNetworkConnectivity`).
 */
class NetworkPathTracker(
    private val debounceMs: Long = DEFAULT_DEBOUNCE_MS,
    private val maxWaitMs: Long = DEFAULT_MAX_WAIT_MS,
    private val scheduler: NetworkPathScheduler,
    private val onEmit: (BridgeNetworkPathSnapshot) -> Unit,
) {
    private var currentHandle: Long? = null
    private var interfaceName: String = ""
    private var linkAddresses: List<String> = emptyList()
    private var routes: List<String> = emptyList()
    private var capabilities: List<String> = emptyList()
    private var available: Boolean = false

    private var lastEmitted: BridgeNetworkPathSnapshot? = null
    private var debounceTask: NetworkPathCancellable? = null
    private var maxWaitTask: NetworkPathCancellable? = null
    private var burstSeq: Long = 0L
    private var debounceSeq: Long = 0L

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
            cancelTimersLocked()
            val lost = lostSnapshot()
            lastEmitted = lost
            lost
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    fun markInitiallyOffline() {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            if (currentHandle != null || lastEmitted != null) {
                return@synchronized null
            }
            val lost = lostSnapshot()
            lastEmitted = lost
            lost
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    @Synchronized
    fun currentSnapshot(): BridgeNetworkPathSnapshot? = lastEmitted

    @Synchronized
    fun reset() {
        cancelTimersLocked()
        currentHandle = null
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptyList()
        available = false
        lastEmitted = null
    }

    private fun resetCurrentNetworkLocked(networkHandle: Long) {
        currentHandle = networkHandle
        interfaceName = ""
        linkAddresses = emptyList()
        routes = emptyList()
        capabilities = emptyList()
    }

    private fun cancelTimersLocked() {
        burstSeq++
        debounceSeq++
        debounceTask?.cancel()
        debounceTask = null
        maxWaitTask?.cancel()
        maxWaitTask = null
    }

    private fun scheduleSettleLocked() {
        val effectiveMaxWait = maxOf(debounceMs, maxWaitMs)
        if (maxWaitTask == null) {
            burstSeq++
            debounceSeq++
            val bSeq = burstSeq
            val dSeq = debounceSeq
            debounceTask = scheduler.schedule(debounceMs, Runnable { settleDebounce(bSeq, dSeq) })
            maxWaitTask = scheduler.schedule(effectiveMaxWait, Runnable { settleMaxWait(bSeq) })
        } else {
            debounceSeq++
            val bSeq = burstSeq
            val dSeq = debounceSeq
            debounceTask?.cancel()
            debounceTask = scheduler.schedule(debounceMs, Runnable { settleDebounce(bSeq, dSeq) })
        }
    }

    private fun settleDebounce(expectedBurstSeq: Long, expectedDebounceSeq: Long) {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            if (burstSeq != expectedBurstSeq || debounceSeq != expectedDebounceSeq) {
                return@synchronized null
            }
            settleLocked()
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    private fun settleMaxWait(expectedBurstSeq: Long) {
        val toEmit: BridgeNetworkPathSnapshot? = synchronized(this) {
            if (burstSeq != expectedBurstSeq) {
                return@synchronized null
            }
            settleLocked()
        }
        if (toEmit != null) {
            onEmit(toEmit)
        }
    }

    private fun settleLocked(): BridgeNetworkPathSnapshot? {
        cancelTimersLocked()
        val handle = currentHandle
        if (!available || handle == null) {
            return null
        }
        val snapshot = BridgeNetworkPathSnapshot(
            status = BridgeNetworkPathStatus.SATISFIED,
            networkHandle = handle,
            primaryInterface = null,
            interfaces = if (interfaceName.isEmpty()) emptyList() else listOf(interfaceName),
            gateways = emptyList(),
            linkAddresses = linkAddresses,
            routes = routes,
            capabilities = capabilities,
            isExpensive = null,
            isConstrained = null,
            interfacesSnapshot = null,
        )
        lastEmitted = snapshot
        return snapshot
    }

    companion object {
        const val DEFAULT_DEBOUNCE_MS = 75L
        const val DEFAULT_MAX_WAIT_MS = 250L

        fun lostSnapshot(): BridgeNetworkPathSnapshot =
            BridgeNetworkPathSnapshot(
                status = BridgeNetworkPathStatus.LOST,
                networkHandle = null,
                primaryInterface = null,
                interfaces = emptyList(),
                gateways = emptyList(),
                linkAddresses = emptyList(),
                routes = emptyList(),
                capabilities = emptyList(),
                isExpensive = null,
                isConstrained = null,
                interfacesSnapshot = null,
            )
    }
}

/**
 * Streams raw Android default-network path snapshots and interface lists to
 * Dart over Pigeon's `TunnNetworkEventApi` using
 * [ConnectivityManager.registerDefaultNetworkCallback].
 */
class TunnNetworkPathMonitor internal constructor(
    context: Context,
    private val scheduler: NetworkPathScheduler,
    private val isMainThread: () -> Boolean,
    private val postMain: (() -> Unit) -> Unit,
) : NetworkPathEventsStreamHandler() {
    constructor(context: Context) : this(
        context = context,
        mainHandler = Handler(Looper.getMainLooper()),
    )

    private constructor(
        context: Context,
        mainHandler: Handler,
    ) : this(
        context = context,
        scheduler = MainHandlerScheduler(mainHandler),
        isMainThread = { Looper.myLooper() == Looper.getMainLooper() },
        postMain = { block -> mainHandler.post(block) },
    )

    private val appContext = context.applicationContext
    private var eventChannel: NetworkPathEventsEventChannel? = null
    @Volatile
    private var eventSink: PigeonEventSink<BridgeNetworkPathSnapshot>? = null
    private val eventSinkGeneration = AtomicLong(0L)
    private var interfacesChannel: NetworkInterfacesEventsEventChannel? = null
    @Volatile
    private var interfacesSink: PigeonEventSink<BridgeNetworkInterfacesSnapshot>? = null
    private val interfacesSinkGeneration = AtomicLong(0L)
    @Volatile
    private var callback: ConnectivityManager.NetworkCallback? = null

    internal val interfacesStreamHandler = object : NetworkInterfacesEventsStreamHandler() {
        override fun onListen(
            p0: Any?,
            sink: PigeonEventSink<BridgeNetworkInterfacesSnapshot>,
        ) {
            interfacesSink = sink
            interfacesSinkGeneration.incrementAndGet()
            ensureMonitoring()
            emitInterfacesSnapshot()
        }

        override fun onCancel(p0: Any?) {
            interfacesSink = null
            interfacesSinkGeneration.incrementAndGet()
            stopMonitoringIfIdle()
        }
    }

    private val tracker = NetworkPathTracker(
        debounceMs = NetworkPathTracker.DEFAULT_DEBOUNCE_MS,
        maxWaitMs = NetworkPathTracker.DEFAULT_MAX_WAIT_MS,
        scheduler = scheduler,
        onEmit = { snapshot ->
            val expectedGen = eventSinkGeneration.get()
            if (eventSink == null) return@NetworkPathTracker
            if (isMainThread()) {
                if (eventSinkGeneration.get() == expectedGen) {
                    val sink = eventSink ?: return@NetworkPathTracker
                    sink.success(attachInterfacesSnapshot(snapshot))
                }
            } else {
                postMain {
                    if (eventSinkGeneration.get() == expectedGen) {
                        val sink = eventSink ?: return@postMain
                        sink.success(attachInterfacesSnapshot(snapshot))
                    }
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
        eventSinkGeneration.incrementAndGet()
        interfacesChannel?.setStreamHandler(null)
        interfacesChannel = null
        interfacesSink = null
        interfacesSinkGeneration.incrementAndGet()
    }

    override fun onListen(
        p0: Any?,
        sink: PigeonEventSink<BridgeNetworkPathSnapshot>,
    ) {
        eventSink = sink
        eventSinkGeneration.incrementAndGet()
        val alreadyMonitoring = callback != null
        ensureMonitoring()
        if (alreadyMonitoring) {
            tracker.currentSnapshot()?.let { sink.success(attachInterfacesSnapshot(it)) }
        }
    }

    private fun attachInterfacesSnapshot(
        snapshot: BridgeNetworkPathSnapshot,
    ): BridgeNetworkPathSnapshot {
        val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
        return snapshot.copy(interfacesSnapshot = cm?.let { buildInterfacesSnapshot(it) })
    }

    override fun onCancel(p0: Any?) {
        eventSink = null
        eventSinkGeneration.incrementAndGet()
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
        } catch (_: SecurityException) {
            // Missing ACCESS_NETWORK_STATE; keep stream silent rather than crashing.
            callback = null
            return
        } catch (_: RuntimeException) {
            callback = null
            return
        }

        try {
            if (cm.activeNetwork == null) {
                tracker.markInitiallyOffline()
            }
        } catch (_: SecurityException) {
            // Callback is already registered; keep monitoring live rather than leaking it.
        } catch (_: RuntimeException) {
            // Callback is already registered; keep monitoring live rather than leaking it.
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
        val expectedGen = interfacesSinkGeneration.get()
        if (interfacesSink == null) return
        postMain {
            if (interfacesSinkGeneration.get() != expectedGen) return@postMain
            val sink = interfacesSink ?: return@postMain
            val cm = appContext.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
                ?: return@postMain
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

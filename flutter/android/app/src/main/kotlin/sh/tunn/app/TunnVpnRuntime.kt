package sh.tunn.app

import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.util.Log
import androidx.core.content.ContextCompat
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors

/**
 * Process-wide controller coordinating [TunnVpnService] and [TunnVpnBridge].
 * All blocking `libtunn` calls run on a dedicated single-threaded executor, and
 * all listener/callback notifications are dispatched on the Android main thread.
 */
internal object TunnVpnRuntime {
    private const val TAG = "TunnVpnRuntime"

    private data class PendingStart(
        val generation: Long,
        val params: TunnVpnStartParams,
        val callback: (Result<TunnVpnSnapshot>) -> Unit,
    )

    internal var nativeApi: TunnVpnNativeApi = TunnVpnNative
    internal var postMainOverride: ((() -> Unit) -> Unit)? = null
    internal var executorOverride: ((Runnable) -> Unit)? = null
    internal var startForegroundServiceOverride: ((Context, Intent) -> Unit)? = null
    internal var isProfileInstalledOverride: ((Context) -> Boolean)? = null
    internal var detectUpstreamDnsOverride: ((Context) -> String)? = null
    internal var detectPhysicalNetworkHandleOverride: ((Context) -> Long?)? = null
    internal var detectPhysicalNetworkSnapshotOverride: ((Context) -> TunnPhysicalNetworkSnapshot?)? = null

    private val lock = Any()
    private val defaultExecutor: ExecutorService = Executors.newSingleThreadExecutor { r ->
        Thread(r, "tunn-vpn-worker").apply { isDaemon = true }
    }
    private val mainHandler by lazy { Handler(Looper.getMainLooper()) }
    private val listeners = CopyOnWriteArraySet<(TunnVpnSnapshot) -> Unit>()

    private var generation: Long = 0L
    private var activeService: TunnVpnService? = null
    private var activeTunId: String? = null
    private var status: TunnVpnStatus = TunnVpnStatus.DISCONNECTED
    private var exitNode: String? = null
    private var exitStatus: String = ""
    private var routePolicy: String = ""
    private var lastError: String? = null

    private var pendingStart: PendingStart? = null

    internal fun resetForTest() {
        synchronized(lock) {
            generation = 0L
            activeService = null
            activeTunId = null
            status = TunnVpnStatus.DISCONNECTED
            exitNode = null
            exitStatus = ""
            routePolicy = ""
            lastError = null
            pendingStart = null
        }
        listeners.clear()
        nativeApi = TunnVpnNative
        postMainOverride = null
        executorOverride = null
        startForegroundServiceOverride = null
        isProfileInstalledOverride = null
        detectUpstreamDnsOverride = null
        detectPhysicalNetworkHandleOverride = null
        detectPhysicalNetworkSnapshotOverride = null
    }

    fun addListener(listener: (TunnVpnSnapshot) -> Unit) {
        listeners.add(listener)
    }

    fun removeListener(listener: (TunnVpnSnapshot) -> Unit) {
        listeners.remove(listener)
    }

    fun currentSnapshot(profileInstalled: Boolean): TunnVpnSnapshot = synchronized(lock) {
        snapshotLocked(profileInstalled)
    }

    fun queryState(profileInstalled: Boolean, callback: (TunnVpnSnapshot) -> Unit) {
        val tunId = synchronized(lock) {
            if (status == TunnVpnStatus.CONNECTED) activeTunId else null
        }
        if (tunId == null) {
            postMain { callback(currentSnapshot(profileInstalled)) }
            return
        }
        runOnWorker {
            val parsed = runCatching { TunnVpnJson.parseReply(nativeApi.status(tunId)) }.getOrNull()
            var serviceToNotify: TunnVpnService? = null
            var notifyGen = 0L
            val snap = synchronized(lock) {
                if (activeTunId == tunId && parsed != null && parsed.ok) {
                    val prevExitNode = exitNode
                    exitNode = parsed.node
                    exitStatus = parsed.status
                    if (parsed.policy != null) routePolicy = parsed.policy
                    if (prevExitNode != exitNode) {
                        serviceToNotify = activeService
                        notifyGen = generation
                    }
                }
                snapshotLocked(profileInstalled)
            }
            serviceToNotify?.let { postNotificationUpdate(it, notifyGen) }
            postMain { callback(snap) }
        }
    }

    fun requestStart(
        context: Context,
        params: TunnVpnStartParams,
        callback: (Result<TunnVpnSnapshot>) -> Unit,
    ) {
        val prevPending: PendingStart?
        val startGen: Long
        synchronized(lock) {
            startGen = ++generation
            prevPending = pendingStart
            pendingStart = PendingStart(
                generation = startGen,
                params = params,
                callback = callback,
            )
            status = TunnVpnStatus.CONNECTING
            exitNode = params.exitNode.takeIf { it.isNotEmpty() }
            exitStatus = ""
            routePolicy = params.routePolicy
            lastError = null
        }
        prevPending?.let { prev ->
            postMain {
                prev.callback(Result.failure(IllegalStateException("Superseded by a newer VPN start request.")))
            }
        }
        emitSnapshot(profileInstalled = true)

        val intent = Intent(context.applicationContext, TunnVpnService::class.java).apply {
            action = TunnVpnService.ACTION_START
        }
        try {
            val launcher = startForegroundServiceOverride
            if (launcher != null) {
                launcher(context.applicationContext, intent)
            } else {
                ContextCompat.startForegroundService(context.applicationContext, intent)
            }
        } catch (e: Exception) {
            var failedPending: PendingStart? = null
            var failedSnap: TunnVpnSnapshot? = null
            var oldTunId: String? = null
            var oldService: TunnVpnService? = null
            synchronized(lock) {
                if (generation == startGen && pendingStart?.generation == startGen) {
                    failedPending = pendingStart
                    pendingStart = null
                    oldTunId = activeTunId
                    activeTunId = null
                    oldService = activeService
                    activeService = null
                    status = TunnVpnStatus.DISCONNECTED
                    exitNode = null
                    exitStatus = ""
                    routePolicy = ""
                    lastError = e.message ?: "Failed to start VPN service."
                    failedSnap = snapshotLocked(profileInstalled = true)
                }
            }
            if (oldTunId != null || oldService != null) {
                runOnWorker {
                    oldTunId?.let { runCatching { nativeApi.stop(it) } }
                    if (isCurrentGeneration(startGen)) {
                        clearNativeCallbacks()
                    }
                }
            }
            oldService?.let { postStopForegroundIfCurrent(it, startGen) }
            failedSnap?.let { emitSnapshot(it) }
            failedPending?.let { p -> postMain { p.callback(Result.failure(e)) } }
        }
    }

    fun requestStop(context: Context, callback: () -> Unit) {
        val stopGen: Long
        val supersededPending: PendingStart?
        synchronized(lock) {
            stopGen = ++generation
            supersededPending = pendingStart
            pendingStart = null
        }
        supersededPending?.let { pending ->
            postMain {
                pending.callback(Result.failure(IllegalStateException("System VPN stopped before start completed.")))
            }
        }
        runOnWorker {
            val svc = synchronized(lock) { activeService }
            stopActiveTunnelLockedOnWorker(
                stopGen = stopGen,
                profileInstalled = isProfileInstalled(context),
            )
            if (svc != null) {
                postStopForegroundIfCurrent(svc, stopGen)
            } else if (isCurrentGeneration(stopGen)) {
                val intent = Intent(context.applicationContext, TunnVpnService::class.java).apply {
                    action = TunnVpnService.ACTION_STOP
                }
                runCatching { context.applicationContext.stopService(intent) }
            }
            postMain { callback() }
        }
    }

    fun updateNodes(nodesJSON: String, callback: (Result<Unit>) -> Unit) = runActiveOkRpc(
        defaultError = "Failed to update tunnel nodes.",
        rpc = { tunId -> nativeApi.updateNodes(tunId, nodesJSON) },
        callback = callback,
    )

    fun setExit(
        nodeName: String,
        profileInstalled: Boolean,
        callback: (Result<TunnVpnSnapshot>) -> Unit,
    ) {
        val tunId = synchronized(lock) { activeTunId }
        if (tunId == null) {
            postMain { callback(Result.failure(IllegalStateException("System VPN tunnel is not active."))) }
            return
        }
        runOnWorker {
            val raw = runCatching { nativeApi.setExit(tunId, nodeName) }.getOrElse { err ->
                reconcileAfterSetExitFailure(
                    tunId = tunId,
                    profileInstalled = profileInstalled,
                    fallbackClearToDirect = false,
                )
                postMain { callback(Result.failure(err)) }
                return@runOnWorker
            }
            val parsed = TunnVpnJson.parseReply(raw)
            if (!parsed.ok) {
                reconcileAfterSetExitFailure(
                    tunId = tunId,
                    profileInstalled = profileInstalled,
                    fallbackClearToDirect = nodeName.trim().isNotEmpty(),
                )
                postMain {
                    callback(Result.failure(IllegalStateException(parsed.error ?: "Failed to switch exit node.")))
                }
                return@runOnWorker
            }
            var serviceToNotify: TunnVpnService? = null
            var notifyGen = 0L
            val snap: TunnVpnSnapshot? = synchronized(lock) {
                if (activeTunId != tunId) {
                    null
                } else {
                    exitNode = parsed.node ?: nodeName.takeIf { it.isNotEmpty() }
                    exitStatus = parsed.status
                    if (parsed.policy != null) routePolicy = parsed.policy
                    lastError = null
                    serviceToNotify = activeService
                    notifyGen = generation
                    snapshotLocked(profileInstalled)
                }
            }
            if (snap == null) {
                postMain {
                    callback(Result.failure(IllegalStateException("System VPN tunnel is no longer active.")))
                }
                return@runOnWorker
            }
            serviceToNotify?.let { postNotificationUpdate(it, notifyGen) }
            emitSnapshot(snap)
            postMain { callback(Result.success(snap)) }
        }
    }

    fun setRoutePolicy(policy: String, callback: (Result<Unit>) -> Unit) = runActiveOkRpc(
        defaultError = "Failed to update route policy.",
        rpc = { tunId -> nativeApi.setRoutePolicy(tunId, policy) },
        onSuccessLocked = { parsed -> routePolicy = parsed.policy ?: policy },
        callback = callback,
    )

    fun setRewriteHosts(originsJSON: String, callback: (Result<Unit>) -> Unit) = runActiveOkRpc(
        defaultError = "Failed to update rewrite hosts.",
        rpc = { tunId -> nativeApi.setRewriteHosts(tunId, originsJSON) },
        callback = callback,
    )

    internal fun onServiceStart(service: TunnVpnService) {
        val pending: PendingStart?
        val currentGen: Long
        synchronized(lock) {
            activeService = service
            pending = pendingStart
            pendingStart = null
            currentGen = generation
        }
        if (pending == null) {
            // Started without pending params (e.g. OS restart); shut down cleanly
            // unless a newer start superseded us before the main thread runs.
            postStopForegroundIfCurrent(service, currentGen)
            return
        }

        runOnWorker {
            if (!isCurrentGeneration(pending.generation)) {
                postMain {
                    pending.callback(Result.failure(IllegalStateException("System VPN start was superseded.")))
                }
                return@runOnWorker
            }

            // Tear down any previous tunnel instance before opening a new TUN fd.
            val oldId = synchronized(lock) {
                val id = activeTunId
                activeTunId = null
                id
            }
            if (oldId != null) {
                runCatching { nativeApi.stop(oldId) }
            }

            if (!isCurrentGeneration(pending.generation)) {
                postMain {
                    pending.callback(Result.failure(IllegalStateException("System VPN start was superseded.")))
                }
                return@runOnWorker
            }

            val params = pending.params
            var pfdToClose: ParcelFileDescriptor? = null
            val (parsed, initialPhysicalHandle, initialUpstreamDNS) = try {
                if (!nativeApi.registerProtect(service)) {
                    failPendingStart(service, pending, "Failed to register Android VPN protect callback.")
                    return@runOnWorker
                }
                nativeApi.registerStatusCallback { tunId, node, exitStatus ->
                    onTunStatusChanged(tunId, node, exitStatus)
                }
                if (!TunnHardwareLibtunnCallbacks.register(nativeApi)) {
                    Log.w(TAG, "Failed to register Android hardware key callbacks with libtunn")
                }

                val netConfig = TunnVpnJson.parseNetworkConfig(nativeApi.networkConfig()).getOrElse { err ->
                    if (isCurrentGeneration(pending.generation)) {
                        clearNativeCallbacks()
                    }
                    failPendingStart(
                        service,
                        pending,
                        err.message ?: "Failed to load native VPN network config.",
                    )
                    return@runOnWorker
                }

                // Capture physical-network handle and DNS servers BEFORE establishing
                // the VPN interface so we read Wi-Fi/Cellular resolvers (including
                // IPv6 DNS64) and seed the roam baseline before our VPN comes up.
                val initialPhysicalHandle = runCatching {
                    detectPhysicalNetworkHandleOverride?.invoke(service)
                        ?: TunnVpnService.detectActivePhysicalNetworkHandle(service)
                }.getOrNull()
                val upstreamDNS = runCatching {
                    detectUpstreamDnsOverride?.invoke(service)
                        ?: TunnVpnService.detectSystemUpstreamDNS(service)
                }.getOrDefault("")
                val initialPhysicalSnapshot = runCatching {
                    detectPhysicalNetworkSnapshotOverride?.invoke(service)
                        ?: TunnVpnService.detectPhysicalNetworkSnapshot(
                            context = service,
                            sdkInt = service.sdkInt,
                            preferredDefaultHandle = initialPhysicalHandle,
                        )
                }.getOrNull()

                val pfd = try {
                    service.establishTun(netConfig)
                } catch (e: Exception) {
                    Log.e(TAG, "VpnService.Builder.establish() threw", e)
                    null
                }
                if (pfd == null) {
                    if (isCurrentGeneration(pending.generation)) {
                        clearNativeCallbacks()
                    }
                    failPendingStart(service, pending, "Could not establish Android VPN interface.")
                    return@runOnWorker
                }
                pfdToClose = pfd

                if (initialPhysicalSnapshot != null) {
                    syncPlatformNetworkSnapshot(initialPhysicalSnapshot)
                }

                val configJSON = params.encodeConfigJson(
                    mtu = netConfig.mtu,
                    upstreamDNS = upstreamDNS,
                )

                // Ownership of detached fd transfers unconditionally to tunn_tun_start_json;
                // Go closes it on both error and stop — NEVER close it here.
                val fd = pfd.detachFd()
                pfdToClose = null
                val rawResult = nativeApi.startJson(
                    fd = fd,
                    keyPEM = params.keyPEM,
                    configJSON = configJSON,
                )
                Triple(TunnVpnJson.parseReply(rawResult), initialPhysicalHandle, upstreamDNS)
            } catch (t: Throwable) {
                Log.e(TAG, "Unexpected error while starting Android VPN", t)
                pfdToClose?.let { runCatching { it.close() } }
                if (isCurrentGeneration(pending.generation)) {
                    clearNativeCallbacks()
                }
                failPendingStart(service, pending, t.message ?: "System VPN failed to start.")
                return@runOnWorker
            }
            if (!parsed.ok || parsed.id.isNullOrEmpty()) {
                if (isCurrentGeneration(pending.generation)) {
                    clearNativeCallbacks()
                }
                failPendingStart(
                    service,
                    pending,
                    parsed.error
                        ?: if (parsed.ok) "Missing tunnel handle from native VPN start." else "System VPN failed to start.",
                )
                return@runOnWorker
            }

            var superseded = false
            var snap: TunnVpnSnapshot? = null
            synchronized(lock) {
                if (generation != pending.generation) {
                    superseded = true
                } else {
                    activeTunId = parsed.id
                    status = TunnVpnStatus.CONNECTED
                    exitNode = parsed.node ?: params.exitNode.takeIf { it.isNotEmpty() }
                    exitStatus = parsed.status
                    routePolicy = parsed.policy ?: params.routePolicy
                    lastError = null
                    snap = snapshotLocked(profileInstalled = true)
                }
            }

            if (superseded) {
                // Another start or stop superseded us while nativeApi.start was blocking.
                // Stop the newly created tunnel immediately without mutating state or
                // killing the service.
                runCatching { nativeApi.stop(parsed.id) }
                postMain {
                    pending.callback(Result.failure(IllegalStateException("System VPN start was superseded.")))
                }
                return@runOnWorker
            }

            val resolvedSnap = snap!!
            postMain {
                val (active, currentExit) = activeNotificationState(service, pending.generation)
                if (active) {
                    service.startNetworkMonitor(initialPhysicalHandle, initialUpstreamDNS)
                    service.updateNotification(currentExit)
                }
            }
            emitSnapshot(resolvedSnap)
            postMain { pending.callback(Result.success(resolvedSnap)) }
        }
    }

    internal fun onServiceRevoked(service: TunnVpnService) {
        val stopGen: Long
        val supersededPending: PendingStart?
        synchronized(lock) {
            stopGen = ++generation
            supersededPending = pendingStart
            pendingStart = null
        }
        supersededPending?.let { pending ->
            postMain {
                pending.callback(Result.failure(IllegalStateException("System VPN permission was revoked.")))
            }
        }
        runOnWorker {
            stopActiveTunnelLockedOnWorker(stopGen = stopGen, profileInstalled = false)
            postStopForegroundIfCurrent(service, stopGen)
        }
    }

    internal fun onServiceDestroyed(service: TunnVpnService) {
        var stopGen: Long? = null
        var supersededPending: PendingStart? = null
        synchronized(lock) {
            if (activeService === service) {
                activeService = null
                stopGen = ++generation
                supersededPending = pendingStart
                pendingStart = null
            }
        }
        supersededPending?.let { pending ->
            postMain {
                pending.callback(Result.failure(IllegalStateException("System VPN service was destroyed.")))
            }
        }
        val gen = stopGen ?: return
        runOnWorker {
            stopActiveTunnelLockedOnWorker(
                stopGen = gen,
                profileInstalled = isProfileInstalled(service),
            )
        }
    }

    private fun reconcileAfterSetExitFailure(
        tunId: String,
        profileInstalled: Boolean,
        fallbackClearToDirect: Boolean,
    ) {
        val statusParsed = runCatching { TunnVpnJson.parseReply(nativeApi.status(tunId)) }.getOrNull()
        var serviceToNotify: TunnVpnService? = null
        var notifyGen = 0L
        val snap: TunnVpnSnapshot? = synchronized(lock) {
            if (activeTunId != tunId || status != TunnVpnStatus.CONNECTED) {
                return@synchronized null
            }
            val prevExitNode = exitNode
            val prevExitStatus = exitStatus
            val prevRoutePolicy = routePolicy
            if (statusParsed != null && statusParsed.ok) {
                exitNode = statusParsed.node
                exitStatus = statusParsed.status
                if (statusParsed.policy != null) routePolicy = statusParsed.policy
            } else if (fallbackClearToDirect) {
                exitNode = null
                exitStatus = ""
            } else {
                return@synchronized null
            }
            if (prevExitNode != exitNode) {
                serviceToNotify = activeService
                notifyGen = generation
            }
            if (prevExitNode == exitNode &&
                prevExitStatus == exitStatus &&
                prevRoutePolicy == routePolicy
            ) {
                return@synchronized null
            }
            snapshotLocked(profileInstalled)
        }
        serviceToNotify?.let { postNotificationUpdate(it, notifyGen) }
        if (snap != null) {
            emitSnapshot(snap)
        }
    }

    private fun failPendingStart(service: TunnVpnService, pending: PendingStart, message: String) {
        var snap: TunnVpnSnapshot? = null
        synchronized(lock) {
            if (generation == pending.generation) {
                activeTunId = null
                status = TunnVpnStatus.DISCONNECTED
                exitNode = null
                exitStatus = ""
                routePolicy = ""
                lastError = message
                snap = snapshotLocked(isProfileInstalled(service))
            }
        }
        val failedSnap = snap
        if (failedSnap != null) {
            postStopForegroundIfCurrent(service, pending.generation)
            emitSnapshot(failedSnap)
        }
        postMain { pending.callback(Result.failure(IllegalStateException(message))) }
    }

    private fun stopActiveTunnelLockedOnWorker(stopGen: Long, profileInstalled: Boolean) {
        val oldId: String?
        val stillCurrent: Boolean
        var disconnectedSnap: TunnVpnSnapshot? = null
        synchronized(lock) {
            stillCurrent = (generation == stopGen)
            oldId = activeTunId
            if (stillCurrent) {
                activeTunId = null
                val hadActive = oldId != null || status != TunnVpnStatus.DISCONNECTED || exitNode != null
                status = TunnVpnStatus.DISCONNECTED
                exitNode = null
                exitStatus = ""
                lastError = null
                if (hadActive) {
                    disconnectedSnap = snapshotLocked(profileInstalled)
                }
            }
        }

        if (stillCurrent) {
            oldId?.let { runCatching { nativeApi.stop(it) } }
            clearNativeCallbacks()
        }

        disconnectedSnap?.let { emitSnapshot(it) }
    }

    private fun syncPlatformNetworkSnapshot(snapshot: TunnPhysicalNetworkSnapshot) {
        // STRICT ORDERING: Go's SetPlatformInterfaces invalidates any prior
        // platform NAT64 prefix whenever the interface list changes, so
        // setNat64Prefix MUST always be called strictly AFTER setPlatformInterfaces.
        runCatching { nativeApi.setPlatformInterfaces(snapshot.toPlatformInterfacesJson()) }
        runCatching { nativeApi.setNat64Prefix(snapshot.nat64Prefix.orEmpty()) }
    }

    internal fun onPhysicalNetworkChanged(
        upstreamDns: String = "",
        physicalSnapshot: TunnPhysicalNetworkSnapshot? = null,
    ) {
        val tunId = synchronized(lock) {
            if (status == TunnVpnStatus.CONNECTED) activeTunId else null
        } ?: return
        runOnWorker {
            val svc = synchronized(lock) {
                if (status == TunnVpnStatus.CONNECTED && activeTunId == tunId) activeService else null
            }
            val stillActive = synchronized(lock) {
                status == TunnVpnStatus.CONNECTED && activeTunId == tunId
            }
            if (!stillActive) return@runOnWorker
            val snapshot = physicalSnapshot ?: svc?.let { service ->
                runCatching {
                    detectPhysicalNetworkSnapshotOverride?.invoke(service)
                        ?: TunnVpnService.detectPhysicalNetworkSnapshot(
                            context = service,
                            sdkInt = service.sdkInt,
                        )
                }.getOrNull()
            }
            if (snapshot != null) {
                syncPlatformNetworkSnapshot(snapshot)
            }
            // Push the new physical network's DNS BEFORE notifyNetworkChange so
            // RefreshDirectHosts() and relay/exit reconnect immediately resolve
            // against the new network's resolvers (or policy defaults).
            runCatching { nativeApi.setUpstreamDNS(tunId, upstreamDns) }
            runCatching { nativeApi.notifyNetworkChange(tunId) }
        }
    }

    internal fun onUpstreamDnsChanged(
        upstreamDns: String,
        physicalSnapshot: TunnPhysicalNetworkSnapshot? = null,
    ) {
        val tunId = synchronized(lock) {
            if (status == TunnVpnStatus.CONNECTED) activeTunId else null
        } ?: return
        runOnWorker {
            val stillActive = synchronized(lock) {
                status == TunnVpnStatus.CONNECTED && activeTunId == tunId
            }
            if (!stillActive) return@runOnWorker
            if (physicalSnapshot != null) {
                syncPlatformNetworkSnapshot(physicalSnapshot)
            }
            runCatching { nativeApi.setUpstreamDNS(tunId, upstreamDns) }
        }
    }

    internal fun onPlatformNetworkSnapshotChanged(physicalSnapshot: TunnPhysicalNetworkSnapshot) {
        val tunId = synchronized(lock) {
            if (status == TunnVpnStatus.CONNECTED) activeTunId else null
        } ?: return
        runOnWorker {
            val stillActive = synchronized(lock) {
                status == TunnVpnStatus.CONNECTED && activeTunId == tunId
            }
            if (!stillActive) return@runOnWorker
            syncPlatformNetworkSnapshot(physicalSnapshot)
        }
    }

    internal fun onTunStatusChanged(tunId: String, node: String, nextExitStatus: String) {
        var serviceToNotify: TunnVpnService? = null
        var notifyGen = 0L
        val snap: TunnVpnSnapshot? = synchronized(lock) {
            if (activeTunId != tunId || status != TunnVpnStatus.CONNECTED) {
                return@synchronized null
            }
            val nextExitNode = node.takeIf { it.isNotEmpty() }
            if (nextExitNode == exitNode && nextExitStatus == exitStatus) {
                return@synchronized null
            }
            if (exitNode != nextExitNode) {
                serviceToNotify = activeService
                notifyGen = generation
            }
            exitNode = nextExitNode
            exitStatus = nextExitStatus
            snapshotLocked(profileInstalled = true)
        }
        val resolvedSnap = snap ?: return
        serviceToNotify?.let { postNotificationUpdate(it, notifyGen) }
        emitSnapshot(resolvedSnap)
    }

    private fun runActiveOkRpc(
        defaultError: String,
        rpc: (String) -> String,
        onSuccessLocked: ((TunnVpnNativeResult) -> Unit)? = null,
        callback: (Result<Unit>) -> Unit,
    ) {
        val tunId = synchronized(lock) { activeTunId }
        if (tunId == null) {
            postMain { callback(Result.failure(IllegalStateException("System VPN tunnel is not active."))) }
            return
        }
        runOnWorker {
            val raw = runCatching { rpc(tunId) }.getOrElse { err ->
                postMain { callback(Result.failure(err)) }
                return@runOnWorker
            }
            val parsed = TunnVpnJson.parseReply(raw)
            if (!parsed.ok) {
                postMain {
                    callback(Result.failure(IllegalStateException(parsed.error ?: defaultError)))
                }
                return@runOnWorker
            }
            if (onSuccessLocked != null) {
                synchronized(lock) {
                    if (activeTunId == tunId) {
                        onSuccessLocked(parsed)
                    }
                }
            }
            postMain { callback(Result.success(Unit)) }
        }
    }

    private fun snapshotLocked(profileInstalled: Boolean): TunnVpnSnapshot = TunnVpnSnapshot(
        status = status,
        profileInstalled = profileInstalled,
        exitNode = exitNode,
        exitStatus = exitStatus,
        routePolicy = routePolicy,
        lastError = lastError,
    )

    private fun clearNativeCallbacks() {
        runCatching { nativeApi.clearStatusCallback() }
        runCatching { nativeApi.clearProtect() }
    }

    private fun activeNotificationState(service: TunnVpnService, expectedGen: Long): Pair<Boolean, String?> =
        synchronized(lock) {
            if (generation == expectedGen && activeService === service && status == TunnVpnStatus.CONNECTED) {
                true to exitNode
            } else {
                false to null
            }
        }

    private fun postNotificationUpdate(service: TunnVpnService, expectedGen: Long) {
        postMain {
            val (active, currentExit) = activeNotificationState(service, expectedGen)
            if (active) {
                service.updateNotification(currentExit)
            }
        }
    }

    private fun postStopForegroundIfCurrent(service: TunnVpnService, expectedGen: Long) {
        postMain {
            if (isCurrentGeneration(expectedGen)) {
                service.stopForegroundAndSelf()
            }
        }
    }

    private fun isCurrentGeneration(expected: Long): Boolean = synchronized(lock) {
        generation == expected
    }

    private fun isProfileInstalled(context: Context): Boolean {
        val override = isProfileInstalledOverride
        if (override != null) return override(context)
        return runCatching { VpnService.prepare(context.applicationContext) == null }.getOrDefault(false)
    }

    private fun emitSnapshot(profileInstalled: Boolean) {
        emitSnapshot(currentSnapshot(profileInstalled))
    }

    private fun emitSnapshot(snapshot: TunnVpnSnapshot) {
        postMain {
            for (listener in listeners) {
                runCatching { listener(snapshot) }
            }
        }
    }

    private fun runOnWorker(block: () -> Unit) {
        val override = executorOverride
        if (override != null) {
            override(Runnable(block))
        } else {
            defaultExecutor.execute(block)
        }
    }

    private fun postMain(block: () -> Unit) {
        val override = postMainOverride
        if (override != null) {
            override(block)
            return
        }
        if (Looper.myLooper() == Looper.getMainLooper()) {
            block()
        } else {
            mainHandler.post(block)
        }
    }
}

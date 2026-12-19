package sh.tunn.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.VpnService
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.ParcelFileDescriptor
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.content.ContextCompat
import org.json.JSONArray
import org.json.JSONObject
import java.util.concurrent.CopyOnWriteArraySet
import java.util.concurrent.ExecutorService
import java.util.concurrent.Executors

internal enum class TunnVpnStatus(val wire: String) {
    DISCONNECTED("disconnected"),
    CONNECTING("connecting"),
    CONNECTED("connected"),
    DISCONNECTING("disconnecting"),
    INVALID("invalid"),
    UNAVAILABLE("unavailable"),
}

internal data class TunnVpnSnapshot(
    val status: TunnVpnStatus,
    val profileInstalled: Boolean,
    val exitNode: String? = null,
    val exitStatus: String = "",
    val routePolicy: String = "",
    val lastError: String? = null,
) {
    fun toMap(): Map<String, Any> {
        val map = LinkedHashMap<String, Any>(6)
        map["status"] = status.wire
        map["profileInstalled"] = profileInstalled
        map["exitStatus"] = exitStatus
        map["routePolicy"] = routePolicy
        if (!exitNode.isNullOrEmpty()) {
            map["exitNode"] = exitNode
        }
        if (!lastError.isNullOrEmpty()) {
            map["lastError"] = lastError
        }
        return map
    }
}

internal data class TunnVpnStartParams(
    val relay: String,
    val user: String,
    val keyPEM: String,
    val hostKeyLine: String,
    val nodesJSON: String,
    val exitNode: String,
    val routePolicy: String,
    val upstreamDNS: String,
) {
    companion object {
        fun fromMap(raw: Map<*, *>?): TunnVpnStartParams? {
            if (raw == null) return null
            val relay = (raw["relay"] as? String).orEmpty()
            val user = (raw["user"] as? String)?.takeIf { it.isNotEmpty() } ?: "tunn.sh"
            val keyPEM = (raw["keyPEM"] as? String).orEmpty()
            val hostKeyLine = (raw["hostKeyLine"] as? String).orEmpty()
            val nodesJSON = encodeNodesJson(raw["nodes"])
            val exitNode = (raw["exitNode"] as? String).orEmpty()
            val routePolicy = (raw["routePolicy"] as? String).orEmpty()
            val upstreamDNS = (raw["upstreamDNS"] as? String).orEmpty()
            return TunnVpnStartParams(
                relay = relay,
                user = user,
                keyPEM = keyPEM,
                hostKeyLine = hostKeyLine,
                nodesJSON = nodesJSON,
                exitNode = exitNode,
                routePolicy = routePolicy,
                upstreamDNS = upstreamDNS,
            )
        }

        fun encodeNodesJson(raw: Any?): String {
            val list = raw as? List<*> ?: return "[]"
            val array = JSONArray()
            for (item in list) {
                val map = item as? Map<*, *> ?: continue
                val obj = JSONObject()
                for ((k, v) in map) {
                    val key = k as? String ?: continue
                    if (v != null) {
                        obj.put(key, v)
                    }
                }
                array.put(obj)
            }
            return array.toString()
        }
    }
}

internal data class TunnVpnNativeResult(
    val ok: Boolean,
    val id: String? = null,
    val node: String? = null,
    val status: String = "",
    val policy: String? = null,
    val error: String? = null,
)

internal object TunnVpnJson {
    fun parseStart(raw: String): TunnVpnNativeResult {
        val obj = parseObject(raw) ?: return TunnVpnNativeResult(
            ok = false,
            error = "Invalid JSON response from native VPN start.",
        )
        val err = obj.optString("error", "").trim()
        if (err.isNotEmpty()) {
            return TunnVpnNativeResult(ok = false, error = err)
        }
        val id = obj.optString("id", "").trim()
        if (id.isEmpty()) {
            return TunnVpnNativeResult(ok = false, error = "Missing tunnel handle from native VPN start.")
        }
        return TunnVpnNativeResult(
            ok = true,
            id = id,
            node = obj.optString("node", "").trim().takeIf { it.isNotEmpty() },
            status = obj.optString("status", "").trim(),
        )
    }

    fun parseSetExit(raw: String): TunnVpnNativeResult {
        val obj = parseObject(raw) ?: return TunnVpnNativeResult(
            ok = false,
            error = "Invalid JSON response from native VPN setExit.",
        )
        val err = obj.optString("error", "").trim()
        if (err.isNotEmpty()) {
            return TunnVpnNativeResult(ok = false, error = err)
        }
        if (!obj.optBoolean("ok", false)) {
            return TunnVpnNativeResult(ok = false, error = "Failed to switch exit node.")
        }
        return TunnVpnNativeResult(
            ok = true,
            node = obj.optString("node", "").trim().takeIf { it.isNotEmpty() },
            status = obj.optString("status", "").trim(),
        )
    }

    fun parseStatus(raw: String): TunnVpnNativeResult {
        val obj = parseObject(raw) ?: return TunnVpnNativeResult(
            ok = false,
            error = "Invalid JSON response from native VPN status.",
        )
        val err = obj.optString("error", "").trim()
        if (err.isNotEmpty()) {
            return TunnVpnNativeResult(ok = false, error = err)
        }
        return TunnVpnNativeResult(
            ok = obj.optBoolean("ok", true),
            node = obj.optString("node", "").trim().takeIf { it.isNotEmpty() },
            status = obj.optString("status", "").trim(),
            policy = obj.optString("policy", "").trim(),
        )
    }

    fun parseOk(raw: String): TunnVpnNativeResult {
        val obj = parseObject(raw) ?: return TunnVpnNativeResult(
            ok = false,
            error = "Invalid JSON response from native VPN.",
        )
        val err = obj.optString("error", "").trim()
        if (err.isNotEmpty()) {
            return TunnVpnNativeResult(ok = false, error = err)
        }
        return TunnVpnNativeResult(
            ok = obj.optBoolean("ok", false),
            policy = obj.optString("policy", "").trim(),
        )
    }

    private fun parseObject(raw: String): JSONObject? =
        runCatching { JSONObject(raw) }.getOrNull()
}

/**
 * Process-wide controller coordinating [TunnVpnService] and [TunnVpnBridge].
 * All blocking `libtunn` calls run on a dedicated single-threaded executor, and
 * all listener/callback notifications are dispatched on the Android main thread.
 */
internal object TunnVpnRuntime {
    private const val TAG = "TunnVpnRuntime"

    internal var nativeApi: TunnVpnNativeApi = TunnVpnNative

    private val lock = Any()
    private val executor: ExecutorService = Executors.newSingleThreadExecutor { r ->
        Thread(r, "tunn-vpn-worker").apply { isDaemon = true }
    }
    private val mainHandler = Handler(Looper.getMainLooper())
    private val listeners = CopyOnWriteArraySet<(TunnVpnSnapshot) -> Unit>()

    private var activeService: TunnVpnService? = null
    private var activeTunId: String? = null
    private var status: TunnVpnStatus = TunnVpnStatus.DISCONNECTED
    private var exitNode: String? = null
    private var exitStatus: String = ""
    private var routePolicy: String = ""
    private var lastError: String? = null

    private var pendingStartParams: TunnVpnStartParams? = null
    private var pendingStartCallback: ((Result<TunnVpnSnapshot>) -> Unit)? = null

    fun addListener(listener: (TunnVpnSnapshot) -> Unit) {
        listeners.add(listener)
    }

    fun removeListener(listener: (TunnVpnSnapshot) -> Unit) {
        listeners.remove(listener)
    }

    fun currentSnapshot(profileInstalled: Boolean): TunnVpnSnapshot = synchronized(lock) {
        TunnVpnSnapshot(
            status = status,
            profileInstalled = profileInstalled,
            exitNode = exitNode,
            exitStatus = exitStatus,
            routePolicy = routePolicy,
            lastError = lastError,
        )
    }

    fun queryState(profileInstalled: Boolean, callback: (TunnVpnSnapshot) -> Unit) {
        val tunId = synchronized(lock) {
            if (status == TunnVpnStatus.CONNECTED) activeTunId else null
        }
        if (tunId == null) {
            postMain { callback(currentSnapshot(profileInstalled)) }
            return
        }
        executor.execute {
            val parsed = TunnVpnJson.parseStatus(nativeApi.status(tunId))
            val snap = synchronized(lock) {
                if (activeTunId == tunId && parsed.ok) {
                    if (parsed.node != null) exitNode = parsed.node
                    if (parsed.status.isNotEmpty()) exitStatus = parsed.status
                    if (parsed.policy != null) routePolicy = parsed.policy
                }
                TunnVpnSnapshot(
                    status = status,
                    profileInstalled = profileInstalled,
                    exitNode = exitNode,
                    exitStatus = exitStatus,
                    routePolicy = routePolicy,
                    lastError = lastError,
                )
            }
            postMain { callback(snap) }
        }
    }

    fun requestStart(
        context: Context,
        params: TunnVpnStartParams,
        callback: (Result<TunnVpnSnapshot>) -> Unit,
    ) {
        val prevCallback: ((Result<TunnVpnSnapshot>) -> Unit)?
        synchronized(lock) {
            prevCallback = pendingStartCallback
            pendingStartParams = params
            pendingStartCallback = callback
            status = TunnVpnStatus.CONNECTING
            exitNode = params.exitNode.takeIf { it.isNotEmpty() }
            exitStatus = ""
            routePolicy = params.routePolicy
            lastError = null
        }
        prevCallback?.let { cb ->
            postMain { cb(Result.failure(IllegalStateException("Superseded by a newer VPN start request."))) }
        }
        emitSnapshot(profileInstalled = true)

        val intent = Intent(context.applicationContext, TunnVpnService::class.java).apply {
            action = TunnVpnService.ACTION_START
        }
        try {
            ContextCompat.startForegroundService(context.applicationContext, intent)
        } catch (e: Exception) {
            val cb = synchronized(lock) {
                val c = pendingStartCallback
                pendingStartCallback = null
                pendingStartParams = null
                status = TunnVpnStatus.DISCONNECTED
                exitNode = null
                exitStatus = ""
                lastError = e.message ?: "Failed to start VPN service."
                c
            }
            emitSnapshot(profileInstalled = true)
            cb?.let { postMain { it(Result.failure(e)) } }
        }
    }

    fun requestStop(context: Context, callback: () -> Unit) {
        executor.execute {
            val svc = synchronized(lock) { activeService }
            stopActiveTunnelLockedOnWorker(profileInstalled = isProfileInstalled(context))
            if (svc != null) {
                postMain { svc.stopForegroundAndSelf() }
            } else {
                val intent = Intent(context.applicationContext, TunnVpnService::class.java).apply {
                    action = TunnVpnService.ACTION_STOP
                }
                runCatching { context.applicationContext.stopService(intent) }
            }
            postMain { callback() }
        }
    }

    fun updateNodes(nodesJSON: String, callback: (Result<Unit>) -> Unit) {
        val tunId = synchronized(lock) { activeTunId }
        if (tunId == null) {
            postMain { callback(Result.failure(IllegalStateException("System VPN tunnel is not active."))) }
            return
        }
        executor.execute {
            val parsed = TunnVpnJson.parseOk(nativeApi.updateNodes(tunId, nodesJSON))
            if (!parsed.ok) {
                postMain {
                    callback(Result.failure(IllegalStateException(parsed.error ?: "Failed to update tunnel nodes.")))
                }
                return@execute
            }
            postMain { callback(Result.success(Unit)) }
        }
    }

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
        executor.execute {
            val parsed = TunnVpnJson.parseSetExit(nativeApi.setExit(tunId, nodeName))
            if (!parsed.ok) {
                postMain {
                    callback(Result.failure(IllegalStateException(parsed.error ?: "Failed to switch exit node.")))
                }
                return@execute
            }
            val snap = synchronized(lock) {
                exitNode = parsed.node ?: nodeName.takeIf { it.isNotEmpty() }
                exitStatus = parsed.status
                lastError = null
                activeService?.let { svc ->
                    val label = exitNode
                    postMain { svc.updateNotification(label) }
                }
                TunnVpnSnapshot(
                    status = status,
                    profileInstalled = profileInstalled,
                    exitNode = exitNode,
                    exitStatus = exitStatus,
                    routePolicy = routePolicy,
                    lastError = lastError,
                )
            }
            emitSnapshot(snap)
            postMain { callback(Result.success(snap)) }
        }
    }

    fun setRoutePolicy(policy: String, callback: (Result<Unit>) -> Unit) {
        val tunId = synchronized(lock) {
            routePolicy = policy
            activeTunId
        }
        if (tunId == null) {
            postMain { callback(Result.failure(IllegalStateException("System VPN tunnel is not active."))) }
            return
        }
        executor.execute {
            val parsed = TunnVpnJson.parseOk(nativeApi.setRoutePolicy(tunId, policy))
            if (!parsed.ok) {
                postMain {
                    callback(Result.failure(IllegalStateException(parsed.error ?: "Failed to update route policy.")))
                }
                return@execute
            }
            synchronized(lock) {
                if (!parsed.policy.isNullOrEmpty() || policy.isEmpty()) {
                    routePolicy = parsed.policy ?: policy
                }
            }
            postMain { callback(Result.success(Unit)) }
        }
    }

    internal fun onServiceStart(service: TunnVpnService) {
        val params = synchronized(lock) {
            activeService = service
            val p = pendingStartParams
            pendingStartParams = null
            p
        }
        if (params == null) {
            // Started without pending params (e.g. OS restart); shut down cleanly.
            service.stopForegroundAndSelf()
            return
        }

        executor.execute {
            // Tear down any previous tunnel instance before opening a new TUN fd.
            val oldId = synchronized(lock) {
                val id = activeTunId
                activeTunId = null
                id
            }
            if (oldId != null) {
                runCatching { nativeApi.stop(oldId) }
            }

            if (!nativeApi.registerProtect(service)) {
                failPendingStart(service, "Failed to register Android VPN protect callback.")
                return@execute
            }

            val pfd = try {
                service.establishTun()
            } catch (e: Exception) {
                Log.e(TAG, "VpnService.Builder.establish() threw", e)
                null
            }
            if (pfd == null) {
                nativeApi.clearProtect()
                failPendingStart(service, "Could not establish Android VPN interface.")
                return@execute
            }

            // Ownership of detached fd transfers unconditionally to tunn_tun_start;
            // Go closes it on both error and stop — NEVER close it here.
            val fd = pfd.detachFd()
            val rawResult = nativeApi.start(
                fd = fd,
                mtu = TunnVpnService.VPN_MTU,
                relay = params.relay,
                user = params.user,
                keyPEM = params.keyPEM,
                hostKeyLine = params.hostKeyLine,
                nodesJSON = params.nodesJSON,
                exitNode = params.exitNode,
                routePolicy = params.routePolicy,
                upstreamDNS = params.upstreamDNS,
            )
            val parsed = TunnVpnJson.parseStart(rawResult)
            if (!parsed.ok || parsed.id.isNullOrEmpty()) {
                nativeApi.clearProtect()
                failPendingStart(service, parsed.error ?: "System VPN failed to start.")
                return@execute
            }

            val snap: TunnVpnSnapshot
            val cb: ((Result<TunnVpnSnapshot>) -> Unit)?
            synchronized(lock) {
                activeTunId = parsed.id
                status = TunnVpnStatus.CONNECTED
                exitNode = parsed.node ?: params.exitNode.takeIf { it.isNotEmpty() }
                exitStatus = parsed.status
                routePolicy = params.routePolicy
                lastError = null
                cb = pendingStartCallback
                pendingStartCallback = null
                snap = TunnVpnSnapshot(
                    status = status,
                    profileInstalled = true,
                    exitNode = exitNode,
                    exitStatus = exitStatus,
                    routePolicy = routePolicy,
                    lastError = null,
                )
            }
            postMain { service.updateNotification(snap.exitNode) }
            emitSnapshot(snap)
            cb?.let { postMain { it(Result.success(snap)) } }
        }
    }

    internal fun onServiceRevoked(service: TunnVpnService) {
        executor.execute {
            stopActiveTunnelLockedOnWorker(profileInstalled = false)
            postMain { service.stopForegroundAndSelf() }
        }
    }

    internal fun onServiceDestroyed(service: TunnVpnService) {
        val wasActive = synchronized(lock) {
            if (activeService === service) {
                activeService = null
                true
            } else {
                false
            }
        }
        if (wasActive) {
            executor.execute {
                stopActiveTunnelLockedOnWorker(profileInstalled = isProfileInstalled(service))
            }
        }
    }

    private fun failPendingStart(service: TunnVpnService, message: String) {
        val cb: ((Result<TunnVpnSnapshot>) -> Unit)?
        val snap: TunnVpnSnapshot
        synchronized(lock) {
            activeTunId = null
            status = TunnVpnStatus.DISCONNECTED
            exitNode = null
            exitStatus = ""
            lastError = message
            cb = pendingStartCallback
            pendingStartCallback = null
            snap = TunnVpnSnapshot(
                status = status,
                profileInstalled = isProfileInstalled(service),
                exitNode = null,
                exitStatus = "",
                routePolicy = routePolicy,
                lastError = message,
            )
        }
        postMain { service.stopForegroundAndSelf() }
        emitSnapshot(snap)
        cb?.let { postMain { it(Result.failure(IllegalStateException(message))) } }
    }

    private fun stopActiveTunnelLockedOnWorker(profileInstalled: Boolean) {
        val oldId: String?
        val pendingCb: ((Result<TunnVpnSnapshot>) -> Unit)?
        val hadActive: Boolean
        synchronized(lock) {
            oldId = activeTunId
            activeTunId = null
            pendingCb = pendingStartCallback
            pendingStartCallback = null
            pendingStartParams = null
            hadActive = oldId != null || status != TunnVpnStatus.DISCONNECTED || exitNode != null
            status = TunnVpnStatus.DISCONNECTED
            exitNode = null
            exitStatus = ""
            lastError = null
        }

        if (oldId != null) {
            runCatching { nativeApi.stop(oldId) }
        }
        runCatching { nativeApi.clearProtect() }

        pendingCb?.let { cb ->
            postMain { cb(Result.failure(IllegalStateException("System VPN stopped before start completed."))) }
        }

        if (hadActive) {
            emitSnapshot(
                TunnVpnSnapshot(
                    status = TunnVpnStatus.DISCONNECTED,
                    profileInstalled = profileInstalled,
                    exitNode = null,
                    exitStatus = "",
                    routePolicy = synchronized(lock) { routePolicy },
                    lastError = null,
                ),
            )
        }
    }

    private fun isProfileInstalled(context: Context): Boolean =
        runCatching { VpnService.prepare(context.applicationContext) == null }.getOrDefault(false)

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

    private fun postMain(block: () -> Unit) {
        if (Looper.myLooper() == Looper.getMainLooper()) {
            block()
        } else {
            mainHandler.post(block)
        }
    }
}

/**
 * Android [VpnService] hosting the in-process Go `libtunn` L3/L4 TUN engine.
 */
class TunnVpnService : VpnService() {
    companion object {
        const val ACTION_START = "sh.tunn.app.action.VPN_START"
        const val ACTION_STOP = "sh.tunn.app.action.VPN_STOP"

        const val NOTIFICATION_CHANNEL_ID = "tunn_vpn"
        const val NOTIFICATION_CHANNEL_NAME = "System VPN"
        const val NOTIFICATION_ID = 0x54554E56

        const val VPN_MTU = 1360
        const val VPN_ADDRESS = "198.18.0.2"
        const val VPN_PREFIX_LENGTH = 15
        const val VPN_DNS = "198.18.0.1"
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            TunnVpnRuntime.requestStop(this) {}
            return START_NOT_STICKY
        }
        ensureNotificationChannel()
        startForegroundCompat(buildNotification(exitNode = null))
        TunnVpnRuntime.onServiceStart(this)
        return START_NOT_STICKY
    }

    override fun onRevoke() {
        TunnVpnRuntime.onServiceRevoked(this)
        super.onRevoke()
    }

    override fun onDestroy() {
        TunnVpnRuntime.onServiceDestroyed(this)
        super.onDestroy()
    }

    internal fun establishTun(): ParcelFileDescriptor? {
        return Builder()
            .setSession("tunn.sh")
            .setMtu(VPN_MTU)
            .addAddress(VPN_ADDRESS, VPN_PREFIX_LENGTH)
            .addRoute("0.0.0.0", 0)
            .addDnsServer(VPN_DNS)
            .setBlocking(false)
            .establish()
    }

    internal fun updateNotification(exitNode: String?) {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
        runCatching { nm.notify(NOTIFICATION_ID, buildNotification(exitNode)) }
    }

    internal fun stopForegroundAndSelf() {
        runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                stopForeground(STOP_FOREGROUND_REMOVE)
            } else {
                @Suppress("DEPRECATION")
                stopForeground(true)
            }
        }
        stopSelf()
    }

    private fun startForegroundCompat(notification: Notification) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startForeground(
                NOTIFICATION_ID,
                notification,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE,
            )
        } else {
            startForeground(NOTIFICATION_ID, notification)
        }
    }

    private fun ensureNotificationChannel() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
        if (nm.getNotificationChannel(NOTIFICATION_CHANNEL_ID) != null) return
        val channel = NotificationChannel(
            NOTIFICATION_CHANNEL_ID,
            NOTIFICATION_CHANNEL_NAME,
            NotificationManager.IMPORTANCE_LOW,
        ).apply {
            description = "Shows when tunn.sh System VPN is active"
            setSound(null, null)
            enableVibration(false)
            setShowBadge(false)
        }
        nm.createNotificationChannel(channel)
    }

    private fun buildNotification(exitNode: String?): Notification {
        val launchIntent = Intent(this, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val pendingIntent = PendingIntent.getActivity(
            this,
            NOTIFICATION_ID,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val contentText = if (!exitNode.isNullOrEmpty()) {
            "Connected via $exitNode"
        } else {
            "System VPN active"
        }
        return NotificationCompat.Builder(this, NOTIFICATION_CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_stat_tunn)
            .setContentTitle("tunn.sh")
            .setContentText(contentText)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setOngoing(true)
            .setSilent(true)
            .setContentIntent(pendingIntent)
            .build()
    }
}

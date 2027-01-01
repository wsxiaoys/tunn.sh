package sh.tunn.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import androidx.core.app.NotificationCompat
import java.net.InetAddress

/**
 * Tracks underlying physical (non-VPN) Android networks and invokes [onRoam]
 * whenever the active physical network switches (e.g. Wi-Fi <-> Cellular),
 * recovers after losing all physical connectivity, or changes link addresses.
 *
 * Networks carrying [NetworkCapabilities.TRANSPORT_VPN] are always ignored so
 * the VPN interface itself can never trigger a self-roam loop.
 */
internal class TunnVpnNetworkRoamTracker(
    private val onRoam: (upstreamDns: String) -> Unit,
    private val onUpstreamDnsChanged: (upstreamDns: String) -> Unit = {},
    private val onPlatformNetworkUpdated: (activeHandle: Long?) -> Unit = {},
    private val onRoamDetail: ((upstreamDns: String, activeHandle: Long?, lostHandle: Long?) -> Unit)? = null,
) {
    private data class PhysicalNetwork(
        var priority: Int,
        var linkSignature: String = "",
        var upstreamDns: String? = null,
        var nat64Prefix: String? = null,
        var nat64PrefixKnown: Boolean = false,
    )

    private sealed class Action {
        object None : Action()
        data class Roam(
            val upstreamDns: String,
            val activeHandle: Long?,
            val lostHandle: Long? = null,
        ) : Action()
        data class DnsOnly(
            val upstreamDns: String,
            val activeHandle: Long?,
        ) : Action()
        data class PlatformUpdate(val activeHandle: Long?) : Action()
    }

    private val lock = Any()
    private val networks = LinkedHashMap<Long, PhysicalNetwork>()
    private var hasBaseline: Boolean = false
    private var lastActiveHandle: Long? = null
    private var lastActiveLinkSignature: String = ""
    private var lastActiveUpstreamDns: String? = null
    private var lastActiveNat64Prefix: String? = null
    private var lostAllSinceLastActive: Boolean = false

    fun activeNetworkHandle(): Long? = synchronized(lock) { lastActiveHandle }

    fun seedBaseline(initialPhysicalHandle: Long?, initialUpstreamDns: String? = null) {
        synchronized(lock) {
            networks.clear()
            if (initialPhysicalHandle != null) {
                hasBaseline = true
                lastActiveHandle = initialPhysicalHandle
                lastActiveLinkSignature = ""
                lastActiveUpstreamDns = initialUpstreamDns
                lastActiveNat64Prefix = null
                lostAllSinceLastActive = false
            } else {
                hasBaseline = false
                lastActiveHandle = null
                lastActiveLinkSignature = ""
                lastActiveUpstreamDns = null
                lastActiveNat64Prefix = null
                lostAllSinceLastActive = false
            }
        }
    }

    fun reset() {
        synchronized(lock) {
            networks.clear()
            hasBaseline = false
            lastActiveHandle = null
            lastActiveLinkSignature = ""
            lastActiveUpstreamDns = null
            lastActiveNat64Prefix = null
            lostAllSinceLastActive = false
        }
    }

    fun onAvailable(
        networkHandle: Long,
        isVpn: Boolean,
        hasInternet: Boolean,
        transportPriority: Int,
        upstreamDns: String? = null,
        nat64Prefix: String? = null,
        nat64PrefixKnown: Boolean = false,
    ) {
        if (isVpn || !hasInternet) return
        val action = synchronized(lock) {
            val existing = networks[networkHandle]
            if (existing != null) {
                existing.priority = transportPriority
                if (upstreamDns != null) existing.upstreamDns = upstreamDns
                if (nat64PrefixKnown) {
                    existing.nat64Prefix = nat64Prefix
                    existing.nat64PrefixKnown = true
                }
            } else {
                networks[networkHandle] = PhysicalNetwork(
                    priority = transportPriority,
                    upstreamDns = upstreamDns,
                    nat64Prefix = if (nat64PrefixKnown) nat64Prefix else null,
                    nat64PrefixKnown = nat64PrefixKnown,
                )
            }
            evaluateLocked()
        }
        dispatch(action)
    }

    fun onCapabilitiesChanged(
        networkHandle: Long,
        isVpn: Boolean,
        hasInternet: Boolean,
        transportPriority: Int,
        upstreamDns: String? = null,
        nat64Prefix: String? = null,
        nat64PrefixKnown: Boolean = false,
    ) {
        val action = synchronized(lock) {
            if (isVpn || !hasInternet) {
                networks.remove(networkHandle)
            } else {
                val existing = networks[networkHandle]
                if (existing != null) {
                    existing.priority = transportPriority
                    if (upstreamDns != null) existing.upstreamDns = upstreamDns
                    if (nat64PrefixKnown) {
                        existing.nat64Prefix = nat64Prefix
                        existing.nat64PrefixKnown = true
                    }
                } else {
                    networks[networkHandle] = PhysicalNetwork(
                        priority = transportPriority,
                        upstreamDns = upstreamDns,
                        nat64Prefix = if (nat64PrefixKnown) nat64Prefix else null,
                        nat64PrefixKnown = nat64PrefixKnown,
                    )
                }
            }
            evaluateLocked()
        }
        dispatch(action)
    }

    fun onLinkPropertiesChanged(
        networkHandle: Long,
        isVpn: Boolean,
        linkSignature: String,
        upstreamDns: String? = null,
        nat64Prefix: String? = null,
        nat64PrefixKnown: Boolean = false,
    ) {
        if (isVpn) return
        val action = synchronized(lock) {
            val existing = networks[networkHandle] ?: return@synchronized Action.None
            existing.linkSignature = linkSignature
            if (upstreamDns != null) existing.upstreamDns = upstreamDns
            if (nat64PrefixKnown) {
                existing.nat64Prefix = nat64Prefix
                existing.nat64PrefixKnown = true
            }
            evaluateLocked()
        }
        dispatch(action)
    }

    fun onLost(networkHandle: Long) {
        val action = synchronized(lock) {
            if (networks.remove(networkHandle) == null) {
                return@synchronized Action.None
            }
            evaluateLocked(lostHandle = networkHandle)
        }
        dispatch(action)
    }

    private fun dispatch(action: Action) {
        when (action) {
            Action.None -> Unit
            is Action.Roam -> {
                val detail = onRoamDetail
                if (detail != null) {
                    detail(action.upstreamDns, action.activeHandle, action.lostHandle)
                } else {
                    onRoam(action.upstreamDns)
                }
            }
            is Action.DnsOnly -> onUpstreamDnsChanged(action.upstreamDns)
            is Action.PlatformUpdate -> onPlatformNetworkUpdated(action.activeHandle)
        }
    }

    private fun evaluateLocked(lostHandle: Long? = null): Action {
        val bestHandle = selectBestHandleLocked()
        if (!hasBaseline) {
            if (bestHandle != null) {
                val bestNet = networks[bestHandle]
                hasBaseline = true
                lastActiveHandle = bestHandle
                lastActiveLinkSignature = bestNet?.linkSignature.orEmpty()
                lastActiveUpstreamDns = bestNet?.upstreamDns
                lastActiveNat64Prefix = if (bestNet?.nat64PrefixKnown == true) bestNet.nat64Prefix else null
                lostAllSinceLastActive = false
            }
            return Action.None
        }
        if (bestHandle == null) {
            lostAllSinceLastActive = true
            lastActiveLinkSignature = ""
            lastActiveNat64Prefix = null
            return Action.None
        }
        val bestNet = networks[bestHandle]
        val bestSig = bestNet?.linkSignature.orEmpty()
        val bestDns = bestNet?.upstreamDns
        val bestNat64Known = bestNet?.nat64PrefixKnown == true
        val bestNat64 = bestNet?.nat64Prefix
        if (lostAllSinceLastActive || bestHandle != lastActiveHandle) {
            val nextDns = bestDns.orEmpty()
            lastActiveHandle = bestHandle
            lastActiveLinkSignature = bestSig
            lastActiveUpstreamDns = nextDns
            lastActiveNat64Prefix = if (bestNat64Known) bestNat64 else null
            lostAllSinceLastActive = false
            return Action.Roam(nextDns, activeHandle = bestHandle, lostHandle = lostHandle)
        }
        var adoptedInitialSig = false
        if (bestSig.isNotEmpty()) {
            if (lastActiveLinkSignature.isEmpty()) {
                lastActiveLinkSignature = bestSig
                adoptedInitialSig = true
            } else if (lastActiveLinkSignature != bestSig) {
                lastActiveLinkSignature = bestSig
                val nextDns = bestDns ?: lastActiveUpstreamDns.orEmpty()
                lastActiveUpstreamDns = nextDns
                if (bestNat64Known) {
                    lastActiveNat64Prefix = bestNat64
                }
                return Action.Roam(nextDns, activeHandle = bestHandle, lostHandle = lostHandle)
            }
        }
        val nat64Changed = bestNat64Known && lastActiveNat64Prefix != bestNat64
        if (nat64Changed) {
            lastActiveNat64Prefix = bestNat64
        }
        if (bestDns != null) {
            if (lastActiveUpstreamDns == null) {
                lastActiveUpstreamDns = bestDns
            } else if (lastActiveUpstreamDns != bestDns) {
                lastActiveUpstreamDns = bestDns
                return Action.DnsOnly(bestDns, activeHandle = bestHandle)
            }
        }
        if (adoptedInitialSig || nat64Changed) {
            return Action.PlatformUpdate(activeHandle = bestHandle)
        }
        return Action.None
    }

    private fun selectBestHandleLocked(): Long? {
        if (networks.isEmpty()) return null
        var bestHandle: Long? = null
        var bestPriority = Int.MIN_VALUE
        for ((handle, net) in networks) {
            val better = when {
                bestHandle == null -> true
                net.priority > bestPriority -> true
                net.priority == bestPriority && handle == lastActiveHandle -> true
                else -> false
            }
            if (better) {
                bestHandle = handle
                bestPriority = net.priority
            }
        }
        return bestHandle
    }

    companion object {
        const val PRIORITY_ETHERNET = 4
        const val PRIORITY_WIFI = 3
        const val PRIORITY_CELLULAR = 2
        const val PRIORITY_OTHER = 1

        fun transportPriority(caps: NetworkCapabilities?): Int {
            if (caps == null) return PRIORITY_OTHER
            return when {
                caps.hasTransport(NetworkCapabilities.TRANSPORT_ETHERNET) -> PRIORITY_ETHERNET
                caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI) -> PRIORITY_WIFI
                caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR) -> PRIORITY_CELLULAR
                else -> PRIORITY_OTHER
            }
        }

        fun linkSignature(lp: LinkProperties?): String {
            if (lp == null) return ""
            val iface = lp.interfaceName.orEmpty().trim()
            val addrs = lp.linkAddresses
                .mapNotNull { la ->
                    val host = la.address?.hostAddress?.substringBefore('%')?.trim()
                    if (host.isNullOrEmpty()) null else "$host/${la.prefixLength}"
                }
                .sorted()
            if (iface.isEmpty() && addrs.isEmpty()) return ""
            return "$iface|${addrs.joinToString(",")}"
        }
    }
}

/**
 * Android [VpnService] hosting the in-process Go `libtunn` L3/L4 TUN engine.
 */
open class TunnVpnService : VpnService() {
    private val monitorLock = Any()
    @Volatile
    private var networkCallback: ConnectivityManager.NetworkCallback? = null
    internal open val sdkInt: Int
        get() = Build.VERSION.SDK_INT
    private val roamTracker: TunnVpnNetworkRoamTracker = TunnVpnNetworkRoamTracker(
        onRoam = { upstreamDns ->
            TunnVpnRuntime.onPhysicalNetworkChanged(upstreamDns)
        },
        onUpstreamDnsChanged = { upstreamDns ->
            val snapshot = detectPhysicalNetworkSnapshot(
                context = this,
                sdkInt = sdkInt,
                preferredDefaultHandle = roamTracker.activeNetworkHandle(),
            )
            TunnVpnRuntime.onUpstreamDnsChanged(
                upstreamDns = upstreamDns,
                physicalSnapshot = snapshot,
            )
        },
        onPlatformNetworkUpdated = { activeHandle ->
            val snapshot = detectPhysicalNetworkSnapshot(
                context = this,
                sdkInt = sdkInt,
                preferredDefaultHandle = activeHandle,
            )
            if (snapshot != null) {
                TunnVpnRuntime.onPlatformNetworkSnapshotChanged(snapshot)
            }
        },
        onRoamDetail = { upstreamDns, activeHandle, lostHandle ->
            val snapshot = detectPhysicalNetworkSnapshot(
                context = this,
                sdkInt = sdkInt,
                preferredDefaultHandle = activeHandle,
                excludedHandle = lostHandle,
            )
            TunnVpnRuntime.onPhysicalNetworkChanged(
                upstreamDns = upstreamDns,
                physicalSnapshot = snapshot,
            )
        },
    )

    companion object {
        const val ACTION_START = "sh.tunn.app.action.VPN_START"
        const val ACTION_STOP = "sh.tunn.app.action.VPN_STOP"

        const val NOTIFICATION_CHANNEL_ID = "tunn_vpn"
        const val NOTIFICATION_CHANNEL_NAME = "System VPN"
        const val NOTIFICATION_ID = 0x54554E56

        /**
         * Configures IPv4 routes on [builder] from Go's authoritative
         * [TunnVpnNetworkConfig].
         *
         * Uses [VpnService.Builder.excludeRoute] on Android 13+ (API 33+) and
         * Go's precomputed split-route complement on Android 7-12 (API 24-32).
         */
        internal fun configureRoutes(
            builder: Builder,
            config: TunnVpnNetworkConfig,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ) {
            if (sdkInt >= Build.VERSION_CODES.TIRAMISU) {
                builder.addRoute("0.0.0.0", 0)
                for (cidr in config.excludedIpv4Cidrs) {
                    builder.excludeRoute(
                        IpPrefix(InetAddress.getByName(cidr.address), cidr.prefixLength),
                    )
                }
            } else {
                for (cidr in config.includedIpv4Cidrs) {
                    builder.addRoute(cidr.address, cidr.prefixLength)
                }
            }
        }

        /**
         * Marks the VPN interface as unmetered on Android 10+ (API 29+) so the
         * OS dynamically inherits meteredness from the underlying physical
         * network (unmetered on Wi-Fi, metered on cellular) instead of
         * defaulting to metered for all traffic.
         *
         * Skipped on API 24-28 where [VpnService.Builder.setMetered] does not
         * exist.
         */
        internal fun configureMetered(
            builder: Builder,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ) {
            if (sdkInt >= Build.VERSION_CODES.Q) {
                builder.setMetered(false)
            }
        }

        /**
         * Applies TUN interface parameters from Go's [config], routes, and
         * meteredness settings to [builder] before [Builder.establish].
         *
         * Intentionally leaves `setUnderlyingNetworks` unset (default `null`)
         * so Android inherits meteredness from the active physical network, and
         * never calls `addDisallowedApplication` because the in-app WebView
         * must route through the VPN for `*.tunn` and Exit Nodes while
         * `libtunn` outbound sockets already bypass TUN via [VpnService.protect].
         */
        internal fun configureTunBuilder(
            builder: Builder,
            config: TunnVpnNetworkConfig,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ): Builder {
            builder.setSession("tunn.sh")
            builder.setMtu(config.mtu)
            builder.addAddress(config.localAddress, config.prefixLength)
            builder.addDnsServer(config.dnsAddress)
            builder.setBlocking(false)
            configureRoutes(builder, config, sdkInt)
            configureMetered(builder, sdkInt)
            return builder
        }

        /**
         * Returns the network handle of the active physical (non-VPN) Android
         * network, if any. Call BEFORE [establishTun] to seed the roam tracker
         * baseline.
         */
        @Suppress("DEPRECATION")
        internal fun detectActivePhysicalNetworkHandle(context: Context): Long? {
            val cm = runCatching {
                context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            }.getOrNull() ?: return null

            val activeNet = runCatching { cm.activeNetwork }.getOrNull()
            if (activeNet != null) {
                val caps = runCatching { cm.getNetworkCapabilities(activeNet) }.getOrNull()
                if (caps != null &&
                    !caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN) &&
                    caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                ) {
                    return runCatching { activeNet.networkHandle }.getOrNull()
                }
            }
            val networks = runCatching { cm.allNetworks }.getOrNull().orEmpty()
            var bestHandle: Long? = null
            var bestPriority = Int.MIN_VALUE
            for (net in networks) {
                val caps = runCatching { cm.getNetworkCapabilities(net) }.getOrNull() ?: continue
                if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) continue
                val prio = TunnVpnNetworkRoamTracker.transportPriority(caps)
                if (bestHandle == null || prio > bestPriority) {
                    bestHandle = runCatching { net.networkHandle }.getOrNull()
                    bestPriority = prio
                }
            }
            return bestHandle
        }

        /**
         * Reads raw DNS resolver literals from the active physical (non-VPN)
         * Android network via [ConnectivityManager.getLinkProperties] and joins
         * them with commas for Go's `tunn_tun_start_json` (`sanitizeOSUpstreamDNS`
         * handles filtering, deduplication, formatting, and fallback).
         *
         * Call BEFORE [establishTun] so physical Wi-Fi/Cellular resolvers are
         * captured before the VPN interface comes up.
         */
        /**
         * Formats raw DNS resolver literals from a physical (non-VPN) Android
         * [LinkProperties] as a comma-separated string for Go's
         * `sanitizeOSUpstreamDNS`. Returns `null` when [lp] is `null`.
         */
        /**
         * Captures the active physical (non-VPN) Android network interfaces
         * and API 30+ `LinkProperties.nat64Prefix` via [TunnPhysicalNetworkSnapshot].
         */
        internal fun detectPhysicalNetworkSnapshot(
            context: Context,
            sdkInt: Int = Build.VERSION.SDK_INT,
            preferredDefaultHandle: Long? = null,
            excludedHandle: Long? = null,
        ): TunnPhysicalNetworkSnapshot? = TunnPhysicalNetworkSnapshot.capture(
            context = context,
            sdkInt = sdkInt,
            preferredDefaultHandle = preferredDefaultHandle,
            excludedHandle = excludedHandle,
        )

        internal fun formatUpstreamDNS(lp: LinkProperties?): String? {
            if (lp == null) return null
            return lp.dnsServers
                .mapNotNull { it.hostAddress?.trim()?.takeIf(String::isNotEmpty) }
                .joinToString(",")
        }

        @Suppress("DEPRECATION")
        internal fun detectSystemUpstreamDNS(context: Context): String {
            val cm = runCatching {
                context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            }.getOrNull() ?: return ""

            val servers = ArrayList<InetAddress>()
            val activeNet = runCatching { cm.activeNetwork }.getOrNull()
            if (activeNet != null) {
                val caps = runCatching { cm.getNetworkCapabilities(activeNet) }.getOrNull()
                val isVpn = caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true
                if (!isVpn) {
                    runCatching { cm.getLinkProperties(activeNet)?.dnsServers }
                        .getOrNull()
                        ?.let { servers.addAll(it) }
                }
            }
            if (servers.isEmpty()) {
                val networks = runCatching { cm.allNetworks }.getOrNull().orEmpty()
                for (net in networks) {
                    val caps = runCatching { cm.getNetworkCapabilities(net) }.getOrNull() ?: continue
                    if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                    if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) continue
                    runCatching { cm.getLinkProperties(net)?.dnsServers }
                        .getOrNull()
                        ?.let { servers.addAll(it) }
                }
            }
            return servers
                .mapNotNull { it.hostAddress?.trim()?.takeIf(String::isNotEmpty) }
                .joinToString(",")
        }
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
        stopNetworkMonitor()
        TunnVpnRuntime.onServiceRevoked(this)
        super.onRevoke()
    }

    override fun onDestroy() {
        stopNetworkMonitor()
        TunnVpnRuntime.onServiceDestroyed(this)
        super.onDestroy()
    }

    internal open fun establishTun(config: TunnVpnNetworkConfig): ParcelFileDescriptor? {
        val builder = configureTunBuilder(Builder(), config)
        return builder.establish()
    }

    internal open fun buildPhysicalNetworkRequest(): NetworkRequest =
        NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()

    internal fun startNetworkMonitor(
        initialPhysicalHandle: Long?,
        initialUpstreamDns: String? = null,
    ) {
        stopNetworkMonitor()
        val cm = runCatching {
            getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
        }.getOrNull() ?: return

        val request = buildPhysicalNetworkRequest()

        val cb = object : ConnectivityManager.NetworkCallback() {
            override fun onAvailable(network: Network) {
                if (networkCallback !== this) return
                val caps = runCatching { cm.getNetworkCapabilities(network) }.getOrNull()
                val isVpn = caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true
                val hasInternet = caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) ?: true
                val lp = if (!isVpn && hasInternet) {
                    runCatching { cm.getLinkProperties(network) }.getOrNull()
                } else {
                    null
                }
                roamTracker.onAvailable(
                    networkHandle = network.networkHandle,
                    isVpn = isVpn,
                    hasInternet = hasInternet,
                    transportPriority = TunnVpnNetworkRoamTracker.transportPriority(caps),
                    upstreamDns = formatUpstreamDNS(lp),
                    nat64Prefix = TunnPhysicalNetworkSnapshot.extractNat64Prefix(lp, sdkInt = sdkInt),
                    nat64PrefixKnown = lp != null,
                )
            }

            override fun onCapabilitiesChanged(
                network: Network,
                networkCapabilities: NetworkCapabilities,
            ) {
                if (networkCallback !== this) return
                val isVpn = networkCapabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
                val hasInternet = networkCapabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                val lp = if (!isVpn && hasInternet) {
                    runCatching { cm.getLinkProperties(network) }.getOrNull()
                } else {
                    null
                }
                roamTracker.onCapabilitiesChanged(
                    networkHandle = network.networkHandle,
                    isVpn = isVpn,
                    hasInternet = hasInternet,
                    transportPriority = TunnVpnNetworkRoamTracker.transportPriority(networkCapabilities),
                    upstreamDns = formatUpstreamDNS(lp),
                    nat64Prefix = TunnPhysicalNetworkSnapshot.extractNat64Prefix(lp, sdkInt = sdkInt),
                    nat64PrefixKnown = lp != null,
                )
            }

            override fun onLinkPropertiesChanged(
                network: Network,
                linkProperties: LinkProperties,
            ) {
                if (networkCallback !== this) return
                val caps = runCatching { cm.getNetworkCapabilities(network) }.getOrNull()
                val isVpn = caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true
                roamTracker.onLinkPropertiesChanged(
                    networkHandle = network.networkHandle,
                    isVpn = isVpn,
                    linkSignature = TunnVpnNetworkRoamTracker.linkSignature(linkProperties),
                    upstreamDns = formatUpstreamDNS(linkProperties),
                    nat64Prefix = TunnPhysicalNetworkSnapshot.extractNat64Prefix(linkProperties, sdkInt = sdkInt),
                    nat64PrefixKnown = true,
                )
            }

            override fun onLost(network: Network) {
                if (networkCallback !== this) return
                roamTracker.onLost(network.networkHandle)
            }
        }

        synchronized(monitorLock) {
            roamTracker.seedBaseline(initialPhysicalHandle, initialUpstreamDns)
            networkCallback = cb
            try {
                cm.registerNetworkCallback(request, cb)
            } catch (_: SecurityException) {
                networkCallback = null
                roamTracker.reset()
            } catch (_: RuntimeException) {
                networkCallback = null
                roamTracker.reset()
            }
        }
    }

    internal fun stopNetworkMonitor() {
        val cb = synchronized(monitorLock) {
            val existing = networkCallback
            networkCallback = null
            roamTracker.reset()
            existing
        }
        if (cb != null) {
            val cm = runCatching {
                getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            }.getOrNull()
            runCatching { cm?.unregisterNetworkCallback(cb) }
        }
    }

    internal fun updateNotification(exitNode: String?) {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
        runCatching { nm.notify(NOTIFICATION_ID, buildNotification(exitNode)) }
    }

    internal fun stopForegroundAndSelf() {
        stopNetworkMonitor()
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
            .setForegroundServiceBehavior(NotificationCompat.FOREGROUND_SERVICE_IMMEDIATE)
            .setContentIntent(pendingIntent)
            .build()
    }
}

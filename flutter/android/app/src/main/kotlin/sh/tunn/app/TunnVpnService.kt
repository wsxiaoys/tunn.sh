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
 * An IPv4 CIDR block (`address/prefixLength`) used for VPN route configuration.
 */
internal data class Ipv4Cidr(
    val address: String,
    val prefixLength: Int,
)

/**
 * Tracks underlying physical (non-VPN) Android networks and invokes [onRoam]
 * whenever the active physical network switches (e.g. Wi-Fi <-> Cellular),
 * recovers after losing all physical connectivity, or changes link addresses.
 *
 * Networks carrying [NetworkCapabilities.TRANSPORT_VPN] are always ignored so
 * the VPN interface itself can never trigger a self-roam loop.
 */
internal class TunnVpnNetworkRoamTracker(
    private val onRoam: () -> Unit,
) {
    private data class PhysicalNetwork(
        var priority: Int,
        var linkSignature: String = "",
    )

    private val lock = Any()
    private val networks = LinkedHashMap<Long, PhysicalNetwork>()
    private var hasBaseline: Boolean = false
    private var lastActiveHandle: Long? = null
    private var lastActiveLinkSignature: String = ""
    private var lostAllSinceLastActive: Boolean = false

    fun seedBaseline(initialPhysicalHandle: Long?) {
        synchronized(lock) {
            networks.clear()
            if (initialPhysicalHandle != null) {
                hasBaseline = true
                lastActiveHandle = initialPhysicalHandle
                lastActiveLinkSignature = ""
                lostAllSinceLastActive = false
            } else {
                hasBaseline = false
                lastActiveHandle = null
                lastActiveLinkSignature = ""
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
            lostAllSinceLastActive = false
        }
    }

    fun onAvailable(
        networkHandle: Long,
        isVpn: Boolean,
        hasInternet: Boolean,
        transportPriority: Int,
    ) {
        if (isVpn || !hasInternet) return
        val shouldRoam = synchronized(lock) {
            val existing = networks[networkHandle]
            if (existing != null) {
                existing.priority = transportPriority
            } else {
                networks[networkHandle] = PhysicalNetwork(priority = transportPriority)
            }
            evaluateLocked()
        }
        if (shouldRoam) onRoam()
    }

    fun onCapabilitiesChanged(
        networkHandle: Long,
        isVpn: Boolean,
        hasInternet: Boolean,
        transportPriority: Int,
    ) {
        val shouldRoam = synchronized(lock) {
            if (isVpn || !hasInternet) {
                networks.remove(networkHandle)
            } else {
                val existing = networks[networkHandle]
                if (existing != null) {
                    existing.priority = transportPriority
                } else {
                    networks[networkHandle] = PhysicalNetwork(priority = transportPriority)
                }
            }
            evaluateLocked()
        }
        if (shouldRoam) onRoam()
    }

    fun onLinkPropertiesChanged(
        networkHandle: Long,
        isVpn: Boolean,
        linkSignature: String,
    ) {
        if (isVpn) return
        val shouldRoam = synchronized(lock) {
            val existing = networks[networkHandle] ?: return@synchronized false
            existing.linkSignature = linkSignature
            evaluateLocked()
        }
        if (shouldRoam) onRoam()
    }

    fun onLost(networkHandle: Long) {
        val shouldRoam = synchronized(lock) {
            if (networks.remove(networkHandle) == null) {
                return@synchronized false
            }
            evaluateLocked()
        }
        if (shouldRoam) onRoam()
    }

    private fun evaluateLocked(): Boolean {
        val bestHandle = selectBestHandleLocked()
        if (!hasBaseline) {
            if (bestHandle != null) {
                hasBaseline = true
                lastActiveHandle = bestHandle
                lastActiveLinkSignature = networks[bestHandle]?.linkSignature.orEmpty()
                lostAllSinceLastActive = false
            }
            return false
        }
        if (bestHandle == null) {
            lostAllSinceLastActive = true
            lastActiveLinkSignature = ""
            return false
        }
        val bestSig = networks[bestHandle]?.linkSignature.orEmpty()
        if (lostAllSinceLastActive || bestHandle != lastActiveHandle) {
            lastActiveHandle = bestHandle
            lastActiveLinkSignature = bestSig
            lostAllSinceLastActive = false
            return true
        }
        if (bestSig.isNotEmpty()) {
            if (lastActiveLinkSignature.isEmpty()) {
                lastActiveLinkSignature = bestSig
            } else if (lastActiveLinkSignature != bestSig) {
                lastActiveLinkSignature = bestSig
                return true
            }
        }
        return false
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
    private val roamTracker = TunnVpnNetworkRoamTracker {
        TunnVpnRuntime.onPhysicalNetworkChanged()
    }

    companion object {
        const val ACTION_START = "sh.tunn.app.action.VPN_START"
        const val ACTION_STOP = "sh.tunn.app.action.VPN_STOP"

        const val NOTIFICATION_CHANNEL_ID = "tunn_vpn"
        const val NOTIFICATION_CHANNEL_NAME = "System VPN"
        const val NOTIFICATION_ID = 0x54554E56

        // Matches Go's internal/tun.DefaultMTU (1360) for safe compatibility across
        // Android OEM kernels and mobile links. iOS PacketTunnelProvider overrides
        // this to 4064 specifically to cut utun syscalls under iOS's strict 50 MiB
        // NetworkExtension memory budget.
        const val VPN_MTU = 1360
        const val VPN_ADDRESS = "198.18.0.2"
        const val VPN_PREFIX_LENGTH = 15
        const val VPN_DNS = "198.18.0.1"

        /**
         * Local/private IPv4 subnets excluded from the VPN tunnel, matching iOS
         * `PacketTunnelProvider.buildNetworkSettings()`.
         */
        internal val EXCLUDED_IPV4_ROUTES: List<Ipv4Cidr> = listOf(
            Ipv4Cidr("10.0.0.0", 8),
            Ipv4Cidr("172.16.0.0", 12),
            Ipv4Cidr("192.168.0.0", 16),
            Ipv4Cidr("127.0.0.0", 8),
            Ipv4Cidr("169.254.0.0", 16),
        )

        /**
         * Configures IPv4 routes on [builder] so all public traffic (plus the
         * `198.18.0.0/15` Fake-IP & virtual DNS range) enters the TUN while
         * [EXCLUDED_IPV4_ROUTES] bypass it directly to the local LAN/loopback.
         *
         * Uses [VpnService.Builder.excludeRoute] on Android 13+ (API 33+) and
         * the exact minimal split-route complement on Android 7-12 (API 24-32).
         */
        internal fun configureRoutes(
            builder: Builder,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ) {
            if (sdkInt >= Build.VERSION_CODES.TIRAMISU) {
                builder.addRoute("0.0.0.0", 0)
                for (cidr in EXCLUDED_IPV4_ROUTES) {
                    builder.excludeRoute(
                        IpPrefix(InetAddress.getByName(cidr.address), cidr.prefixLength),
                    )
                }
            } else {
                for (cidr in computeIncludedIpv4Routes(EXCLUDED_IPV4_ROUTES)) {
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
         * Applies TUN interface parameters, routes, and meteredness settings to
         * [builder] before [Builder.establish].
         *
         * Intentionally leaves `setUnderlyingNetworks` unset (default `null`)
         * so Android inherits meteredness from the active physical network, and
         * never calls `addDisallowedApplication` because the in-app WebView
         * must route through the VPN for `*.tunn` and Exit Nodes while
         * `libtunn` outbound sockets already bypass TUN via [VpnService.protect].
         */
        internal fun configureTunBuilder(
            builder: Builder,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ): Builder {
            builder.setSession("tunn.sh")
            builder.setMtu(VPN_MTU)
            builder.addAddress(VPN_ADDRESS, VPN_PREFIX_LENGTH)
            builder.addDnsServer(VPN_DNS)
            builder.setBlocking(false)
            configureRoutes(builder, sdkInt)
            configureMetered(builder, sdkInt)
            return builder
        }

        /**
         * Computes the minimal, sorted, non-overlapping list of IPv4 CIDRs
         * covering `0.0.0.0/0` minus [excluded].
         */
        internal fun computeIncludedIpv4Routes(
            excluded: List<Ipv4Cidr> = EXCLUDED_IPV4_ROUTES,
        ): List<Ipv4Cidr> {
            val maxAddr = 0xFFFFFFFFL
            val intervals = excluded
                .map { cidr ->
                    val prefix = cidr.prefixLength.coerceIn(0, 32)
                    val base = ipv4ToLong(cidr.address)
                    val mask = if (prefix == 0) 0L else (maxAddr shl (32 - prefix)) and maxAddr
                    val start = base and mask
                    val size = 1L shl (32 - prefix)
                    start to (start + size - 1L)
                }
                .sortedBy { it.first }

            val merged = ArrayList<Pair<Long, Long>>(intervals.size)
            for ((start, end) in intervals) {
                if (merged.isEmpty() || start > merged.last().second + 1L) {
                    merged.add(start to end)
                } else {
                    val prev = merged.removeAt(merged.lastIndex)
                    merged.add(prev.first to maxOf(prev.second, end))
                }
            }

            val included = ArrayList<Ipv4Cidr>()
            var cursor = 0L
            for ((exStart, exEnd) in merged) {
                if (cursor < exStart) {
                    appendRangeAsCidrs(included, cursor, exStart - 1L)
                }
                cursor = exEnd + 1L
            }
            if (cursor <= maxAddr) {
                appendRangeAsCidrs(included, cursor, maxAddr)
            }
            return included
        }

        private fun appendRangeAsCidrs(out: MutableList<Ipv4Cidr>, rangeStart: Long, rangeEnd: Long) {
            var cur = rangeStart
            while (cur <= rangeEnd) {
                val remaining = rangeEnd - cur + 1L
                val maxAligned = if (cur == 0L) 1L shl 32 else cur and -cur
                var blockSize = maxAligned
                while (blockSize > remaining) {
                    blockSize = blockSize ushr 1
                }
                val trailingZeros = java.lang.Long.numberOfTrailingZeros(blockSize)
                val prefixLen = 32 - trailingZeros
                out.add(Ipv4Cidr(longToIpv4(cur), prefixLen))
                cur += blockSize
            }
        }

        internal fun ipv4ToLong(address: String): Long {
            val parts = address.split('.')
            require(parts.size == 4) { "Invalid IPv4 address: $address" }
            var value = 0L
            for (part in parts) {
                val octet = part.toInt()
                require(octet in 0..255) { "Invalid IPv4 octet in: $address" }
                value = (value shl 8) or octet.toLong()
            }
            return value
        }

        internal fun longToIpv4(value: Long): String {
            val b0 = (value ushr 24) and 0xFF
            val b1 = (value ushr 16) and 0xFF
            val b2 = (value ushr 8) and 0xFF
            val b3 = value and 0xFF
            return "$b0.$b1.$b2.$b3"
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
         * Reads DNS resolvers from the active physical (non-VPN) Android network
         * via [ConnectivityManager.getLinkProperties]. Call BEFORE [establishTun]
         * so the VPN interface's own virtual DNS IP ([VPN_DNS]) is never selected.
         */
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
            return formatUpstreamDNS(servers, tunnelDNSIP = VPN_DNS)
        }

        /**
         * Normalizes and filters physical-network DNS [InetAddress] entries for
         * `tunn_tun_start`, skipping [tunnelDNSIP], Fake-IP (`198.18.0.0/15`),
         * loopback, unspecified, link-local, and multicast addresses. Appends
         * `"default"` when non-empty so Go's dual-stack policy defaults remain
         * available as fallbacks across network roams.
         */
        internal fun formatUpstreamDNS(
            rawServers: List<InetAddress>,
            tunnelDNSIP: String = VPN_DNS,
        ): String {
            val trimmedTunnelDNS = tunnelDNSIP.trim()
            val out = LinkedHashSet<String>()
            for (addr in rawServers) {
                if (addr.isAnyLocalAddress ||
                    addr.isLoopbackAddress ||
                    addr.isLinkLocalAddress ||
                    addr.isMulticastAddress
                ) {
                    continue
                }
                val bytes = addr.address ?: continue
                val host = addr.hostAddress?.substringBefore('%')?.trim() ?: continue
                if (host.isEmpty() || host == trimmedTunnelDNS) continue
                when (bytes.size) {
                    4 -> {
                        val b0 = bytes[0].toInt() and 0xff
                        val b1 = bytes[1].toInt() and 0xff
                        // Skip 0.0.0.0/8, 127.0.0.0/8, 169.254.0.0/16, 198.18.0.0/15, >=224.0.0.0
                        if (b0 == 0 || b0 == 127 || b0 >= 224) continue
                        if (b0 == 169 && b1 == 254) continue
                        if (b0 == 198 && (b1 and 0xfe) == 18) continue
                        out.add("$host:53")
                    }
                    16 -> {
                        out.add("[$host]:53")
                    }
                }
            }
            if (out.isEmpty()) return ""
            return (out + "default").joinToString(",")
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

    internal fun establishTun(): ParcelFileDescriptor? {
        val builder = configureTunBuilder(Builder())
        return builder.establish()
    }

    internal open fun buildPhysicalNetworkRequest(): NetworkRequest =
        NetworkRequest.Builder()
            .addCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
            .addCapability(NetworkCapabilities.NET_CAPABILITY_NOT_VPN)
            .build()

    internal fun startNetworkMonitor(initialPhysicalHandle: Long?) {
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
                roamTracker.onAvailable(
                    networkHandle = network.networkHandle,
                    isVpn = isVpn,
                    hasInternet = hasInternet,
                    transportPriority = TunnVpnNetworkRoamTracker.transportPriority(caps),
                )
            }

            override fun onCapabilitiesChanged(
                network: Network,
                networkCapabilities: NetworkCapabilities,
            ) {
                if (networkCallback !== this) return
                val isVpn = networkCapabilities.hasTransport(NetworkCapabilities.TRANSPORT_VPN)
                val hasInternet = networkCapabilities.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)
                roamTracker.onCapabilitiesChanged(
                    networkHandle = network.networkHandle,
                    isVpn = isVpn,
                    hasInternet = hasInternet,
                    transportPriority = TunnVpnNetworkRoamTracker.transportPriority(networkCapabilities),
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
                )
            }

            override fun onLost(network: Network) {
                if (networkCallback !== this) return
                roamTracker.onLost(network.networkHandle)
            }
        }

        synchronized(monitorLock) {
            roamTracker.seedBaseline(initialPhysicalHandle)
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

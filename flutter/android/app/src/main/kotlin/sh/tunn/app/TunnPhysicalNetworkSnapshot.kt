package sh.tunn.app

import android.annotation.SuppressLint
import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import org.json.JSONArray
import org.json.JSONObject

/**
 * A single non-VPN physical Android network interface entry matching Go's
 * `internal/x/netiface.PlatformInterface` schema.
 */
internal data class TunnPhysicalInterface(
    val name: String,
    val addrs: List<String>,
    val isDefault: Boolean,
    val isUp: Boolean = true,
    val isLoopback: Boolean = false,
    val isPointToPoint: Boolean = false,
)

/**
 * Point-in-time snapshot of active physical (non-VPN) Android network
 * interfaces and the default physical network's RFC 6052 NAT64 prefix
 * (API 30+ `LinkProperties.getNat64Prefix()`).
 *
 * Shared by both the foreground Flutter bridge ([TunnNetworkPathMonitor]) and
 * the headless background VPN lifecycle ([TunnVpnService] / [TunnVpnRuntime])
 * so an active in-process `TunnVpnService` (`tun0`, `198.18.0.2/15`) never
 * poisons Go's `netiface` default route or `HasRoutedPublicIPv6()`.
 */
internal data class TunnPhysicalNetworkSnapshot(
    val interfaces: List<TunnPhysicalInterface>,
    val nat64Prefix: String? = null,
) {
    fun toBridge(): BridgeNetworkInterfacesSnapshot = BridgeNetworkInterfacesSnapshot(
        interfaces = interfaces.map { iface ->
            BridgeNetworkInterface(
                name = iface.name,
                addrs = iface.addrs,
                isDefault = iface.isDefault,
                isUp = iface.isUp,
                isLoopback = iface.isLoopback,
                isPointToPoint = iface.isPointToPoint,
            )
        },
        nat64Prefix = nat64Prefix,
    )

    fun toPlatformInterfacesJson(): String {
        val array = JSONArray()
        for (iface in interfaces) {
            val obj = JSONObject()
            obj.put("name", iface.name)
            val addrsArray = JSONArray()
            for (addr in iface.addrs) {
                addrsArray.put(addr)
            }
            obj.put("addrs", addrsArray)
            obj.put("is_default", iface.isDefault)
            obj.put("is_up", iface.isUp)
            obj.put("is_loopback", iface.isLoopback)
            obj.put("is_point_to_point", iface.isPointToPoint)
            array.put(obj)
        }
        return array.toString()
    }

    private data class NetworkCandidate(
        val network: Network,
        val handle: Long?,
        val name: String,
        val linkProperties: LinkProperties,
        val capabilities: NetworkCapabilities?,
        val hasInternet: Boolean,
    )

    companion object {
        /**
         * Captures a physical-network snapshot from [context]'s
         * [ConnectivityManager], or returns `null` if [ConnectivityManager] is
         * unavailable.
         */
        fun capture(
            context: Context,
            sdkInt: Int = Build.VERSION.SDK_INT,
            preferredDefaultHandle: Long? = null,
            excludedHandle: Long? = null,
        ): TunnPhysicalNetworkSnapshot? {
            val cm = runCatching {
                context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            }.getOrNull() ?: return null
            return capture(
                cm = cm,
                sdkInt = sdkInt,
                preferredDefaultHandle = preferredDefaultHandle,
                excludedHandle = excludedHandle,
            )
        }

        /**
         * Captures all physical (non-VPN) interfaces from [cm], marks only the
         * best active internet-capable physical network `isDefault = true`, and
         * extracts its API 30+ `LinkProperties.nat64Prefix` when present.
         */
        @Suppress("DEPRECATION")
        fun capture(
            cm: ConnectivityManager,
            sdkInt: Int = Build.VERSION.SDK_INT,
            preferredDefaultHandle: Long? = null,
            excludedHandle: Long? = null,
        ): TunnPhysicalNetworkSnapshot {
            val activeNet = runCatching { cm.activeNetwork }.getOrNull()
            val networks = LinkedHashSet<Network>()
            if (activeNet != null) {
                networks.add(activeNet)
            }
            runCatching { cm.allNetworks }.getOrNull()?.forEach { networks.add(it) }

            val candidates = ArrayList<NetworkCandidate>(networks.size)
            for (net in networks) {
                val handle = runCatching { net.networkHandle }.getOrNull()
                if (excludedHandle != null && handle == excludedHandle) {
                    continue
                }
                val caps = runCatching { cm.getNetworkCapabilities(net) }.getOrNull()
                if (caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true) {
                    continue
                }
                val lp = runCatching { cm.getLinkProperties(net) }.getOrNull() ?: continue
                val name = lp.interfaceName?.trim().orEmpty()
                if (name.isEmpty()) {
                    continue
                }
                val hasInternet = caps?.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET) == true
                candidates.add(
                    NetworkCandidate(
                        network = net,
                        handle = handle,
                        name = name,
                        linkProperties = lp,
                        capabilities = caps,
                        hasInternet = hasInternet,
                    ),
                )
            }

            val defaultCandidate = selectDefaultCandidate(
                candidates = candidates,
                activeNet = activeNet,
                preferredDefaultHandle = preferredDefaultHandle,
            )

            val out = ArrayList<TunnPhysicalInterface>(candidates.size)
            val seenNames = HashSet<String>()

            fun appendCandidate(candidate: NetworkCandidate, isDefault: Boolean) {
                if (!seenNames.add(candidate.name)) return
                val addrs = ArrayList<String>()
                for (la in candidate.linkProperties.linkAddresses) {
                    val host = la.address?.hostAddress?.substringBefore('%')?.trim()
                    if (host.isNullOrEmpty()) continue
                    addrs.add("$host/${la.prefixLength}")
                }
                out.add(
                    TunnPhysicalInterface(
                        name = candidate.name,
                        addrs = addrs,
                        isDefault = isDefault,
                        isUp = true,
                        isLoopback = false,
                        isPointToPoint = false,
                    ),
                )
            }

            // Append default physical interface first so a stale duplicate with
            // the same interface name can never shadow its addresses or isDefault flag.
            if (defaultCandidate != null) {
                appendCandidate(defaultCandidate, isDefault = true)
            }
            for (candidate in candidates) {
                if (candidate === defaultCandidate) continue
                appendCandidate(candidate, isDefault = false)
            }

            val nat64Prefix = defaultCandidate?.let { extractNat64Prefix(it.linkProperties, sdkInt) }
            return TunnPhysicalNetworkSnapshot(
                interfaces = out,
                nat64Prefix = nat64Prefix,
            )
        }

        private fun selectDefaultCandidate(
            candidates: List<NetworkCandidate>,
            activeNet: Network?,
            preferredDefaultHandle: Long?,
        ): NetworkCandidate? {
            if (preferredDefaultHandle != null) {
                val preferred = candidates.firstOrNull {
                    it.hasInternet && it.handle == preferredDefaultHandle
                }
                if (preferred != null) {
                    return preferred
                }
            }
            if (activeNet != null) {
                val active = candidates.firstOrNull {
                    it.hasInternet && it.network == activeNet
                }
                if (active != null) {
                    return active
                }
            }
            var best: NetworkCandidate? = null
            var bestPriority = Int.MIN_VALUE
            for (candidate in candidates) {
                if (!candidate.hasInternet) continue
                val prio = TunnVpnNetworkRoamTracker.transportPriority(candidate.capabilities)
                if (best == null || prio > bestPriority) {
                    best = candidate
                    bestPriority = prio
                }
            }
            return best
        }

        @SuppressLint("NewApi")
        internal fun extractNat64Prefix(
            lp: LinkProperties?,
            sdkInt: Int = Build.VERSION.SDK_INT,
        ): String? {
            if (lp == null || sdkInt < Build.VERSION_CODES.R) return null
            val prefix = runCatching { lp.nat64Prefix }.getOrNull() ?: return null
            val host = runCatching { prefix.address.hostAddress?.substringBefore('%')?.trim() }
                .getOrNull()
                .orEmpty()
            if (host.isEmpty()) return null
            val len = runCatching { prefix.prefixLength }.getOrNull() ?: return null
            if (len <= 0) return null
            return "$host/$len"
        }
    }
}

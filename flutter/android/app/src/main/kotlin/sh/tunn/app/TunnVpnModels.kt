package sh.tunn.app

import org.json.JSONArray
import org.json.JSONObject

internal enum class TunnVpnStatus {
    DISCONNECTED,
    CONNECTING,
    CONNECTED,
    DISCONNECTING,
    INVALID,
    UNAVAILABLE;

    fun toBridge(): BridgeVpnStatus = when (this) {
        DISCONNECTED -> BridgeVpnStatus.DISCONNECTED
        CONNECTING -> BridgeVpnStatus.CONNECTING
        CONNECTED -> BridgeVpnStatus.CONNECTED
        DISCONNECTING -> BridgeVpnStatus.DISCONNECTING
        INVALID -> BridgeVpnStatus.INVALID
        UNAVAILABLE -> BridgeVpnStatus.UNAVAILABLE
    }
}

internal data class TunnVpnSnapshot(
    val status: TunnVpnStatus,
    val profileInstalled: Boolean,
    val exitNode: String? = null,
    val exitStatus: String = "",
    val routePolicy: String = "",
    val lastError: String? = null,
) {
    fun toBridge(): BridgeVpnSnapshot = BridgeVpnSnapshot(
        status = status.toBridge(),
        profileInstalled = profileInstalled,
        exitNode = exitNode?.takeIf { it.isNotEmpty() },
        exitStatus = exitStatus,
        routePolicy = routePolicy,
        lastError = lastError?.takeIf { it.isNotEmpty() },
    )
}

/**
 * An IPv4 CIDR block (`address/prefixLength`) returned by Go's
 * `tunn_tun_network_config` for Android [android.net.VpnService.Builder] route setup.
 */
internal data class Ipv4Cidr(
    val address: String,
    val prefixLength: Int,
) {
    companion object {
        fun parse(raw: String): Ipv4Cidr? {
            val slash = raw.indexOf('/')
            if (slash <= 0 || slash == raw.lastIndex) return null
            val addr = raw.substring(0, slash).trim()
            val prefix = raw.substring(slash + 1).trim().toIntOrNull() ?: return null
            if (addr.isEmpty() || prefix !in 0..32) return null
            return Ipv4Cidr(addr, prefix)
        }
    }
}

/**
 * Authoritative Android TUN interface parameters fetched from Go `libtunn`
 * (`tunn_tun_network_config`).
 */
internal data class TunnVpnNetworkConfig(
    val mtu: Int,
    val localAddress: String,
    val prefixLength: Int,
    val dnsAddress: String,
    val excludedIpv4Cidrs: List<Ipv4Cidr>,
    val includedIpv4Cidrs: List<Ipv4Cidr>,
)

internal data class TunnVpnStartParams(
    val relay: String,
    val keyPEM: String,
    val hostKeyLine: String,
    val nodesJSON: String,
    val exitNode: String,
    val routePolicy: String,
    val rewriteHostsJSON: String = "[]",
) {
    /**
     * Encodes the `configJSON` payload for `tunn_tun_start_json`. Private key
     * material ([keyPEM]) is passed separately and never embedded in JSON.
     */
    fun encodeConfigJson(mtu: Int, upstreamDNS: String): String {
        val obj = JSONObject()
        obj.put("mtu", mtu)
        obj.put("relay", relay)
        obj.put("host_key", hostKeyLine)
        obj.put("nodes", if (nodesJSON.isBlank()) JSONArray() else JSONArray(nodesJSON))
        obj.put("exit_node", exitNode)
        obj.put("route_policy", routePolicy)
        obj.put("upstream_dns", upstreamDNS)
        obj.put("rewrite_hosts", if (rewriteHostsJSON.isBlank()) JSONArray() else JSONArray(rewriteHostsJSON))
        return obj.toString()
    }

    companion object {
        fun fromBridge(config: BridgeVpnStartConfig): TunnVpnStartParams {
            return TunnVpnStartParams(
                relay = config.relay,
                keyPEM = config.keyPem,
                hostKeyLine = config.hostKeyLine,
                nodesJSON = encodeNodesJson(config.nodes),
                exitNode = config.exitNode,
                routePolicy = config.routePolicy,
                rewriteHostsJSON = encodeStringListJson(config.rewriteHosts),
            )
        }

        fun encodeStringListJson(list: List<String>): String {
            val array = JSONArray()
            for (item in list) {
                array.put(item)
            }
            return array.toString()
        }

        fun encodeNodesJson(nodes: List<BridgeVpnNode>): String {
            val array = JSONArray()
            for (node in nodes) {
                val obj = JSONObject()
                obj.put("name", node.name)
                obj.put("host_key", node.hostKey)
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
    /**
     * Uniform decoder for all `tunn_tun_*` control/status JSON replies:
     * `{"ok":true,"id":...,"node":...,"status":...,"policy":...}` or `{"error":"..."}`.
     */
    fun parseReply(raw: String): TunnVpnNativeResult {
        val obj = parseObject(raw) ?: return TunnVpnNativeResult(
            ok = false,
            error = "Invalid JSON response from native VPN.",
        )
        val err = obj.optCleanString("error").orEmpty()
        if (err.isNotEmpty()) {
            return TunnVpnNativeResult(ok = false, error = err)
        }
        if (!obj.optBoolean("ok", false)) {
            return TunnVpnNativeResult(ok = false)
        }
        return TunnVpnNativeResult(
            ok = true,
            id = obj.optCleanString("id")?.takeIf { it.isNotEmpty() },
            node = obj.optCleanString("node")?.takeIf { it.isNotEmpty() },
            status = obj.optCleanString("status").orEmpty(),
            policy = obj.optCleanString("policy"),
        )
    }

    /**
     * Decodes Go's `tunn_tun_network_config()` JSON payload.
     */
    fun parseNetworkConfig(raw: String): Result<TunnVpnNetworkConfig> {
        val obj = parseObject(raw)
            ?: return Result.failure(IllegalStateException("Invalid JSON response from native VPN networkConfig."))
        val err = obj.optCleanString("error").orEmpty()
        if (err.isNotEmpty()) {
            return Result.failure(IllegalStateException(err))
        }
        if (!obj.optBoolean("ok", false)) {
            return Result.failure(IllegalStateException("Native VPN networkConfig failed."))
        }
        val mtu = obj.optInt("mtu", 0)
        val localAddress = obj.optCleanString("local_address").orEmpty()
        val prefixLength = obj.optInt("prefix_length", -1)
        val dnsAddress = obj.optCleanString("dns_address").orEmpty()
        val excluded = parseCidrList(obj.optJSONArray("excluded_ipv4_cidrs"))
        val included = parseCidrList(obj.optJSONArray("included_ipv4_cidrs"))
        if (mtu <= 0 || localAddress.isEmpty() || prefixLength !in 0..32 ||
            dnsAddress.isEmpty() || excluded == null || included.isNullOrEmpty()
        ) {
            return Result.failure(IllegalStateException("Invalid native VPN network config."))
        }
        return Result.success(
            TunnVpnNetworkConfig(
                mtu = mtu,
                localAddress = localAddress,
                prefixLength = prefixLength,
                dnsAddress = dnsAddress,
                excludedIpv4Cidrs = excluded,
                includedIpv4Cidrs = included,
            ),
        )
    }

    private fun parseCidrList(arr: JSONArray?): List<Ipv4Cidr>? {
        if (arr == null) return null
        val out = ArrayList<Ipv4Cidr>(arr.length())
        for (i in 0 until arr.length()) {
            val raw = if (arr.isNull(i)) "" else arr.optString(i, "")
            val parsed = Ipv4Cidr.parse(raw) ?: return null
            out.add(parsed)
        }
        return out
    }

    private fun JSONObject.optCleanString(key: String): String? =
        if (has(key) && !isNull(key)) optString(key, "").trim() else null

    private fun parseObject(raw: String): JSONObject? =
        runCatching { JSONObject(raw) }.getOrNull()
}

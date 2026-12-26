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

internal data class TunnVpnStartParams(
    val relay: String,
    val user: String,
    val keyPEM: String,
    val hostKeyLine: String,
    val nodesJSON: String,
    val exitNode: String,
    val routePolicy: String,
    val upstreamDNS: String,
    val rewriteHostsJSON: String = "[]",
) {
    companion object {
        fun fromBridge(config: BridgeVpnStartConfig): TunnVpnStartParams {
            val user = config.user.takeIf { it.isNotEmpty() } ?: "tunn.sh"
            return TunnVpnStartParams(
                relay = config.relay,
                user = user,
                keyPEM = config.keyPem,
                hostKeyLine = config.hostKeyLine,
                nodesJSON = encodeNodesJson(config.nodes),
                exitNode = config.exitNode,
                routePolicy = config.routePolicy,
                upstreamDNS = config.upstreamDns,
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
            policy = if (obj.has("policy") && !obj.isNull("policy")) {
                obj.optString("policy", "").trim()
            } else {
                null
            },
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
            policy = if (obj.has("policy") && !obj.isNull("policy")) {
                obj.optString("policy", "").trim()
            } else {
                null
            },
        )
    }

    private fun parseObject(raw: String): JSONObject? =
        runCatching { JSONObject(raw) }.getOrNull()
}

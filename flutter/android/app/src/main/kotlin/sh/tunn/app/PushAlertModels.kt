package sh.tunn.app

import org.json.JSONArray
import org.json.JSONObject
import java.text.SimpleDateFormat
import java.util.Calendar
import java.util.Date
import java.util.GregorianCalendar
import java.util.Locale
import java.util.TimeZone

/**
 * Shared push decryption key material persisted locally by the Flutter app and
 * read by [TunnFirebaseMessagingService] when background FCM alerts arrive.
 *
 * Byte fields (`x25519_priv` and every value in `nodes`) are encoded as
 * 64-character lowercase hex strings (32 raw bytes), matching the golden
 * vectors in `testdata/envelopes/vectors.json` and iOS `SharedPushKeychain`.
 *
 * - `x25519_priv`: unclamped 32-byte X25519 private scalar derived as
 *   `SHA512(ed25519_seed)[0..<32]` (for legacy software Ed25519 rooms; empty
 *   for hardware-key-only rooms). BouncyCastle's `X25519` clamps internally,
 *   matching Go's `curve25519.X25519` and Apple CryptoKit.
 * - `hw_key_id`: optional Android Keystore (StrongBox/TEE) P-256 key identifier
 *   stored in [HardwareKeyStore] (for hardware-backed rooms decrypting 125-byte
 *   P-256 ECDH wrapped DEKs).
 * - `room_id`: the paired room identifier; alerts for any other room are
 *   rejected.
 * - `nodes`: map of `nodeName -> 32-byte Ed25519 host public key (lowercase hex)`.
 */
data class SharedPushKeychain(
    val x25519Priv: String = "",
    val roomId: String,
    val nodes: Map<String, String>,
    val hwKeyId: String? = null,
) {
    fun encode(): String {
        val nodesObj = JSONObject()
        for ((k, v) in nodes) {
            nodesObj.put(k, v)
        }
        val obj = JSONObject()
            .put("x25519_priv", x25519Priv)
            .put("room_id", roomId)
            .put("nodes", nodesObj)
        val normalizedHwKeyId = hwKeyId?.takeIf { it.isNotEmpty() }
        if (normalizedHwKeyId != null) {
            obj.put("hw_key_id", normalizedHwKeyId)
        }
        return obj.toString()
    }

    fun encodeBytes(): ByteArray = encode().toByteArray(Charsets.UTF_8)

    companion object {
        fun decode(json: String): SharedPushKeychain? {
            if (json.isBlank()) return null
            val obj = runCatching { JSONObject(json) }.getOrNull() ?: return null
            val x25519Priv = obj.optNonNullString("x25519_priv") ?: ""
            val hwKeyId = obj.optNonNullString("hw_key_id")?.takeIf { it.isNotEmpty() }
            if (x25519Priv.isEmpty() && hwKeyId == null) return null
            val roomId = obj.optNonNullString("room_id") ?: return null
            val nodesObj = obj.optJSONObject("nodes") ?: return null
            val nodes = LinkedHashMap<String, String>()
            val iter = nodesObj.keys()
            while (iter.hasNext()) {
                val key = iter.next()
                val value = nodesObj.optNonNullString(key) ?: return null
                nodes[key] = value
            }
            return SharedPushKeychain(
                x25519Priv = x25519Priv,
                roomId = roomId,
                nodes = nodes,
                hwKeyId = hwKeyId,
            )
        }

        fun decode(bytes: ByteArray): SharedPushKeychain? {
            if (bytes.isEmpty()) return null
            return decode(String(bytes, Charsets.UTF_8))
        }
    }
}

/**
 * Sealed alert envelope carried inside an FCM data message or JSON payload.
 */
data class PushAlertEnvelope(
    val room: String,
    val node: String,
    val id: String,
    val ct: String,
    val sig: String,
    val keys: List<String>,
) {
    companion object {
        /**
         * Parses an envelope from an FCM flat string-keyed data map:
         * `v` (optional, must be `"1"` if present), `id`, `room`, `node`,
         * `ct`, `sig`, and `key` (single wrapped DEK) or `keys` (JSON object/array).
         * Also tolerates a JSON-encoded `tunn` field if present.
         */
        fun fromFcmData(data: Map<String, String>): PushAlertEnvelope? {
            if (data.isEmpty()) return null

            val version = data["v"]
            if (!version.isNullOrEmpty() && version != "1") {
                return null
            }

            val tunnJson = data["tunn"]
            if (!tunnJson.isNullOrEmpty() && data["ct"].isNullOrEmpty()) {
                val parsed = fromJson(tunnJson) ?: return null
                return if (parsed.keys.isEmpty()) null else parsed
            }

            val room = data["room"]?.takeIf { it.isNotEmpty() } ?: return null
            val node = data["node"]?.takeIf { it.isNotEmpty() } ?: return null
            val id = data["id"]?.takeIf { it.isNotEmpty() } ?: return null
            val ct = data["ct"]?.takeIf { it.isNotEmpty() } ?: return null
            val sig = data["sig"]?.takeIf { it.isNotEmpty() } ?: return null

            val singleKey = data["key"]?.takeIf { it.isNotEmpty() }
            val keys: List<String> = when {
                singleKey != null -> listOf(singleKey)
                !data["keys"].isNullOrEmpty() -> parseKeysJson(data["keys"]!!) ?: return null
                else -> return null
            }
            if (keys.isEmpty()) return null

            return PushAlertEnvelope(
                room = room,
                node = node,
                id = id,
                ct = ct,
                sig = sig,
                keys = keys,
            )
        }

        fun fromJson(json: String): PushAlertEnvelope? {
            if (json.isBlank()) return null
            val obj = runCatching { JSONObject(json) }.getOrNull() ?: return null
            return fromJsonObject(obj)
        }

        fun fromJsonObject(obj: JSONObject): PushAlertEnvelope? {
            if (obj.has("v") && !obj.isNull("v")) {
                val rawV = obj.get("v")
                val validV = when (rawV) {
                    is Number -> rawV.toInt() == 1 && rawV.toDouble() == 1.0
                    is String -> rawV == "1"
                    else -> false
                }
                if (!validV) return null
            }

            val room = obj.optNonNullString("room") ?: return null
            val node = obj.optNonNullString("node") ?: return null
            val id = obj.optNonNullString("id") ?: return null
            val ct = obj.optNonNullString("ct") ?: return null
            val sig = obj.optNonNullString("sig") ?: return null

            val keys: List<String> = when {
                obj.has("keys") && !obj.isNull("keys") -> {
                    when (val rawKeys = obj.get("keys")) {
                        is JSONObject -> extractKeysFromJsonObject(rawKeys) ?: return null
                        is JSONArray -> extractKeysFromJsonArray(rawKeys) ?: return null
                        else -> return null
                    }
                }
                obj.has("key") && !obj.isNull("key") -> {
                    val single = obj.optNonNullString("key") ?: return null
                    if (single.isEmpty()) emptyList() else listOf(single)
                }
                else -> return null
            }

            return PushAlertEnvelope(
                room = room,
                node = node,
                id = id,
                ct = ct,
                sig = sig,
                keys = keys,
            )
        }

        private fun parseKeysJson(raw: String): List<String>? {
            val trimmed = raw.trim()
            return when {
                trimmed.startsWith("{") -> {
                    val obj = runCatching { JSONObject(trimmed) }.getOrNull() ?: return null
                    extractKeysFromJsonObject(obj)
                }
                trimmed.startsWith("[") -> {
                    val arr = runCatching { JSONArray(trimmed) }.getOrNull() ?: return null
                    extractKeysFromJsonArray(arr)
                }
                else -> null
            }
        }

        private fun extractKeysFromJsonObject(obj: JSONObject): List<String>? {
            val out = ArrayList<String>()
            val iter = obj.keys()
            while (iter.hasNext()) {
                val k = iter.next()
                val v = obj.optNonNullString(k) ?: return null
                out.add(v)
            }
            return out
        }

        private fun extractKeysFromJsonArray(arr: JSONArray): List<String>? {
            val out = ArrayList<String>(arr.length())
            for (i in 0 until arr.length()) {
                if (arr.isNull(i)) return null
                val v = arr.get(i) as? String ?: return null
                out.add(v)
            }
            return out
        }
    }
}

/**
 * Host-signed silent alert dismissal carried inside an FCM data message or JSON
 * payload.
 */
data class PushAlertDismiss(
    val v: Int = 1,
    val action: String,
    val id: String,
    val room: String,
    val node: String,
    val sig: String,
) {
    companion object {
        /**
         * Parses a dismissal from an FCM flat string-keyed data map:
         * `action` (must be `"dismiss"`), `v` (optional, must be `"1"` if present),
         * `id`, `room`, `node`, `sig`. Also tolerates a JSON-encoded `tunn` field
         * if present.
         */
        fun fromFcmData(data: Map<String, String>): PushAlertDismiss? {
            if (data.isEmpty()) return null

            val tunnJson = data["tunn"]
            if (!tunnJson.isNullOrEmpty() && data["action"].isNullOrEmpty()) {
                return fromJson(tunnJson)
            }

            val action = data["action"]
            if (action != "dismiss") return null

            val version = data["v"]
            if (!version.isNullOrEmpty() && version != "1") {
                return null
            }

            val id = data["id"]?.takeIf { it.isNotEmpty() } ?: return null
            val room = data["room"]?.takeIf { it.isNotEmpty() } ?: return null
            val node = data["node"]?.takeIf { it.isNotEmpty() } ?: return null
            val sig = data["sig"]?.takeIf { it.isNotEmpty() } ?: return null

            return PushAlertDismiss(
                v = 1,
                action = action,
                id = id,
                room = room,
                node = node,
                sig = sig,
            )
        }

        fun fromJson(json: String): PushAlertDismiss? {
            if (json.isBlank()) return null
            val obj = runCatching { JSONObject(json) }.getOrNull() ?: return null
            return fromJsonObject(obj)
        }

        fun fromJsonObject(obj: JSONObject): PushAlertDismiss? {
            val action = obj.optNonNullString("action") ?: return null
            if (action != "dismiss") return null

            if (obj.has("v") && !obj.isNull("v")) {
                val rawV = obj.get("v")
                val validV = when (rawV) {
                    is Number -> rawV.toInt() == 1 && rawV.toDouble() == 1.0
                    is String -> rawV == "1"
                    else -> false
                }
                if (!validV) return null
            }

            val id = obj.optNonNullString("id") ?: return null
            val room = obj.optNonNullString("room") ?: return null
            val node = obj.optNonNullString("node") ?: return null
            val sig = obj.optNonNullString("sig") ?: return null

            return PushAlertDismiss(
                v = 1,
                action = action,
                id = id,
                room = room,
                node = node,
                sig = sig,
            )
        }
    }
}

/**
 * Verified alert dismissal persisted in the encrypted local dismissed queue so
 * the Flutter app can sync its Inbox and [TunnFirebaseMessagingService] can
 * suppress out-of-order alerts for already-dismissed IDs.
 */
data class DismissedPushAlert(
    val id: String,
    val room: String,
    val node: String,
    val dismissedAt: String,
) {
    fun toJson(): String = JSONObject()
        .put("id", id)
        .put("room", room)
        .put("node", node)
        .put("dismissed_at", dismissedAt)
        .toString()

    companion object {
        fun from(
            dismiss: PushAlertDismiss,
            dismissedAtMillis: Long = System.currentTimeMillis(),
        ): DismissedPushAlert = DismissedPushAlert(
            id = dismiss.id,
            room = dismiss.room,
            node = dismiss.node,
            dismissedAt = DeliveredPushAlert.formatTimestamp(dismissedAtMillis),
        )

        fun fromJson(raw: String): DismissedPushAlert? {
            if (raw.isBlank()) return null
            val obj = runCatching { JSONObject(raw) }.getOrNull() ?: return null
            val id = obj.optNonNullString("id")?.takeIf { it.isNotEmpty() } ?: return null
            val room = obj.optNonNullString("room")?.takeIf { it.isNotEmpty() } ?: return null
            val node = obj.optNonNullString("node")?.takeIf { it.isNotEmpty() } ?: return null
            val dismissedAt = obj.optNonNullString("dismissed_at") ?: return null
            return DismissedPushAlert(
                id = id,
                room = room,
                node = node,
                dismissedAt = dismissedAt,
            )
        }
    }
}

/**
 * Decrypted v1 alert payload (`{"v":1,"agent":{...},"snippet":"..."}`).
 */
data class PushAlertPayload(
    val v: Int,
    val agent: PushAlertAgent,
    val snippet: String? = null,
)

/**
 * Agent metadata inside a decrypted v1 alert payload (`{"v":1,"agent":{...}}`).
 */
data class PushAlertAgent(
    val tab: String,
    val title: String? = null,
    val app: String? = null,
    val workspace: String? = null,
    val workspaceLabel: String? = null,
    val cwd: String? = null,
    val cwdLabel: String? = null,
    val state: String,
    val kind: String? = null,
    val msg: String? = null,
    val since: String? = null,
)

/**
 * Rendered notification presentation and deep-link target derived from a
 * verified, decrypted alert envelope.
 */
data class PushAlertPresentation(
    val title: String,
    val subtitle: String,
    val body: String,
    val threadIdentifier: String,
    val target: Map<String, String>,
    val agent: PushAlertAgent,
    val snippet: String? = null,
)

/**
 * Decrypted push alert persisted into the encrypted local inbox queue for the
 * Flutter app to drain into its persistent Inbox on launch or foreground resume.
 */
data class DeliveredPushAlert(
    val id: String,
    val room: String,
    val node: String,
    val tab: String,
    val state: String,
    val kind: String? = null,
    val title: String = "",
    val app: String = "",
    val workspace: String = "",
    val workspaceLabel: String = "",
    val cwd: String = "",
    val cwdLabel: String = "",
    val msg: String = "",
    val snippet: String = "",
    val since: String = "",
    val receivedAt: String,
) {
    fun toJson(): String {
        val obj = JSONObject()
            .put("id", id)
            .put("room", room)
            .put("node", node)
            .put("tab", tab)
            .put("state", state)
            .put("title", title)
            .put("app", app)
            .put("workspace", workspace)
            .put("workspace_label", workspaceLabel)
            .put("cwd", cwd)
            .put("cwd_label", cwdLabel)
            .put("msg", msg)
            .put("snippet", snippet)
            .put("since", since)
            .put("received_at", receivedAt)
        if (!kind.isNullOrEmpty()) {
            obj.put("kind", kind)
        }
        return obj.toString()
    }

    companion object {
        fun from(
            envelope: PushAlertEnvelope,
            agent: PushAlertAgent,
            snippet: String = "",
            receivedAtMillis: Long = System.currentTimeMillis(),
        ): DeliveredPushAlert = DeliveredPushAlert(
            id = envelope.id,
            room = envelope.room,
            node = envelope.node,
            tab = agent.tab,
            state = agent.state,
            kind = agent.kind,
            title = agent.title ?: "",
            app = agent.app ?: "",
            workspace = agent.workspace ?: "",
            workspaceLabel = agent.workspaceLabel ?: "",
            cwd = agent.cwd ?: "",
            cwdLabel = agent.cwdLabel ?: "",
            msg = agent.msg ?: "",
            snippet = snippet,
            since = agent.since ?: "",
            receivedAt = formatTimestamp(receivedAtMillis),
        )

        fun fromJson(json: String): DeliveredPushAlert? {
            if (json.isBlank()) return null
            val obj = runCatching { JSONObject(json) }.getOrNull() ?: return null
            val id = obj.optNonNullString("id") ?: return null
            val room = obj.optNonNullString("room") ?: return null
            val node = obj.optNonNullString("node") ?: return null
            val tab = obj.optNonNullString("tab") ?: return null
            val state = obj.optNonNullString("state") ?: return null
            val receivedAt = obj.optNonNullString("received_at") ?: return null
            return DeliveredPushAlert(
                id = id,
                room = room,
                node = node,
                tab = tab,
                state = state,
                kind = obj.optNonNullString("kind"),
                title = obj.optNonNullString("title") ?: "",
                app = obj.optNonNullString("app") ?: "",
                workspace = obj.optNonNullString("workspace") ?: "",
                workspaceLabel = obj.optNonNullString("workspace_label") ?: "",
                cwd = obj.optNonNullString("cwd") ?: "",
                cwdLabel = obj.optNonNullString("cwd_label") ?: "",
                msg = obj.optNonNullString("msg") ?: "",
                snippet = obj.optNonNullString("snippet") ?: "",
                since = obj.optNonNullString("since") ?: "",
                receivedAt = receivedAt,
            )
        }

        fun formatTimestamp(epochMillis: Long = System.currentTimeMillis()): String {
            val fmt = SimpleDateFormat("yyyy-MM-dd'T'HH:mm:ss.SSS'Z'", Locale.US)
            fmt.timeZone = TimeZone.getTimeZone("UTC")
            return fmt.format(Date(epochMillis))
        }

        private val ISO_TIMESTAMP_REGEX = Regex(
            """^(\d{4})-(\d{2})-(\d{2})T(\d{2}):(\d{2}):(\d{2})(?:\.(\d+))?(Z|[+-]\d{2}:\d{2})$"""
        )

        fun parseTimestampMillis(value: String): Long? {
            val m = ISO_TIMESTAMP_REGEX.matchEntire(value.trim()) ?: return null
            return try {
                val year = m.groupValues[1].toInt()
                val month = m.groupValues[2].toInt()
                val day = m.groupValues[3].toInt()
                val hour = m.groupValues[4].toInt()
                val minute = m.groupValues[5].toInt()
                val second = m.groupValues[6].toInt()
                val fracRaw = m.groupValues[7]
                val millis = if (fracRaw.isEmpty()) {
                    0
                } else {
                    val normalized = fracRaw.padEnd(3, '0').substring(0, 3)
                    normalized.toInt()
                }
                val tzRaw = m.groupValues[8]
                val offsetMillis = if (tzRaw == "Z") {
                    0L
                } else {
                    val sign = if (tzRaw[0] == '-') -1L else 1L
                    val tzH = tzRaw.substring(1, 3).toInt()
                    val tzM = tzRaw.substring(4, 6).toInt()
                    sign * ((tzH * 60L + tzM) * 60_000L)
                }

                val cal = GregorianCalendar(TimeZone.getTimeZone("UTC"), Locale.US).apply {
                    isLenient = false
                    clear()
                    set(year, month - 1, day, hour, minute, second)
                    set(Calendar.MILLISECOND, millis)
                }
                cal.timeInMillis - offsetMillis
            } catch (_: Exception) {
                null
            }
        }
    }
}

internal fun JSONObject.optNonNullString(key: String): String? {
    if (!has(key) || isNull(key)) return null
    return get(key) as? String
}

internal fun nonEmpty(value: String?): String? =
    if (value.isNullOrEmpty()) null else value

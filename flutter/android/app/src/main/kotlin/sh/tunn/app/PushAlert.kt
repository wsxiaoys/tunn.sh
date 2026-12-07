package sh.tunn.app

import org.bouncycastle.crypto.digests.SHA256Digest
import org.bouncycastle.crypto.generators.HKDFBytesGenerator
import org.bouncycastle.crypto.modes.ChaCha20Poly1305
import org.bouncycastle.crypto.params.AEADParameters
import org.bouncycastle.crypto.params.Ed25519PublicKeyParameters
import org.bouncycastle.crypto.params.HKDFParameters
import org.bouncycastle.crypto.params.KeyParameter
import org.bouncycastle.crypto.signers.Ed25519Signer
import org.bouncycastle.math.ec.rfc7748.X25519
import org.bouncycastle.util.encoders.Base64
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
 *   `SHA512(ed25519_seed)[0..<32]`. BouncyCastle's `X25519` clamps internally,
 *   matching Go's `curve25519.X25519` and Apple CryptoKit.
 * - `room_id`: the paired room identifier; alerts for any other room are
 *   rejected.
 * - `nodes`: map of `nodeName -> 32-byte Ed25519 host public key (lowercase hex)`.
 */
data class SharedPushKeychain(
    val x25519Priv: String,
    val roomId: String,
    val nodes: Map<String, String>,
) {
    fun encode(): String {
        val nodesObj = JSONObject()
        for ((k, v) in nodes) {
            nodesObj.put(k, v)
        }
        return JSONObject()
            .put("x25519_priv", x25519Priv)
            .put("room_id", roomId)
            .put("nodes", nodesObj)
            .toString()
    }

    fun encodeBytes(): ByteArray = encode().toByteArray(Charsets.UTF_8)

    companion object {
        fun decode(json: String): SharedPushKeychain? {
            if (json.isBlank()) return null
            val obj = runCatching { JSONObject(json) }.getOrNull() ?: return null
            val x25519Priv = obj.optNonNullString("x25519_priv") ?: return null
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
            )
        }

        fun decode(bytes: ByteArray): SharedPushKeychain? {
            if (bytes.isEmpty()) return null
            return decode(String(bytes, Charsets.UTF_8))
        }

        /**
         * Accepts the shared-keychain blob in any of the shapes a Dart caller
         * may send and returns canonical snake_case UTF-8 JSON bytes:
         * - a canonical JSON string (`{"x25519_priv": ..., "room_id": ..., "nodes": {...}}`),
         * - raw UTF-8 JSON `ByteArray`,
         * - a `{"blob": "..."}` wrapper map,
         * - a positional 3-element list `[x25519Priv, roomId, nodes]`,
         * - a map with camelCase (`x25519Priv` / `roomId`) or snake_case
         *   (`x25519_priv` / `room_id`) keys.
         */
        fun normalizeKeychainBlob(raw: Any?): ByteArray? {
            return when (raw) {
                null -> null
                is String -> normalizeJsonString(raw)
                is ByteArray -> {
                    if (raw.isEmpty()) null else normalizeJsonString(String(raw, Charsets.UTF_8))
                }
                is List<*> -> {
                    if (raw.size != 3) return null
                    val x25519Priv = raw[0] as? String ?: return null
                    val roomId = raw[1] as? String ?: return null
                    val rawNodes = raw[2] as? Map<*, *> ?: return null
                    val nodes = LinkedHashMap<String, String>()
                    for ((k, v) in rawNodes) {
                        val ks = k as? String ?: return null
                        val vs = v as? String ?: return null
                        nodes[ks] = vs
                    }
                    SharedPushKeychain(x25519Priv, roomId, nodes).encodeBytes()
                }
                is Map<*, *> -> {
                    val blob = raw["blob"]
                    if (blob is String) {
                        return normalizeJsonString(blob)
                    }
                    val normalized = LinkedHashMap<String, Any?>()
                    for ((k, v) in raw) {
                        val key = k as? String ?: return null
                        when (key) {
                            "x25519Priv" -> normalized["x25519_priv"] = v
                            "roomId" -> normalized["room_id"] = v
                            else -> normalized[key] = v
                        }
                    }
                    if (normalized.isEmpty()) return null
                    val obj = runCatching { mapToJsonObject(normalized) }.getOrNull() ?: return null
                    obj.toString().toByteArray(Charsets.UTF_8)
                }
                else -> null
            }
        }

        private fun normalizeJsonString(raw: String): ByteArray? {
            if (raw.isBlank()) return null
            val obj = runCatching { JSONObject(raw) }.getOrNull() ?: return null
            if (obj.has("x25519Priv") && !obj.has("x25519_priv")) {
                obj.put("x25519_priv", obj.remove("x25519Priv"))
            }
            if (obj.has("roomId") && !obj.has("room_id")) {
                obj.put("room_id", obj.remove("roomId"))
            }
            return obj.toString().toByteArray(Charsets.UTF_8)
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
    fun toWireMap(): Map<String, Any> = linkedMapOf(
        "id" to id,
        "room" to room,
        "node" to node,
        "dismissed_at" to dismissedAt,
    )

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
    fun toWireMap(): Map<String, Any> {
        val map = LinkedHashMap<String, Any>(16)
        map["id"] = id
        map["room"] = room
        map["node"] = node
        map["tab"] = tab
        map["state"] = state
        map["title"] = title
        map["app"] = app
        map["workspace"] = workspace
        map["workspace_label"] = workspaceLabel
        map["cwd"] = cwd
        map["cwd_label"] = cwdLabel
        map["msg"] = msg
        map["snippet"] = snippet
        map["since"] = since
        map["received_at"] = receivedAt
        if (!kind.isNullOrEmpty()) {
            map["kind"] = kind
        }
        return map
    }

    fun toJson(): String {
        val obj = JSONObject()
        for ((k, v) in toWireMap()) {
            obj.put(k, v)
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

private const val ALERT_DOMAIN_PREFIX = "tunn-alert-v1:"
private const val ALERT_DISMISS_DOMAIN_PREFIX = "tunn-alert-dismiss-v1:"
private const val MAX_ALERT_ID_BYTES = 64
private val ALERT_DEK_INFO = "tunn-alert-dek-v1".toByteArray(Charsets.UTF_8)
private const val WRAPPED_DEK_BYTE_LENGTH = 32 + 12 + 32 + 16 // ephPub(32) || nonce(12) || dek(32) || tag(16)

/**
 * Verifies a host-signed silent alert dismissal against the paired room and
 * pinned node Ed25519 public key stored in [keychain].
 */
fun verifyAlertDismiss(
    dismiss: PushAlertDismiss,
    keychain: SharedPushKeychain,
): Boolean {
    if (dismiss.v != 1 ||
        dismiss.action != "dismiss" ||
        dismiss.room.isEmpty() ||
        dismiss.node.isEmpty() ||
        dismiss.id.isEmpty() ||
        dismiss.id.toByteArray(Charsets.UTF_8).size > MAX_ALERT_ID_BYTES ||
        dismiss.sig.isEmpty()
    ) {
        return false
    }
    if (dismiss.room != keychain.roomId) return false
    val hostPubHex = keychain.nodes[dismiss.node] ?: return false
    val hostPubBytes = hexDecode(hostPubHex, expectedBytes = 32) ?: return false
    val hostPubKey = runCatching { Ed25519PublicKeyParameters(hostPubBytes, 0) }.getOrNull()
        ?: return false
    val sigBytes = decodeBase64(dismiss.sig) ?: return false
    if (sigBytes.size != 64) return false

    val sigMsg = "$ALERT_DISMISS_DOMAIN_PREFIX${dismiss.room}:${dismiss.id}"
        .toByteArray(Charsets.UTF_8)
    val verifier = Ed25519Signer()
    verifier.init(false, hostPubKey)
    verifier.update(sigMsg, 0, sigMsg.size)
    return verifier.verifySignature(sigBytes)
}

/**
 * Returns `true` if a delivered system notification carrying [notifId],
 * [notifRoom], and [notifNode] matches [dismiss].
 */
fun deliveredNotificationMatchesDismiss(
    notifId: String?,
    notifRoom: String?,
    notifNode: String?,
    dismiss: PushAlertDismiss,
): Boolean {
    val id = nonEmpty(notifId) ?: return false
    if (id != dismiss.id) return false
    val room = nonEmpty(notifRoom)
    if (room != null && room != dismiss.room) return false
    val node = nonEmpty(notifNode)
    if (node != null && node != dismiss.node) return false
    return true
}

/**
 * Returns `true` if a delivered system notification should be removed during
 * room reconciliation: it belongs to [roomId] and one of [onlineNodes], and
 * its alert ID is no longer in [activeAlertIds].
 */
fun deliveredNotificationShouldRemoveForRoomReconcile(
    notifId: String?,
    notifRoom: String?,
    notifNode: String?,
    roomId: String,
    onlineNodes: Set<String>,
    activeAlertIds: Set<String>,
): Boolean {
    if (roomId.isEmpty()) return false
    val room = nonEmpty(notifRoom) ?: return false
    if (room != roomId) return false
    val node = nonEmpty(notifNode) ?: return false
    if (!onlineNodes.contains(node)) return false
    val alertId = nonEmpty(notifId) ?: return false
    return !activeAlertIds.contains(alertId)
}

/**
 * Verifies and decrypts [envelope] using the keys in [keychain].
 *
 * Returns `null` on any room mismatch, unknown node, signature failure,
 * decryption failure, or malformed plaintext. Callers must fall back to a
 * generic notification whenever this returns `null`.
 */
fun openAlert(
    envelope: PushAlertEnvelope,
    keychain: SharedPushKeychain,
): PushAlertPresentation? {
    if (envelope.room.isEmpty() ||
        envelope.node.isEmpty() ||
        envelope.id.isEmpty() ||
        envelope.ct.isEmpty() ||
        envelope.sig.isEmpty() ||
        envelope.keys.isEmpty()
    ) {
        return null
    }

    // 1. Bind envelope to the paired room and a pinned 32-byte host Ed25519 key.
    if (envelope.room != keychain.roomId) return null
    val hostPubHex = keychain.nodes[envelope.node] ?: return null
    val hostPubBytes = hexDecode(hostPubHex, expectedBytes = 32) ?: return null
    val hostPubKey = runCatching { Ed25519PublicKeyParameters(hostPubBytes, 0) }.getOrNull()
        ?: return null

    // 2. Verify host Ed25519 signature over "tunn-alert-v1:<room>:<id>:<ct>"
    //    (note: `ct` is the base64 string, not raw bytes).
    val sigBytes = decodeBase64(envelope.sig) ?: return null
    if (sigBytes.size != 64) return null
    val sigMsg = "$ALERT_DOMAIN_PREFIX${envelope.room}:${envelope.id}:${envelope.ct}"
        .toByteArray(Charsets.UTF_8)
    val verifier = Ed25519Signer()
    verifier.init(false, hostPubKey)
    verifier.update(sigMsg, 0, sigMsg.size)
    if (!verifier.verifySignature(sigBytes)) {
        return null
    }

    // 3. Load this device's unclamped X25519 private scalar and derive its public key.
    val scalarBytes = hexDecode(keychain.x25519Priv, expectedBytes = 32) ?: return null
    val recipXPub = ByteArray(32)
    X25519.scalarMultBase(scalarBytes, 0, recipXPub, 0)

    // 4. Unwrap the 32-byte DEK from whichever recipient entry matches this device.
    var unwrappedDek: ByteArray? = null
    for (wrappedB64 in envelope.keys) {
        val wrapped = decodeBase64(wrappedB64) ?: continue
        if (wrapped.size != WRAPPED_DEK_BYTE_LENGTH) continue

        val ephPubBytes = wrapped.copyOfRange(0, 32)
        val shared = ByteArray(32)
        val ok = X25519.calculateAgreement(scalarBytes, 0, ephPubBytes, 0, shared, 0)
        if (!ok || isAllZero(shared)) continue

        val salt = ByteArray(64)
        System.arraycopy(ephPubBytes, 0, salt, 0, 32)
        System.arraycopy(recipXPub, 0, salt, 32, 32)

        val hkdf = HKDFBytesGenerator(SHA256Digest())
        hkdf.init(HKDFParameters(shared, salt, ALERT_DEK_INFO))
        val wrapKey = ByteArray(32)
        hkdf.generateBytes(wrapKey, 0, 32)

        val wrapNonce = wrapped.copyOfRange(32, 44)
        val wrapCtAndTag = wrapped.copyOfRange(44, WRAPPED_DEK_BYTE_LENGTH)
        val dekBytes = chacha20Poly1305Open(
            key = wrapKey,
            nonce = wrapNonce,
            ciphertextWithTag = wrapCtAndTag,
            aad = ByteArray(0),
        ) ?: continue
        if (dekBytes.size != 32) continue

        unwrappedDek = dekBytes
        break
    }
    val dek = unwrappedDek ?: return null

    // 5. Open payload ciphertext with DEK and AAD "tunn-alert-v1:<room>:<id>".
    val ctBytes = decodeBase64(envelope.ct) ?: return null
    if (ctBytes.size < 12 + 16) return null
    val ctNonce = ctBytes.copyOfRange(0, 12)
    val ctAndTag = ctBytes.copyOfRange(12, ctBytes.size)
    val aad = "$ALERT_DOMAIN_PREFIX${envelope.room}:${envelope.id}".toByteArray(Charsets.UTF_8)
    val plainBytes = chacha20Poly1305Open(
        key = dek,
        nonce = ctNonce,
        ciphertextWithTag = ctAndTag,
        aad = aad,
    ) ?: return null

    // 6. Decode and validate v1 payload.
    val payloadObj = runCatching { JSONObject(String(plainBytes, Charsets.UTF_8)) }.getOrNull()
        ?: return null
    if (!payloadObj.has("v") || payloadObj.isNull("v")) return null
    val rawVersion = payloadObj.get("v")
    if (rawVersion !is Number || rawVersion.toInt() != 1 || rawVersion.toDouble() != 1.0) {
        return null
    }
    val agentObj = payloadObj.optJSONObject("agent") ?: return null
    val tab = agentObj.optNonNullString("tab")?.takeIf { it.isNotEmpty() } ?: return null
    val state = agentObj.optNonNullString("state")?.takeIf { it.isNotEmpty() } ?: return null

    val agent = PushAlertAgent(
        tab = tab,
        title = agentObj.optNonNullString("title"),
        app = agentObj.optNonNullString("app"),
        workspace = agentObj.optNonNullString("workspace"),
        workspaceLabel = agentObj.optNonNullString("workspace_label"),
        cwd = agentObj.optNonNullString("cwd"),
        cwdLabel = agentObj.optNonNullString("cwd_label"),
        state = state,
        kind = agentObj.optNonNullString("kind"),
        msg = agentObj.optNonNullString("msg"),
        since = agentObj.optNonNullString("since"),
    )

    val payload = PushAlertPayload(
        v = 1,
        agent = agent,
        snippet = nonEmpty(payloadObj.optNonNullString("snippet")),
    )

    val title = if (!agent.app.isNullOrEmpty()) {
        "${envelope.node} · ${agent.app}"
    } else {
        envelope.node
    }

    val subtitle = when (agent.kind) {
        "permission" -> "Permission required"
        "question" -> "Question"
        "auth" -> "Auth required"
        else -> if (agent.state == "error") "Error" else "Needs attention"
    }

    val snippet = nonEmpty(payload.snippet?.trim())

    val body = if (snippet != null) {
        val msg = nonEmpty(agent.msg)
        if (msg != null) {
            if (snippet.contains(msg, ignoreCase = true)) {
                snippet
            } else {
                "$msg\n$snippet"
            }
        } else {
            snippet
        }
    } else {
        nonEmpty(agent.msg)
            ?: nonEmpty(agent.title)
            ?: nonEmpty(agent.workspace)
            ?: ""
    }

    val threadIdentifier = "${envelope.node}:${agent.tab}"
    val target = linkedMapOf(
        "id" to envelope.id,
        "node" to envelope.node,
        "tab" to agent.tab,
        "state" to agent.state,
        "since" to (agent.since ?: ""),
    )
    if (snippet != null) {
        target["snippet"] = snippet
    }

    return PushAlertPresentation(
        title = title,
        subtitle = subtitle,
        body = body,
        threadIdentifier = threadIdentifier,
        target = target,
        agent = agent,
        snippet = snippet,
    )
}

private fun chacha20Poly1305Open(
    key: ByteArray,
    nonce: ByteArray,
    ciphertextWithTag: ByteArray,
    aad: ByteArray,
): ByteArray? {
    if (key.size != 32 || nonce.size != 12 || ciphertextWithTag.size < 16) return null
    return try {
        val cipher = ChaCha20Poly1305()
        val params = AEADParameters(KeyParameter(key), 128, nonce, aad)
        cipher.init(false, params)
        val out = ByteArray(cipher.getOutputSize(ciphertextWithTag.size))
        var len = cipher.processBytes(ciphertextWithTag, 0, ciphertextWithTag.size, out, 0)
        len += cipher.doFinal(out, len)
        if (len == out.size) out else out.copyOf(len)
    } catch (_: Exception) {
        null
    }
}

private fun isAllZero(bytes: ByteArray): Boolean {
    var acc = 0
    for (b in bytes) {
        acc = acc or (b.toInt() and 0xff)
    }
    return acc == 0
}

private fun decodeBase64(value: String): ByteArray? {
    if (value.isEmpty()) return null
    return runCatching { Base64.decode(value) }.getOrNull()
}

private fun nonEmpty(value: String?): String? =
    if (value.isNullOrEmpty()) null else value

fun hexDecode(hex: String, expectedBytes: Int): ByteArray? {
    if (hex.length != expectedBytes * 2) return null
    val out = ByteArray(expectedBytes)
    var i = 0
    var o = 0
    while (i < hex.length) {
        val hi = hexNibble(hex[i]) ?: return null
        val lo = hexNibble(hex[i + 1]) ?: return null
        out[o] = ((hi shl 4) or lo).toByte()
        i += 2
        o += 1
    }
    return out
}

private fun hexNibble(ch: Char): Int? = when (ch) {
    in '0'..'9' -> ch.code - '0'.code
    in 'a'..'f' -> ch.code - 'a'.code + 10
    in 'A'..'F' -> ch.code - 'A'.code + 10
    else -> null
}

private fun JSONObject.optNonNullString(key: String): String? {
    if (!has(key) || isNull(key)) return null
    return get(key) as? String
}

private fun mapToJsonObject(map: Map<String, Any?>): JSONObject {
    val obj = JSONObject()
    for ((k, v) in map) {
        obj.put(k, toJsonValue(v))
    }
    return obj
}

private fun toJsonValue(value: Any?): Any? = when (value) {
    null -> JSONObject.NULL
    is String, is Boolean, is Int, is Long, is Double, is Float -> value
    is JSONObject, is JSONArray -> value
    is Map<*, *> -> {
        val nested = JSONObject()
        for ((k, v) in value) {
            val ks = k as? String ?: throw IllegalArgumentException("Non-string JSON map key")
            nested.put(ks, toJsonValue(v))
        }
        nested
    }
    is Iterable<*> -> {
        val arr = JSONArray()
        for (item in value) {
            arr.put(toJsonValue(item))
        }
        arr
    }
    else -> throw IllegalArgumentException("Unsupported JSON value type: ${value::class.java}")
}

/**
 * Desensitized room-level agent count summary carried by an FCM `live_summary`
 * data-only push (`tunn_v=1`, `tunn_kind=live_summary`,
 * `tunn_event=update|end`).
 */
data class PushLiveSummary(
    val working: Int,
    val blocked: Int,
    val error: Int,
    val done: Int,
    val isEnd: Boolean,
    val timestamp: Long? = null,
) {
    companion object {
        fun fromFcmData(data: Map<String, String>): PushLiveSummary? {
            if (data.isEmpty()) return null
            if (data["tunn_v"] != "1") return null
            if (data["tunn_kind"] != "live_summary") return null

            val isEnd = when (data["tunn_event"]) {
                "update" -> false
                "end" -> true
                else -> return null
            }

            val working = parseNonNegativeInt(data["tunn_working"], required = true) ?: return null
            val blocked = parseNonNegativeInt(data["tunn_blocked"], required = true) ?: return null
            val error = parseNonNegativeInt(data["tunn_error"], required = true) ?: return null
            val done = parseNonNegativeInt(data["tunn_done"], required = false) ?: return null

            val rawTs = data["tunn_ts"]
            val timestamp = if (rawTs.isNullOrEmpty()) {
                null
            } else {
                val parsed = rawTs.toLongOrNull() ?: return null
                if (parsed < 0L) return null
                parsed
            }

            return PushLiveSummary(
                working = working,
                blocked = blocked,
                error = error,
                done = done,
                isEnd = isEnd,
                timestamp = timestamp,
            )
        }

        private fun parseNonNegativeInt(raw: String?, required: Boolean): Int? {
            if (raw == null || raw.isEmpty()) {
                return if (required) null else 0
            }
            for (ch in raw) {
                if (ch !in '0'..'9') return null
            }
            val parsed = raw.toIntOrNull() ?: return null
            return if (parsed >= 0) parsed else null
        }
    }
}

/**
 * Rendered Option A copy for the Android ongoing Live Status notification.
 */
data class LiveSummaryPresentation(
    val title: String,
    val text: String,
    val ongoing: Boolean,
)

fun formatLiveSummaryNotification(
    working: Int,
    blocked: Int,
    error: Int,
    done: Int,
    isEnd: Boolean,
): LiveSummaryPresentation {
    val w = maxOf(0, working)
    val b = maxOf(0, blocked)
    val e = maxOf(0, error)
    if (isEnd || (w + b + e == 0)) {
        return LiveSummaryPresentation(
            title = "All done",
            text = "No active agents",
            ongoing = false,
        )
    }

    if (e > 0) {
        val parts = ArrayList<String>(3)
        parts.add("$e error")
        if (b > 0) parts.add("$b blocked")
        if (w > 0) parts.add("$w working")
        return LiveSummaryPresentation(
            title = parts.joinToString(" · "),
            text = "Attention required · Tap for Inbox",
            ongoing = true,
        )
    }

    if (b > 0) {
        val parts = ArrayList<String>(2)
        parts.add("$b blocked")
        if (w > 0) parts.add("$w working")
        return LiveSummaryPresentation(
            title = parts.joinToString(" · "),
            text = "Input needed · Tap to open Inbox",
            ongoing = true,
        )
    }

    return LiveSummaryPresentation(
        title = "$w working",
        text = "Agents running · Tap for Inbox",
        ongoing = true,
    )
}

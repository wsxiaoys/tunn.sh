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
import org.json.JSONObject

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
 * Pure presentation formatter shared across [openAlert] and cross-platform
 * behavioral vector tests (mirrors Swift `buildPushAlertPresentation`).
 */
fun buildPushAlertPresentation(
    node: String,
    id: String,
    agent: PushAlertAgent,
    snippet: String?,
): PushAlertPresentation {
    val title = if (!agent.app.isNullOrEmpty()) {
        "$node · ${agent.app}"
    } else {
        node
    }

    val subtitle = when (agent.kind) {
        "permission" -> "Permission required"
        "question" -> "Question"
        "auth" -> "Auth required"
        else -> if (agent.state == "error") "Error" else "Needs attention"
    }

    val trimmedSnippet = nonEmpty(snippet?.trim())

    val body = if (trimmedSnippet != null) {
        val msg = nonEmpty(agent.msg)
        if (msg != null) {
            if (trimmedSnippet.contains(msg, ignoreCase = true)) {
                trimmedSnippet
            } else {
                "$msg\n$trimmedSnippet"
            }
        } else {
            trimmedSnippet
        }
    } else {
        nonEmpty(agent.msg)
            ?: nonEmpty(agent.title)
            ?: nonEmpty(agent.workspace)
            ?: ""
    }

    val threadIdentifier = "$node:${agent.tab}"
    val target = linkedMapOf(
        "id" to id,
        "node" to node,
        "tab" to agent.tab,
        "state" to agent.state,
        "since" to (agent.since ?: ""),
    )
    if (trimmedSnippet != null) {
        target["snippet"] = trimmedSnippet
    }

    return PushAlertPresentation(
        title = title,
        subtitle = subtitle,
        body = body,
        threadIdentifier = threadIdentifier,
        target = target,
        agent = agent,
        snippet = trimmedSnippet,
    )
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

    return buildPushAlertPresentation(
        node = envelope.node,
        id = envelope.id,
        agent = payload.agent,
        snippet = payload.snippet,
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

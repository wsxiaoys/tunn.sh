package sh.tunn.app

import org.bouncycastle.crypto.digests.SHA256Digest
import org.bouncycastle.crypto.digests.SHA512Digest
import org.bouncycastle.crypto.generators.HKDFBytesGenerator
import org.bouncycastle.crypto.modes.ChaCha20Poly1305
import org.bouncycastle.crypto.params.AEADParameters
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.crypto.params.HKDFParameters
import org.bouncycastle.crypto.params.KeyParameter
import org.bouncycastle.crypto.signers.Ed25519Signer
import org.bouncycastle.math.ec.rfc7748.X25519
import org.bouncycastle.util.encoders.Base64
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File

class PushAlertTest {

    private fun loadVectors(): JSONObject {
        var dir: File? = File(System.getProperty("user.dir") ?: ".").absoluteFile
        var fixture: File? = null
        while (dir != null) {
            val candidate = File(dir, "testdata/envelopes/vectors.json")
            if (candidate.isFile) {
                fixture = candidate
                break
            }
            dir = dir.parentFile
        }
        assertNotNull(
            "Could not locate testdata/envelopes/vectors.json from user.dir=${System.getProperty("user.dir")}",
            fixture,
        )
        return JSONObject(fixture!!.readText(Charsets.UTF_8))
    }

    private fun makeKeychain(vectors: JSONObject): SharedPushKeychain {
        val identities = vectors.getJSONObject("identities")
        val recipient = identities.getJSONObject("recipient")
        val host = identities.getJSONObject("host")
        val firstValid = vectors.getJSONObject("alert_envelope")
            .getJSONArray("valid")
            .getJSONObject(0)
        return SharedPushKeychain(
            x25519Priv = recipient.getString("x25519_priv_unclamped"),
            roomId = firstValid.getString("room_id"),
            nodes = mapOf(firstValid.getString("node_name") to host.getString("ed25519_pub")),
        )
    }

    private fun hexEncode(bytes: ByteArray): String =
        bytes.joinToString(separator = "") { "%02x".format(it.toInt() and 0xff) }

    private fun sha512(input: ByteArray): ByteArray {
        val digest = SHA512Digest()
        digest.update(input, 0, input.size)
        val out = ByteArray(digest.digestSize)
        digest.doFinal(out, 0)
        return out
    }

    private fun JSONObject.optStringOrNull(key: String): String? =
        if (has(key) && !isNull(key)) getString(key) else null

    @Test
    fun testIdentityDerivationsMatchGoldenFixture() {
        val vectors = loadVectors()
        val identities = vectors.getJSONObject("identities")

        val host = identities.getJSONObject("host")
        val hostSeed = hexDecode(host.getString("seed"), expectedBytes = 32)
        assertNotNull("invalid host seed hex", hostSeed)
        val hostPriv = Ed25519PrivateKeyParameters(hostSeed!!, 0)
        assertEquals(host.getString("ed25519_pub"), hexEncode(hostPriv.generatePublicKey().encoded))

        for (label in listOf("recipient", "other_recipient")) {
            val recip = identities.getJSONObject(label)
            val seed = hexDecode(recip.getString("seed"), expectedBytes = 32)
            assertNotNull("invalid $label seed hex", seed)

            val signingPriv = Ed25519PrivateKeyParameters(seed!!, 0)
            assertEquals(
                "$label ed25519_pub mismatch",
                recip.getString("ed25519_pub"),
                hexEncode(signingPriv.generatePublicKey().encoded),
            )

            val unclamped = sha512(seed).copyOfRange(0, 32)
            assertEquals(
                "$label x25519_priv_unclamped mismatch",
                recip.getString("x25519_priv_unclamped"),
                hexEncode(unclamped),
            )

            val xPub = ByteArray(32)
            X25519.scalarMultBase(unclamped, 0, xPub, 0)
            assertEquals(
                "$label x25519_pub mismatch",
                recip.getString("x25519_pub"),
                hexEncode(xPub),
            )
        }
    }

    @Test
    fun testValidAlertVectorsOpenAndMatchGoldenExpectations() {
        val vectors = loadVectors()
        val keychain = makeKeychain(vectors)
        val valid = vectors.getJSONObject("alert_envelope").getJSONArray("valid")
        assertTrue("expected at least 5 valid vectors", valid.length() >= 5)

        for (i in 0 until valid.length()) {
            val vec = valid.getJSONObject(i)
            val name = vec.getString("name")
            val roomId = vec.getString("room_id")
            val nodeName = vec.getString("node_name")
            val id = vec.getString("id")
            val ct = vec.getString("ct")
            val sig = vec.getString("sig")
            val keysObj = vec.getJSONObject("keys")

            val keyValues = ArrayList<String>()
            val iter = keysObj.keys()
            while (iter.hasNext()) {
                keyValues.add(keysObj.getString(iter.next()))
            }

            val envelope = PushAlertEnvelope(
                room = roomId,
                node = nodeName,
                id = id,
                ct = ct,
                sig = sig,
                keys = keyValues,
            )

            // Verify PushAlertEnvelope.fromJsonObject round-trip with keys map.
            val jsonObj = JSONObject()
                .put("room", roomId)
                .put("node", nodeName)
                .put("id", id)
                .put("ct", ct)
                .put("sig", sig)
                .put("keys", keysObj)
            assertEquals(
                "fromJsonObject failed for $name",
                envelope,
                PushAlertEnvelope.fromJsonObject(jsonObj),
            )

            // Verify PushAlertEnvelope.fromFcmData with single-key flat map.
            val fcmData = mapOf(
                "v" to "1",
                "id" to id,
                "room" to roomId,
                "node" to nodeName,
                "ct" to ct,
                "sig" to sig,
                "key" to keyValues.first(),
            )
            val fromFcm = PushAlertEnvelope.fromFcmData(fcmData)
            assertNotNull("fromFcmData returned null for $name", fromFcm)
            assertEquals("fromFcmData mismatch for $name", envelope, fromFcm)

            val presentation = openAlert(envelope, keychain)
            assertNotNull("openAlert returned nil for valid vector $name", presentation)
            presentation!!

            val expectedPres = vec.getJSONObject("expected_presentation")
            assertEquals(name, expectedPres.getString("title"), presentation.title)
            assertEquals(name, expectedPres.getString("subtitle"), presentation.subtitle)
            assertEquals(name, expectedPres.getString("body"), presentation.body)
            assertEquals(name, expectedPres.getString("thread_id"), presentation.threadIdentifier)

            val expectedAgent = vec.getJSONObject("expected_agent")
            val expectedSnippet = vec.optStringOrNull("expected_snippet")
            assertEquals(name, id, presentation.target["id"])
            assertEquals(name, nodeName, presentation.target["node"])
            assertEquals(name, expectedAgent.getString("tab"), presentation.target["tab"])
            assertEquals(name, expectedAgent.getString("state"), presentation.target["state"])
            assertEquals(name, expectedAgent.optStringOrNull("since") ?: "", presentation.target["since"])
            assertEquals(name, expectedSnippet, presentation.target["snippet"])
            assertEquals(name, expectedSnippet, presentation.snippet)

            assertEquals(name, expectedAgent.getString("tab"), presentation.agent.tab)
            assertEquals(name, expectedAgent.optStringOrNull("title"), presentation.agent.title)
            assertEquals(name, expectedAgent.optStringOrNull("app"), presentation.agent.app)
            assertEquals(name, expectedAgent.optStringOrNull("workspace"), presentation.agent.workspace)
            assertEquals(
                name,
                expectedAgent.optStringOrNull("workspace_label"),
                presentation.agent.workspaceLabel,
            )
            assertEquals(name, expectedAgent.optStringOrNull("cwd"), presentation.agent.cwd)
            assertEquals(name, expectedAgent.optStringOrNull("cwd_label"), presentation.agent.cwdLabel)
            assertEquals(name, expectedAgent.getString("state"), presentation.agent.state)
            assertEquals(name, expectedAgent.optStringOrNull("kind"), presentation.agent.kind)
            assertEquals(name, expectedAgent.optStringOrNull("msg"), presentation.agent.msg)
            assertEquals(name, expectedAgent.optStringOrNull("since"), presentation.agent.since)

            // Also confirm FCM-parsed envelope decrypts identically.
            assertEquals(name, presentation, openAlert(fromFcm!!, keychain))
        }
    }

    @Test
    fun testOpenAlertDeduplicatesMsgAlreadyInSnippet() {
        val vectors = loadVectors()
        val keychain = makeKeychain(vectors)
        val identities = vectors.getJSONObject("identities")
        val hostSeed = hexDecode(identities.getJSONObject("host").getString("seed"), expectedBytes = 32)!!
        val recipXPub = hexDecode(identities.getJSONObject("recipient").getString("x25519_pub"), expectedBytes = 32)!!
        val recipFp = identities.getJSONObject("recipient").getString("fingerprint")

        val firstValid = vectors.getJSONObject("alert_envelope").getJSONArray("valid").getJSONObject(0)
        val room = firstValid.getString("room_id")
        val node = firstValid.getString("node_name")
        val id = "dedup0123456789abcdef0123456789a"
        val snippet = "Approve migration?\n❯ 1. Yes\n2. No"
        val payloadJson =
            """{"v":1,"agent":{"tab":"pane-dedup","title":"db migrate","app":"claude","state":"blocked","kind":"question","msg":"approve migration?","since":"2026-12-04T12:25:00Z"},"snippet":"  Approve migration?\n❯ 1. Yes\n2. No  "}"""

        val dek = ByteArray(32) { (0x50 + it).toByte() }
        val ctNonce = ByteArray(12) { (0x10 + it).toByte() }
        val aad = "tunn-alert-v1:$room:$id".toByteArray(Charsets.UTF_8)
        val ctBody = sealChaCha20Poly1305(dek, ctNonce, payloadJson.toByteArray(Charsets.UTF_8), aad)
        val ct = String(Base64.encode(ctNonce + ctBody), Charsets.US_ASCII)

        val ephPriv = ByteArray(32) { (0x80 + it).toByte() }
        val ephPub = ByteArray(32)
        X25519.scalarMultBase(ephPriv, 0, ephPub, 0)
        val shared = ByteArray(32)
        assertTrue(X25519.calculateAgreement(ephPriv, 0, recipXPub, 0, shared, 0))
        val salt = ephPub + recipXPub
        val hkdf = HKDFBytesGenerator(SHA256Digest())
        hkdf.init(HKDFParameters(shared, salt, "tunn-alert-dek-v1".toByteArray(Charsets.UTF_8)))
        val wrapKey = ByteArray(32)
        hkdf.generateBytes(wrapKey, 0, 32)
        val wrapNonce = ByteArray(12) { (0x20 + it).toByte() }
        val wrappedDekBody = sealChaCha20Poly1305(wrapKey, wrapNonce, dek, ByteArray(0))
        val wrappedRaw = ephPub + wrapNonce + wrappedDekBody

        val hostPriv = Ed25519PrivateKeyParameters(hostSeed, 0)
        val sigMsg = "tunn-alert-v1:$room:$id:$ct".toByteArray(Charsets.UTF_8)
        val signer = Ed25519Signer()
        signer.init(true, hostPriv)
        signer.update(sigMsg, 0, sigMsg.size)
        val sig = String(Base64.encode(signer.generateSignature()), Charsets.US_ASCII)

        val envelope = PushAlertEnvelope(
            room = room,
            node = node,
            id = id,
            ct = ct,
            sig = sig,
            keys = listOf(String(Base64.encode(wrappedRaw), Charsets.US_ASCII)),
        )
        assertTrue(recipFp.isNotEmpty())

        val presentation = openAlert(envelope, keychain)
        assertNotNull(presentation)
        assertEquals(snippet, presentation!!.snippet)
        assertEquals(snippet, presentation.body)
        assertEquals(id, presentation.target["id"])
        assertEquals(snippet, presentation.target["snippet"])
    }

    private fun sealChaCha20Poly1305(
        key: ByteArray,
        nonce: ByteArray,
        plaintext: ByteArray,
        aad: ByteArray,
    ): ByteArray {
        val cipher = ChaCha20Poly1305()
        cipher.init(true, AEADParameters(KeyParameter(key), 128, nonce, aad))
        val out = ByteArray(cipher.getOutputSize(plaintext.size))
        var len = cipher.processBytes(plaintext, 0, plaintext.size, out, 0)
        len += cipher.doFinal(out, len)
        return if (len == out.size) out else out.copyOf(len)
    }

    @Test
    fun testInvalidAlertVectorsRejected() {
        val vectors = loadVectors()
        val keychain = makeKeychain(vectors)
        val invalid = vectors.getJSONObject("alert_envelope").getJSONArray("invalid")
        assertEquals(9, invalid.length())

        for (i in 0 until invalid.length()) {
            val vec = invalid.getJSONObject(i)
            val name = vec.getString("name")
            val reason = vec.getString("reason")
            val keysObj = vec.getJSONObject("keys")
            val keyValues = ArrayList<String>()
            val iter = keysObj.keys()
            while (iter.hasNext()) {
                keyValues.add(keysObj.getString(iter.next()))
            }

            val envelope = PushAlertEnvelope(
                room = vec.getString("room_id"),
                node = vec.getString("node_name"),
                id = vec.getString("id"),
                ct = vec.getString("ct"),
                sig = vec.getString("sig"),
                keys = keyValues,
            )
            assertNull(
                "invalid vector $name ($reason) unexpectedly opened",
                openAlert(envelope, keychain),
            )
        }
    }

    @Test
    fun testDeliveredPushAlertToWireMapAndJsonRoundTrip() {
        val envelope = PushAlertEnvelope(
            room = "hazy-gecko-59",
            node = "workstation-a",
            id = "alert-1",
            ct = "ct",
            sig = "sig",
            keys = listOf("k"),
        )
        val agentWithKind = PushAlertAgent(
            tab = "pane-2",
            title = "db migrate",
            app = "claude",
            workspace = "ws-2",
            workspaceLabel = "backend",
            cwd = "/srv/api",
            cwdLabel = "api",
            state = "blocked",
            kind = "question",
            msg = "Approve migration?",
            since = "2026-12-04T12:05:00Z",
        )
        val receivedAtMillis = 1796385900123L
        val snippet = "❯ 1. Yes\n2. No"
        val delivered = DeliveredPushAlert.from(
            envelope = envelope,
            agent = agentWithKind,
            snippet = snippet,
            receivedAtMillis = receivedAtMillis,
        )
        val wire = delivered.toWireMap()

        assertEquals("alert-1", wire["id"])
        assertEquals("hazy-gecko-59", wire["room"])
        assertEquals("workstation-a", wire["node"])
        assertEquals("pane-2", wire["tab"])
        assertEquals("blocked", wire["state"])
        assertEquals("question", wire["kind"])
        assertEquals("db migrate", wire["title"])
        assertEquals("claude", wire["app"])
        assertEquals("ws-2", wire["workspace"])
        assertEquals("backend", wire["workspace_label"])
        assertEquals("/srv/api", wire["cwd"])
        assertEquals("api", wire["cwd_label"])
        assertEquals("Approve migration?", wire["msg"])
        assertEquals(snippet, wire["snippet"])
        assertEquals("2026-12-04T12:05:00Z", wire["since"])
        assertEquals(DeliveredPushAlert.formatTimestamp(receivedAtMillis), wire["received_at"])
        assertEquals(receivedAtMillis, DeliveredPushAlert.parseTimestampMillis(delivered.receivedAt))

        // JSON persistence round-trip
        val restored = DeliveredPushAlert.fromJson(delivered.toJson())
        assertEquals(delivered, restored)

        // Legacy JSON without snippet defaults to ""
        val legacyJson = JSONObject(delivered.toJson()).apply { remove("snippet") }.toString()
        val legacyRestored = DeliveredPushAlert.fromJson(legacyJson)
        assertNotNull(legacyRestored)
        assertEquals("", legacyRestored!!.snippet)

        // Omitting empty/null kind in wire map
        val agentNoKind = PushAlertAgent(
            tab = "pane-3",
            state = "error",
            kind = null,
        )
        val deliveredNoKind = DeliveredPushAlert.from(
            envelope = envelope,
            agent = agentNoKind,
            receivedAtMillis = receivedAtMillis,
        )
        assertFalse(deliveredNoKind.toWireMap().containsKey("kind"))
        assertEquals("", deliveredNoKind.toWireMap()["snippet"])
        assertEquals(deliveredNoKind, DeliveredPushAlert.fromJson(deliveredNoKind.toJson()))
    }

    @Test
    fun testSharedPushKeychainNormalizeKeychainBlob() {
        val priv = "887af58a36202e05c4c1cfec5bf6c61fad66bca851536004074b31f1b56e4ac9"
        val room = "hazy-gecko-59"
        val nodes = mapOf(
            "workstation-a" to "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"
        )
        val expected = SharedPushKeychain(x25519Priv = priv, roomId = room, nodes = nodes)

        // 1. Canonical snake_case map
        val snakeMap = mapOf("x25519_priv" to priv, "room_id" to room, "nodes" to nodes)
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(snakeMap)?.let { SharedPushKeychain.decode(it) },
        )

        // 2. camelCase map
        val camelMap = mapOf("x25519Priv" to priv, "roomId" to room, "nodes" to nodes)
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(camelMap)?.let { SharedPushKeychain.decode(it) },
        )

        // 3. JSON string
        val jsonStr = expected.encode()
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(jsonStr)?.let { SharedPushKeychain.decode(it) },
        )

        // 4. Raw UTF-8 ByteArray
        val rawBytes = jsonStr.toByteArray(Charsets.UTF_8)
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(rawBytes)?.let { SharedPushKeychain.decode(it) },
        )

        // 5. {"blob": "..."} wrapper map
        val blobMap = mapOf("blob" to jsonStr)
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(blobMap)?.let { SharedPushKeychain.decode(it) },
        )

        // 6. Positional 3-element list [x25519Priv, roomId, nodes]
        val listArg = listOf<Any>(priv, room, nodes)
        assertEquals(
            expected,
            SharedPushKeychain.normalizeKeychainBlob(listArg)?.let { SharedPushKeychain.decode(it) },
        )

        // 7. Invalid inputs return null
        assertNull(SharedPushKeychain.normalizeKeychainBlob(null))
        assertNull(SharedPushKeychain.normalizeKeychainBlob(""))
        assertNull(SharedPushKeychain.normalizeKeychainBlob("not json"))
        assertNull(SharedPushKeychain.normalizeKeychainBlob(ByteArray(0)))
        assertNull(SharedPushKeychain.normalizeKeychainBlob(listOf(priv, room)))
        assertNull(SharedPushKeychain.normalizeKeychainBlob(emptyMap<String, Any>()))
    }

    @Test
    fun testFcmDataParsingEdgeCases() {
        val base = mapOf(
            "v" to "1",
            "id" to "id-1",
            "room" to "room-1",
            "node" to "node-1",
            "ct" to "ct-1",
            "sig" to "sig-1",
            "key" to "wrapped-1",
        )
        assertNotNull(PushAlertEnvelope.fromFcmData(base))

        // Unsupported version rejected
        assertNull(PushAlertEnvelope.fromFcmData(base + ("v" to "2")))

        // Missing required fields rejected
        for (required in listOf("id", "room", "node", "ct", "sig", "key")) {
            assertNull("missing $required should return null", PushAlertEnvelope.fromFcmData(base - required))
        }

        // JSON object keys field supported
        val withKeysMap = (base - "key") + ("keys" to """{"fp1":"w1","fp2":"w2"}""")
        val parsedMap = PushAlertEnvelope.fromFcmData(withKeysMap)
        assertNotNull(parsedMap)
        assertEquals(2, parsedMap!!.keys.size)
        assertTrue(parsedMap.keys.containsAll(listOf("w1", "w2")))
    }

    @Test
    fun testValidAndInvalidAlertDismissGoldenVectors() {
        val vectors = loadVectors()
        val keychain = makeKeychain(vectors)
        val dismissSection = vectors.getJSONObject("alert_dismiss")
        assertEquals("tunn-alert-dismiss-v1:", dismissSection.getString("domain_prefix"))

        val validEnvelopes = vectors.getJSONObject("alert_envelope").getJSONArray("valid")
        val valid = dismissSection.getJSONArray("valid")
        val invalid = dismissSection.getJSONArray("invalid")
        assertEquals(validEnvelopes.length(), valid.length())
        assertEquals(7, invalid.length())

        for (i in 0 until valid.length()) {
            val vec = valid.getJSONObject(i)
            val name = vec.getString("name")
            val roomId = vec.getString("room_id")
            val nodeName = vec.getString("node_name")
            val id = vec.getString("id")
            val sig = vec.getString("sig")

            val dismiss = PushAlertDismiss(
                v = 1,
                action = "dismiss",
                id = id,
                room = roomId,
                node = nodeName,
                sig = sig,
            )
            assertTrue(
                "valid dismiss vector $name failed verification",
                verifyAlertDismiss(dismiss, keychain),
            )

            // Round-trip via fromFcmData (with and without explicit v)
            val fcmData = mapOf(
                "v" to "1",
                "action" to "dismiss",
                "id" to id,
                "room" to roomId,
                "node" to nodeName,
                "sig" to sig,
            )
            assertEquals("fromFcmData failed for $name", dismiss, PushAlertDismiss.fromFcmData(fcmData))
            assertEquals(
                "fromFcmData without v failed for $name",
                dismiss,
                PushAlertDismiss.fromFcmData(fcmData - "v"),
            )

            // Round-trip via fromJsonObject and JSON-encoded tunn field
            val jsonObj = JSONObject()
                .put("v", 1)
                .put("action", "dismiss")
                .put("id", id)
                .put("room", roomId)
                .put("node", nodeName)
                .put("sig", sig)
            assertEquals(
                "fromJsonObject failed for $name",
                dismiss,
                PushAlertDismiss.fromJsonObject(jsonObj),
            )
            assertEquals(
                "fromFcmData(tunn) failed for $name",
                dismiss,
                PushAlertDismiss.fromFcmData(mapOf("tunn" to jsonObj.toString())),
            )
        }

        // Unsupported version rejected in both verification and parsing
        val first = valid.getJSONObject(0)
        val v2 = PushAlertDismiss(
            v = 2,
            action = "dismiss",
            id = first.getString("id"),
            room = first.getString("room_id"),
            node = first.getString("node_name"),
            sig = first.getString("sig"),
        )
        assertFalse(verifyAlertDismiss(v2, keychain))

        val baseFcm = mapOf(
            "v" to "1",
            "action" to "dismiss",
            "id" to first.getString("id"),
            "room" to first.getString("room_id"),
            "node" to first.getString("node_name"),
            "sig" to first.getString("sig"),
        )
        assertNull(PushAlertDismiss.fromFcmData(baseFcm + ("v" to "2")))
        assertNull(PushAlertDismiss.fromFcmData(baseFcm + ("action" to "alert")))
        assertNull(PushAlertDismiss.fromFcmData(emptyMap()))
        for (required in listOf("action", "id", "room", "node", "sig")) {
            assertNull(
                "missing $required should return null",
                PushAlertDismiss.fromFcmData(baseFcm - required),
            )
        }

        for (i in 0 until invalid.length()) {
            val vec = invalid.getJSONObject(i)
            val name = vec.getString("name")
            val reason = vec.getString("reason")
            val dismiss = PushAlertDismiss(
                v = 1,
                action = "dismiss",
                id = vec.getString("id"),
                room = vec.getString("room_id"),
                node = vec.getString("node_name"),
                sig = vec.getString("sig"),
            )
            assertFalse(
                "invalid dismiss vector $name ($reason) unexpectedly verified",
                verifyAlertDismiss(dismiss, keychain),
            )
        }
    }

    @Test
    fun testDismissedPushAlertToWireMapAndJsonRoundTrip() {
        val dismiss = PushAlertDismiss(
            action = "dismiss",
            id = "alert-42",
            room = "hazy-gecko-59",
            node = "workstation-a",
            sig = "c2ln",
        )
        val dismissedAtMillis = 1796385900456L
        val record = DismissedPushAlert.from(dismiss, dismissedAtMillis)
        val wire = record.toWireMap()

        assertEquals("alert-42", wire["id"])
        assertEquals("hazy-gecko-59", wire["room"])
        assertEquals("workstation-a", wire["node"])
        assertEquals(DeliveredPushAlert.formatTimestamp(dismissedAtMillis), wire["dismissed_at"])
        assertEquals(4, wire.size)

        val restored = DismissedPushAlert.fromJson(record.toJson())
        assertEquals(record, restored)

        assertNull(DismissedPushAlert.fromJson(""))
        assertNull(DismissedPushAlert.fromJson("not json"))
        assertNull(DismissedPushAlert.fromJson("""{"id":"","room":"r","node":"n","dismissed_at":"t"}"""))
    }

    @Test
    fun testDeliveredNotificationMatchesDismissAndReconcileHelpers() {
        val dismiss = PushAlertDismiss(
            action = "dismiss",
            id = "alert-id-1",
            room = "hazy-gecko-59",
            node = "workstation-a",
            sig = "c2ln",
        )

        // Exact match (rich or fallback notification with all extras).
        assertTrue(
            deliveredNotificationMatchesDismiss(
                notifId = "alert-id-1",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                dismiss = dismiss,
            )
        )

        // Matching ID when room/node extras are absent.
        assertTrue(
            deliveredNotificationMatchesDismiss(
                notifId = "alert-id-1",
                notifRoom = null,
                notifNode = null,
                dismiss = dismiss,
            )
        )

        // Missing or mismatched ID, room, or node must NOT match.
        assertFalse(
            deliveredNotificationMatchesDismiss(
                notifId = null,
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                dismiss = dismiss,
            )
        )
        assertFalse(
            deliveredNotificationMatchesDismiss(
                notifId = "",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                dismiss = dismiss,
            )
        )
        assertFalse(
            deliveredNotificationMatchesDismiss(
                notifId = "alert-id-2",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                dismiss = dismiss,
            )
        )
        assertFalse(
            deliveredNotificationMatchesDismiss(
                notifId = "alert-id-1",
                notifRoom = "other-room",
                notifNode = "workstation-a",
                dismiss = dismiss,
            )
        )
        assertFalse(
            deliveredNotificationMatchesDismiss(
                notifId = "alert-id-1",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-b",
                dismiss = dismiss,
            )
        )

        // Room reconcile: online resolved -> remove; online active -> keep; offline -> keep; other room -> keep.
        val onlineNodes = setOf("workstation-a")
        val activeIds = setOf("alert-id-new")

        assertTrue(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-old",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-new",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-offline",
                notifRoom = "hazy-gecko-59",
                notifNode = "offline-node",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-other",
                notifRoom = "other-room",
                notifNode = "workstation-a",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = null,
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-old",
                notifRoom = null,
                notifNode = "workstation-a",
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-old",
                notifRoom = "hazy-gecko-59",
                notifNode = null,
                roomId = "hazy-gecko-59",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
        assertFalse(
            deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = "alert-id-old",
                notifRoom = "hazy-gecko-59",
                notifNode = "workstation-a",
                roomId = "",
                onlineNodes = onlineNodes,
                activeAlertIds = activeIds,
            )
        )
    }

    @Test
    fun parsesValidLiveSummaryPayloadsAndRejectsMalformedOnes() {
        val update = PushLiveSummary.fromFcmData(
            mapOf(
                "tunn_v" to "1",
                "tunn_kind" to "live_summary",
                "tunn_event" to "update",
                "tunn_working" to "2",
                "tunn_blocked" to "1",
                "tunn_error" to "0",
                "tunn_done" to "3",
                "tunn_ts" to "1733577600",
            )
        )
        assertEquals(
            PushLiveSummary(
                working = 2,
                blocked = 1,
                error = 0,
                done = 3,
                isEnd = false,
                timestamp = 1733577600L,
            ),
            update,
        )

        val end = PushLiveSummary.fromFcmData(
            mapOf(
                "tunn_v" to "1",
                "tunn_kind" to "live_summary",
                "tunn_event" to "end",
                "tunn_working" to "0",
                "tunn_blocked" to "0",
                "tunn_error" to "0",
                "tunn_done" to "1",
            )
        )
        assertEquals(
            PushLiveSummary(
                working = 0,
                blocked = 0,
                error = 0,
                done = 1,
                isEnd = true,
                timestamp = null,
            ),
            end,
        )

        // Wrong version / kind / event
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "2",
                    "tunn_kind" to "live_summary",
                    "tunn_event" to "update",
                    "tunn_working" to "1",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                )
            )
        )
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "1",
                    "tunn_kind" to "alert",
                    "tunn_event" to "update",
                    "tunn_working" to "1",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                )
            )
        )
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "1",
                    "tunn_kind" to "live_summary",
                    "tunn_event" to "start",
                    "tunn_working" to "1",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                )
            )
        )

        // Negative or non-numeric counts
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "1",
                    "tunn_kind" to "live_summary",
                    "tunn_event" to "update",
                    "tunn_working" to "-1",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                )
            )
        )
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "1",
                    "tunn_kind" to "live_summary",
                    "tunn_event" to "update",
                    "tunn_working" to "abc",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                )
            )
        )
        assertNull(
            PushLiveSummary.fromFcmData(
                mapOf(
                    "tunn_v" to "1",
                    "tunn_kind" to "live_summary",
                    "tunn_event" to "update",
                    "tunn_working" to "1",
                    "tunn_blocked" to "0",
                    "tunn_error" to "0",
                    "tunn_ts" to "-5",
                )
            )
        )
    }

    @Test
    fun formatsOptionALiveSummaryCopyForEveryState() {
        assertEquals(
            LiveSummaryPresentation(
                title = "All done",
                text = "No active agents",
                ongoing = false,
            ),
            formatLiveSummaryNotification(0, 0, 0, 2, isEnd = true),
        )
        assertEquals(
            LiveSummaryPresentation(
                title = "All done",
                text = "No active agents",
                ongoing = false,
            ),
            formatLiveSummaryNotification(0, 0, 0, 0, isEnd = false),
        )
        assertEquals(
            LiveSummaryPresentation(
                title = "1 error · 2 blocked · 3 working",
                text = "Attention required · Tap for Inbox",
                ongoing = true,
            ),
            formatLiveSummaryNotification(3, 2, 1, 0, isEnd = false),
        )
        assertEquals(
            LiveSummaryPresentation(
                title = "1 blocked · 2 working",
                text = "Input needed · Tap to open Inbox",
                ongoing = true,
            ),
            formatLiveSummaryNotification(2, 1, 0, 0, isEnd = false),
        )
        assertEquals(
            LiveSummaryPresentation(
                title = "3 working",
                text = "Agents running · Tap for Inbox",
                ongoing = true,
            ),
            formatLiveSummaryNotification(3, 0, 0, 0, isEnd = false),
        )
    }
}

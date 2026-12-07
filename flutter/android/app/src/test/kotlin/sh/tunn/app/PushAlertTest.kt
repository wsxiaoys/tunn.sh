package sh.tunn.app

import org.bouncycastle.crypto.digests.SHA512Digest
import org.bouncycastle.crypto.params.Ed25519PrivateKeyParameters
import org.bouncycastle.math.ec.rfc7748.X25519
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
        assertTrue("expected at least 3 valid vectors", valid.length() >= 3)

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
            assertEquals(name, nodeName, presentation.target["node"])
            assertEquals(name, expectedAgent.getString("tab"), presentation.target["tab"])
            assertEquals(name, expectedAgent.getString("state"), presentation.target["state"])
            assertEquals(name, expectedAgent.optStringOrNull("since") ?: "", presentation.target["since"])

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
        val delivered = DeliveredPushAlert.from(envelope, agentWithKind, receivedAtMillis)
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
        assertEquals("2026-12-04T12:05:00Z", wire["since"])
        assertEquals(DeliveredPushAlert.formatTimestamp(receivedAtMillis), wire["received_at"])
        assertEquals(receivedAtMillis, DeliveredPushAlert.parseTimestampMillis(delivered.receivedAt))

        // JSON persistence round-trip
        val restored = DeliveredPushAlert.fromJson(delivered.toJson())
        assertEquals(delivered, restored)

        // Omitting empty/null kind in wire map
        val agentNoKind = PushAlertAgent(
            tab = "pane-3",
            state = "error",
            kind = null,
        )
        val deliveredNoKind = DeliveredPushAlert.from(envelope, agentNoKind, receivedAtMillis)
        assertFalse(deliveredNoKind.toWireMap().containsKey("kind"))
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
}

package sh.tunn.app

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class PushAlertTest {

    private fun loadVectors(): JSONObject = loadTestFixture("testdata/envelopes/vectors.json")

    private fun loadBehaviorVectors(): JSONObject =
        loadTestFixture("testdata/envelopes/behavior_vectors.json")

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

    private fun JSONObject.optStringOrNull(key: String): String? =
        if (has(key) && !isNull(key)) getString(key) else null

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
    fun testDeliveredPushAlertJsonRoundTrip() {
        val envelope = PushAlertEnvelope(
            room = "hazy-gecko-59",
            node = "workstation-a",
            id = "alert-1",
            ct = "ct",
            sig = "sig",
            keys = listOf("k"),
        )
        val receivedAtMillis = 1796385900123L
        val delivered = DeliveredPushAlert.from(
            envelope = envelope,
            agent = PushAlertAgent(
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
            ),
            snippet = "❯ 1. Yes\n2. No",
            receivedAtMillis = receivedAtMillis,
        )
        assertEquals(receivedAtMillis, DeliveredPushAlert.parseTimestampMillis(delivered.receivedAt))
        assertEquals(delivered, DeliveredPushAlert.fromJson(delivered.toJson()))

        // Legacy JSON without snippet defaults to "".
        val legacyJson = JSONObject(delivered.toJson()).apply { remove("snippet") }.toString()
        assertEquals("", DeliveredPushAlert.fromJson(legacyJson)!!.snippet)

        // Null kind is omitted from persisted JSON and round-trips cleanly.
        val deliveredNoKind = DeliveredPushAlert.from(
            envelope = envelope,
            agent = PushAlertAgent(tab = "pane-3", state = "error", kind = null),
            receivedAtMillis = receivedAtMillis,
        )
        val noKindJson = JSONObject(deliveredNoKind.toJson())
        assertFalse(noKindJson.has("kind"))
        assertEquals("", noKindJson.getString("snippet"))
        assertEquals(deliveredNoKind, DeliveredPushAlert.fromJson(deliveredNoKind.toJson()))
    }

    @Test
    fun testSharedPushKeychainEncodeDecodeRoundTrip() {
        val priv = "887af58a36202e05c4c1cfec5bf6c61fad66bca851536004074b31f1b56e4ac9"
        val room = "hazy-gecko-59"
        val nodes = mapOf(
            "workstation-a" to "03a107bff3ce10be1d70dd18e74bc09967e4d6309ba50d5f1ddc8664125531b8"
        )
        val expected = SharedPushKeychain(x25519Priv = priv, roomId = room, nodes = nodes)

        assertEquals(expected, SharedPushKeychain.decode(expected.encode()))
        assertEquals(expected, SharedPushKeychain.decode(expected.encodeBytes()))

        assertNull(SharedPushKeychain.decode(""))
        assertNull(SharedPushKeychain.decode("not json"))
        assertNull(SharedPushKeychain.decode(ByteArray(0)))
        assertNull(SharedPushKeychain.decode("""{"x25519_priv":"$priv","room_id":"$room"}"""))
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
    fun testOpenAlertSkipsP256ProviderForLegacyX25519OnlyEnvelope() {
        val vectors = loadVectors()
        val mixedKeychain = makeKeychain(vectors).copy(hwKeyId = "device-p256")
        val first = vectors.getJSONObject("alert_envelope").getJSONArray("valid").getJSONObject(0)
        val keysObj = first.getJSONObject("keys")
        val keyValues = ArrayList<String>()
        val iter = keysObj.keys()
        while (iter.hasNext()) {
            keyValues.add(keysObj.getString(iter.next()))
        }

        val envelope = PushAlertEnvelope(
            room = first.getString("room_id"),
            node = first.getString("node_name"),
            id = first.getString("id"),
            ct = first.getString("ct"),
            sig = first.getString("sig"),
            keys = keyValues,
        )

        var providerCalls = 0
        val presentation = openAlert(
            envelope = envelope,
            keychain = mixedKeychain,
            p256DecryptorProvider = {
                providerCalls += 1
                null
            },
        )
        assertNotNull("legacy X25519 envelope should open on mixed keychain", presentation)
        assertEquals(
            "p256DecryptorProvider must not be invoked for X25519-only envelope",
            0,
            providerCalls,
        )
        val expectedPres = first.getJSONObject("expected_presentation")
        assertEquals(expectedPres.getString("title"), presentation!!.title)
        assertEquals(expectedPres.getString("subtitle"), presentation.subtitle)
        assertEquals(expectedPres.getString("body"), presentation.body)

        // Envelope with only a non-matching wrapped DEK length also skips P-256 provider.
        val truncatedKeyEnvelope = envelope.copy(keys = listOf("AAAAAAAAAAAAAAAAAAAAAA=="))
        assertNull(
            openAlert(
                envelope = truncatedKeyEnvelope,
                keychain = mixedKeychain,
                p256DecryptorProvider = {
                    providerCalls += 1
                    null
                },
            ),
        )
        assertEquals(0, providerCalls)
    }

    @Test
    fun testDismissFromFcmDataValidatesOuterVersionBeforeTunn() {
        val vectors = loadVectors()
        val first = vectors.getJSONObject("alert_dismiss").getJSONArray("valid").getJSONObject(0)
        val expected = PushAlertDismiss(
            v = 1,
            action = "dismiss",
            id = first.getString("id"),
            room = first.getString("room_id"),
            node = first.getString("node_name"),
            sig = first.getString("sig"),
        )
        val validDismissObj = JSONObject()
            .put("v", 1)
            .put("action", "dismiss")
            .put("id", expected.id)
            .put("room", expected.room)
            .put("node", expected.node)
            .put("sig", expected.sig)
        val validDismissJson = validDismissObj.toString()

        assertNull(
            "outer v=2 must reject even when tunn carries valid v1 dismiss JSON",
            PushAlertDismiss.fromFcmData(mapOf("v" to "2", "tunn" to validDismissJson)),
        )
        assertEquals(
            expected,
            PushAlertDismiss.fromFcmData(mapOf("v" to "1", "tunn" to validDismissJson)),
        )
        assertEquals(
            expected,
            PushAlertDismiss.fromFcmData(mapOf("tunn" to validDismissJson)),
        )

        // Verify shared isOptionalV1 edge cases on fromJsonObject.
        assertEquals(expected, PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", "1")))
        assertEquals(expected, PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).apply { remove("v") }))
        assertEquals(expected, PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", JSONObject.NULL)))
        assertNull(PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", 2)))
        assertNull(PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", 1.5)))
        assertNull(PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", "2")))
        assertNull(PushAlertDismiss.fromJsonObject(JSONObject(validDismissJson).put("v", true)))
    }

    @Test
    fun testDismissedPushAlertJsonRoundTrip() {
        val dismiss = PushAlertDismiss(
            action = "dismiss",
            id = "alert-42",
            room = "hazy-gecko-59",
            node = "workstation-a",
            sig = "c2ln",
        )
        val record = DismissedPushAlert.from(dismiss, 1796385900456L)
        assertEquals(4, JSONObject(record.toJson()).length())
        assertEquals(record, DismissedPushAlert.fromJson(record.toJson()))
        assertNull(DismissedPushAlert.fromJson(""))
        assertNull(DismissedPushAlert.fromJson("not json"))
        assertNull(DismissedPushAlert.fromJson("""{"id":"","room":"r","node":"n","dismissed_at":"t"}"""))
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
    fun formatsLiveSummaryEndEventAsDone() {
        assertEquals(
            LiveSummaryPresentation(
                title = "All done",
                text = "No active agents",
                ongoing = false,
            ),
            formatLiveSummaryNotification(2, 1, 0, 2, isEnd = true),
        )
    }

    @Test
    fun testSharedCrossPlatformBehaviorVectors() {
        val vectors = loadBehaviorVectors()
        assertEquals(1, vectors.getInt("version"))

        // 1. dismiss_matching
        val dismissCases = vectors.getJSONArray("dismiss_matching")
        assertTrue("expected dismiss_matching vectors", dismissCases.length() >= 10)
        for (i in 0 until dismissCases.length()) {
            val c = dismissCases.getJSONObject(i)
            val name = c.getString("name")
            val d = c.getJSONObject("dismiss")
            val dismiss = PushAlertDismiss(
                action = "dismiss",
                id = d.getString("id"),
                room = d.getString("room"),
                node = d.getString("node"),
                sig = "c2ln",
            )
            val actual = deliveredNotificationMatchesDismiss(
                notifId = c.optStringOrNull("notif_id"),
                notifRoom = c.optStringOrNull("notif_room"),
                notifNode = c.optStringOrNull("notif_node"),
                dismiss = dismiss,
            )
            assertEquals("dismiss_matching[$name]", c.getBoolean("expected"), actual)
        }

        // 2. room_reconcile
        val reconcileCases = vectors.getJSONArray("room_reconcile")
        assertTrue("expected room_reconcile vectors", reconcileCases.length() >= 9)
        for (i in 0 until reconcileCases.length()) {
            val c = reconcileCases.getJSONObject(i)
            val name = c.getString("name")
            val onlineArr = c.getJSONArray("online_nodes")
            val onlineNodes = LinkedHashSet<String>()
            for (j in 0 until onlineArr.length()) {
                onlineNodes.add(onlineArr.getString(j))
            }
            val activeArr = c.getJSONArray("active_alert_ids")
            val activeAlertIds = LinkedHashSet<String>()
            for (j in 0 until activeArr.length()) {
                activeAlertIds.add(activeArr.getString(j))
            }
            val actual = deliveredNotificationShouldRemoveForRoomReconcile(
                notifId = c.optStringOrNull("notif_id"),
                notifRoom = c.optStringOrNull("notif_room"),
                notifNode = c.optStringOrNull("notif_node"),
                roomId = c.getString("room_id"),
                onlineNodes = onlineNodes,
                activeAlertIds = activeAlertIds,
            )
            assertEquals("room_reconcile[$name]", c.getBoolean("expected"), actual)
        }

        // 3. alert_presentation
        val presCases = vectors.getJSONArray("alert_presentation")
        assertTrue("expected alert_presentation vectors", presCases.length() >= 7)
        for (i in 0 until presCases.length()) {
            val c = presCases.getJSONObject(i)
            val name = c.getString("name")
            val agentObj = c.getJSONObject("agent")
            val agent = PushAlertAgent(
                tab = agentObj.getString("tab"),
                title = agentObj.optStringOrNull("title"),
                app = agentObj.optStringOrNull("app"),
                workspace = agentObj.optStringOrNull("workspace"),
                state = agentObj.getString("state"),
                kind = agentObj.optStringOrNull("kind"),
                msg = agentObj.optStringOrNull("msg"),
                since = agentObj.optStringOrNull("since"),
            )
            val actual = buildPushAlertPresentation(
                node = c.getString("node"),
                id = c.getString("id"),
                agent = agent,
                snippet = c.optStringOrNull("snippet"),
            )
            val expected = c.getJSONObject("expected")
            assertEquals("alert_presentation[$name].title", expected.getString("title"), actual.title)
            assertEquals("alert_presentation[$name].subtitle", expected.getString("subtitle"), actual.subtitle)
            assertEquals("alert_presentation[$name].body", expected.getString("body"), actual.body)
            assertEquals("alert_presentation[$name].thread_id", expected.getString("thread_id"), actual.threadIdentifier)
            assertEquals("alert_presentation[$name].snippet", expected.optStringOrNull("snippet"), actual.snippet)

            val expectedTargetObj = expected.getJSONObject("target")
            val expectedTarget = LinkedHashMap<String, String>()
            val keys = expectedTargetObj.keys()
            while (keys.hasNext()) {
                val k = keys.next()
                expectedTarget[k] = expectedTargetObj.getString(k)
            }
            assertEquals("alert_presentation[$name].target", expectedTarget, actual.target)
        }

        // 4. live_summary
        val liveCases = vectors.getJSONArray("live_summary")
        assertTrue("expected live_summary vectors", liveCases.length() >= 10)
        for (i in 0 until liveCases.length()) {
            val c = liveCases.getJSONObject(i)
            val name = c.getString("name")
            val actual = formatLiveSummaryNotification(
                working = c.getInt("working"),
                blocked = c.getInt("blocked"),
                error = c.getInt("error"),
                done = c.getInt("done"),
                isEnd = false,
            )
            assertEquals("live_summary[$name].title", c.getString("expected_title"), actual.title)
            assertEquals("live_summary[$name].subtitle", c.getString("expected_subtitle"), actual.text)
            assertEquals("live_summary[$name].ongoing", c.getBoolean("expected_ongoing"), actual.ongoing)
        }
    }
}

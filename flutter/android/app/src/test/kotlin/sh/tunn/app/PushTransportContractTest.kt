package sh.tunn.app

import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.io.File
import java.util.Base64

class PushTransportContractTest {

    private class InMemoryBackend : PushStoreBackend {
        private val values = LinkedHashMap<String, Any>()

        override fun allKeys(): Set<String> = values.keys.toSet()
        override fun allStrings(): Map<String, String> =
            values.entries.mapNotNull { (k, v) -> (v as? String)?.let { k to it } }.toMap()
        override fun getString(key: String): String? = values[key] as? String
        override fun putString(key: String, value: String): Boolean {
            values[key] = value
            return true
        }
        override fun remove(keys: Collection<String>): Boolean {
            keys.forEach { values.remove(it) }
            return true
        }
        override fun getBoolean(key: String, default: Boolean): Boolean =
            (values[key] as? Boolean) ?: default
        override fun putBoolean(key: String, value: Boolean): Boolean {
            values[key] = value
            return true
        }
        override fun getLong(key: String, default: Long): Long =
            (values[key] as? Long) ?: default
        override fun putLong(key: String, value: Long): Boolean {
            values[key] = value
            return true
        }
    }

    private fun newStore(): PushKeyStore = PushKeyStore(
        InMemoryBackend(),
        object : PushStoreCipher {
            override fun encrypt(plaintext: ByteArray): String =
                Base64.getEncoder().encodeToString(plaintext)
            override fun decrypt(encoded: String): DecryptResult =
                DecryptResult.Ok(Base64.getDecoder().decode(encoded))
        },
    )

    private fun loadContractFixture(relativePath: String): JSONObject {
        var dir: File? = File(System.getProperty("user.dir") ?: ".").absoluteFile
        var fixture: File? = null
        while (dir != null) {
            val candidate = File(dir, relativePath)
            if (candidate.isFile) {
                fixture = candidate
                break
            }
            dir = dir.parentFile
        }
        assertNotNull(
            "Could not locate $relativePath from user.dir=${System.getProperty("user.dir")}",
            fixture,
        )
        return JSONObject(fixture!!.readText(Charsets.UTF_8))
    }

    private fun jsonObjectToStringMap(obj: JSONObject): Map<String, String> {
        val out = LinkedHashMap<String, String>()
        val iter = obj.keys()
        while (iter.hasNext()) {
            val key = iter.next()
            out[key] = obj.getString(key)
        }
        return out
    }

    @Test
    fun fcmOuterWireContractMatchesKotlinParsers() {
        val doc = loadContractFixture("testdata/contracts/push_transport.json")
        assertEquals(1, doc.getInt("version"))
        assertEquals("push_transport", doc.getString("contract"))

        val fcm = doc.getJSONObject("fcm")

        // 1. Alert outer FCM envelope
        val alertWire = fcm.getJSONObject("alert").getJSONObject("wire")
        val alertMsg = alertWire.getJSONObject("message")
        assertFalse("FCM alert must be data-only", alertMsg.has("notification"))
        val alertDataObj = alertMsg.getJSONObject("data")
        assertFalse("removed host_ed25519 must not appear in FCM alert data", alertDataObj.has("host_ed25519"))
        val alertData = jsonObjectToStringMap(alertDataObj)

        assertNull("alert data must not parse as live_summary", PushLiveSummary.fromFcmData(alertData))
        assertNull("alert data must not parse as dismiss", PushAlertDismiss.fromFcmData(alertData))
        val parsedAlert = PushAlertEnvelope.fromFcmData(alertData)
        assertNotNull("FCM alert golden wire failed to parse", parsedAlert)
        assertEquals(alertData["id"], parsedAlert!!.id)
        assertEquals(alertData["room"], parsedAlert.room)
        assertEquals(alertData["node"], parsedAlert.node)
        assertEquals(alertData["ct"], parsedAlert.ct)
        assertEquals(alertData["sig"], parsedAlert.sig)
        assertEquals(listOf(alertData["key"]!!), parsedAlert.keys)

        // 2. Dismiss outer FCM envelope
        val dismissWire = fcm.getJSONObject("dismiss").getJSONObject("wire")
        val dismissData = jsonObjectToStringMap(dismissWire.getJSONObject("message").getJSONObject("data"))
        assertNull("dismiss data must not parse as live_summary", PushLiveSummary.fromFcmData(dismissData))
        assertNull("dismiss data must not parse as alert", PushAlertEnvelope.fromFcmData(dismissData))
        val parsedDismiss = PushAlertDismiss.fromFcmData(dismissData)
        assertNotNull("FCM dismiss golden wire failed to parse", parsedDismiss)
        assertEquals("dismiss", parsedDismiss!!.action)
        assertEquals(dismissData["id"], parsedDismiss.id)
        assertEquals(dismissData["room"], parsedDismiss.room)
        assertEquals(dismissData["node"], parsedDismiss.node)
        assertEquals(dismissData["sig"], parsedDismiss.sig)

        // 3. Live summary outer FCM envelopes (start->update, update, end)
        val liveCases = fcm.getJSONArray("live_summary")
        assertEquals(3, liveCases.length())
        val parsedLive = ArrayList<PushLiveSummary>()
        for (i in 0 until liveCases.length()) {
            val row = liveCases.getJSONObject(i)
            val name = row.getString("name")
            val data = jsonObjectToStringMap(row.getJSONObject("wire").getJSONObject("message").getJSONObject("data"))
            assertNull("live_summary/$name must not parse as alert", PushAlertEnvelope.fromFcmData(data))
            assertNull("live_summary/$name must not parse as dismiss", PushAlertDismiss.fromFcmData(data))
            val summary = PushLiveSummary.fromFcmData(data)
            assertNotNull("live_summary/$name failed to parse", summary)
            assertEquals(data["tunn_working"]!!.toInt(), summary!!.working)
            assertEquals(data["tunn_blocked"]!!.toInt(), summary.blocked)
            assertEquals(data["tunn_error"]!!.toInt(), summary.error)
            assertEquals(data["tunn_done"]!!.toInt(), summary.done)
            assertEquals(data["tunn_event"] == "end", summary.isEnd)
            assertEquals(data["tunn_ts"]!!.toLong(), summary.timestamp)
            parsedLive.add(summary)
        }
        assertFalse(parsedLive[0].isEnd)
        assertFalse(parsedLive[1].isEnd)
        assertTrue(parsedLive[2].isEnd)
        assertTrue(parsedLive[0].timestamp!! < parsedLive[1].timestamp!!)
        assertTrue(parsedLive[1].timestamp!! < parsedLive[2].timestamp!!)
    }

    @Test
    fun liveSummaryOrderingIgnoresStaleTimestampsAndAllowsSameOrNewer() {
        val store = newStore()
        store.setLiveActivityEnabled(true)

        val shown = ArrayList<PushLiveSummary>()
        var cancelCount = 0

        fun deliver(
            ts: Long?,
            working: Int,
            event: String = "update",
        ): Boolean {
            val data = LinkedHashMap<String, String>()
            data["tunn_v"] = "1"
            data["tunn_kind"] = "live_summary"
            data["tunn_event"] = event
            data["tunn_working"] = working.toString()
            data["tunn_blocked"] = "0"
            data["tunn_error"] = "0"
            data["tunn_done"] = "0"
            if (ts != null) {
                data["tunn_ts"] = ts.toString()
            }
            return TunnFirebaseMessagingService.handleLiveSummaryMessage(
                data = data,
                store = store,
                show = { shown.add(it) },
                cancel = { cancelCount += 1 },
            )
        }

        // First delivery (ts=200) is applied and persisted.
        assertTrue(deliver(ts = 200L, working = 2))
        assertEquals(1, shown.size)
        assertEquals(2, shown.last().working)
        assertEquals(200L, store.lastLiveSummaryTimestamp())

        // Out-of-order stale delivery (ts=150 < 200) is silently ignored.
        assertTrue(deliver(ts = 150L, working = 9))
        assertEquals(1, shown.size)
        assertEquals(200L, store.lastLiveSummaryTimestamp())

        // Same-second transition (ts=200 == 200, e.g. update -> end) is applied.
        assertTrue(deliver(ts = 200L, working = 0, event = "end"))
        assertEquals(2, shown.size)
        assertTrue(shown.last().isEnd)
        assertEquals(200L, store.lastLiveSummaryTimestamp())

        // Newer delivery (ts=250 > 200) advances watermark and is applied.
        assertTrue(deliver(ts = 250L, working = 3))
        assertEquals(3, shown.size)
        assertEquals(3, shown.last().working)
        assertEquals(250L, store.lastLiveSummaryTimestamp())

        // Delivery with ts=249 (< 250) is ignored.
        assertTrue(deliver(ts = 249L, working = 1))
        assertEquals(3, shown.size)

        // Delivery without tunn_ts is applied without regressing watermark.
        assertTrue(deliver(ts = null, working = 4))
        assertEquals(4, shown.size)
        assertEquals(4, shown.last().working)
        assertEquals(250L, store.lastLiveSummaryTimestamp())

        // Disabling Live Activity cancels notification and resets watermark.
        store.setLiveActivityEnabled(false)
        assertNull(store.lastLiveSummaryTimestamp())
        assertTrue(deliver(ts = 100L, working = 1))
        assertEquals(4, shown.size)
        assertEquals(1, cancelCount)

        // Re-enabling Live Activity accepts a fresh lower timestamp cleanly.
        store.setLiveActivityEnabled(true)
        assertTrue(deliver(ts = 100L, working = 1))
        assertEquals(5, shown.size)
        assertEquals(100L, store.lastLiveSummaryTimestamp())

        // clearSharedPushData resets the watermark for room re-pairing.
        store.clearSharedPushData()
        assertNull(store.lastLiveSummaryTimestamp())

        // Non-live-summary FCM payload returns false.
        assertFalse(
            TunnFirebaseMessagingService.handleLiveSummaryMessage(
                data = mapOf("v" to "1", "id" to "alert-1"),
                store = store,
                show = { shown.add(it) },
                cancel = { cancelCount += 1 },
            )
        )
    }
}

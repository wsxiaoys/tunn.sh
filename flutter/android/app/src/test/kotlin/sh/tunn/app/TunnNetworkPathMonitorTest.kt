package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test

class TunnNetworkPathMonitorTest {

    private class FakeScheduler : NetworkPathScheduler {
        var pending: Runnable? = null
        var lastDelayMs: Long = -1L
        var scheduleCount: Int = 0

        override fun schedule(delayMs: Long, task: Runnable) {
            scheduleCount++
            lastDelayMs = delayMs
            pending = task
        }

        override fun cancelAll() {
            pending = null
        }

        fun flush() {
            val task = pending ?: return
            pending = null
            task.run()
        }
    }

    @Test
    fun fingerprintIsDeterministicRegardlessOfOrder() {
        val a = NetworkPathSnapshot(
            networkHandle = 42L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24", "fe80::1/64"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0", "192.168.1.0/24->direct@wlan0"),
            capabilities = setOf("WIFI", "INTERNET", "VALIDATED"),
        )
        val b = NetworkPathSnapshot(
            networkHandle = 42L,
            interfaceName = "wlan0",
            linkAddresses = listOf("fe80::1/64", "192.168.1.10/24"),
            routes = listOf("192.168.1.0/24->direct@wlan0", "0.0.0.0/0->192.168.1.1@wlan0"),
            capabilities = setOf("VALIDATED", "WIFI", "INTERNET"),
        )
        assertEquals(a.fingerprint(), b.fingerprint())
    }

    @Test
    fun suppressesInitialSnapshotAndCoalescesTripleCallbackBurst() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        // Android delivers onAvailable + onCapabilitiesChanged + onLinkPropertiesChanged
        // back-to-back on registration; debounce must coalesce them into one baseline.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        assertEquals(3, scheduler.scheduleCount)
        assertEquals(75L, scheduler.lastDelayMs)

        scheduler.flush()
        assertTrue("initial snapshot must be suppressed", emitted.isEmpty())

        // Identical update must not emit.
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        scheduler.flush()
        assertTrue("unchanged fingerprint must not emit", emitted.isEmpty())
    }

    @Test
    fun detectsSameTypeWifiRoamOnGatewayOrIpOrHandleChange() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        // Initial Wi-Fi network A.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        scheduler.flush()
        assertTrue(emitted.isEmpty())

        // Same-type Wi-Fi roam: still WIFI on wlan0, but new IP and gateway.
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("10.0.2.44/24"),
            routes = listOf("0.0.0.0/0->10.0.2.1@wlan0"),
        )
        scheduler.flush()
        assertEquals(1, emitted.size)
        assertTrue(emitted[0].contains("10.0.2.44/24"))

        // Same-type Wi-Fi roam to a new Android networkHandle with same capabilities.
        tracker.onAvailable(200L)
        tracker.onCapabilitiesChanged(200L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 200L,
            interfaceName = "wlan0",
            linkAddresses = listOf("10.0.2.44/24"),
            routes = listOf("0.0.0.0/0->10.0.2.1@wlan0"),
        )
        scheduler.flush()
        assertEquals(2, emitted.size)
        assertNotEquals(emitted[0], emitted[1])
        assertTrue(emitted[1].contains("net=200"))
    }

    @Test
    fun onLostRecordsLostSoReconnectingToSameNetworkEmits() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        scheduler.flush()
        assertTrue(emitted.isEmpty())

        // Drop network: must not emit on loss.
        tracker.onLost(100L)
        scheduler.flush()
        assertTrue(emitted.isEmpty())

        // Reconnect to the exact same network handle/IP/gateway: must emit.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        scheduler.flush()
        assertEquals(1, emitted.size)
        assertTrue(emitted[0].contains("net=100"))
    }

    @Test
    fun debounceCoalescesBurstIntoSingleEmission() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        // Baseline.
        tracker.onAvailable(1L)
        tracker.onCapabilitiesChanged(1L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(1L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.flush()

        // Switch to cellular: 3 callbacks arrive before debounce fires -> 1 emit.
        tracker.onAvailable(2L)
        tracker.onCapabilitiesChanged(2L, setOf("CELLULAR", "INTERNET", "VALIDATED"))
        tracker.onLinkPropertiesChanged(2L, "rmnet_data0", listOf("100.64.0.9/32"), emptyList())
        scheduler.flush()

        assertEquals(1, emitted.size)
        assertTrue(emitted[0].contains("CELLULAR"))
        assertTrue(emitted[0].contains("rmnet_data0"))
    }

    @Test
    fun staleOnLostForPreviousNetworkDoesNotClobberNewNetwork() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(100L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.flush()

        tracker.onAvailable(200L)
        tracker.onCapabilitiesChanged(200L, setOf("CELLULAR", "INTERNET"))
        tracker.onLinkPropertiesChanged(200L, "rmnet_data0", listOf("100.64.0.9/32"), emptyList())
        // Stale onLost for previous network 100 must be ignored.
        tracker.onLost(100L)
        scheduler.flush()

        assertEquals(1, emitted.size)
        assertTrue(emitted[0].contains("net=200"))
    }

    @Test
    fun coldStartOfflineEmitsFirstOnlineTransition() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<String>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.markInitiallyOffline()
        tracker.onAvailable(300L)
        tracker.onCapabilitiesChanged(300L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(300L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.flush()

        assertEquals(1, emitted.size)
        assertTrue(emitted[0].contains("net=300"))
    }
}

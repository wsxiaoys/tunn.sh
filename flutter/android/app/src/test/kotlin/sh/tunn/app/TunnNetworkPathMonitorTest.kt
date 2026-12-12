package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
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
    fun emitsInitialSnapshotWithIsInitialTrueAndCoalescesTripleCallbackBurst() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        // Android delivers onAvailable + onCapabilitiesChanged + onLinkPropertiesChanged
        // back-to-back on registration; debounce must coalesce them into one initial snapshot.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24", "fe80::1/64"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        assertEquals(3, scheduler.scheduleCount)
        assertEquals(75L, scheduler.lastDelayMs)

        scheduler.flush()
        assertEquals(1, emitted.size)
        val initial = emitted[0]
        assertEquals(BridgeNetworkPathStatus.SATISFIED, initial.status)
        assertTrue(initial.isInitial)
        assertEquals(100L, initial.networkHandle)
        assertEquals(listOf("wlan0"), initial.interfaces)
        assertEquals(listOf("192.168.1.10/24", "fe80::1/64"), initial.linkAddresses)
        assertEquals(listOf("0.0.0.0/0->192.168.1.1@wlan0"), initial.routes)
        assertEquals(listOf("INTERNET", "VALIDATED", "WIFI"), initial.capabilities)

        // Identical raw update must not emit.
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        scheduler.flush()
        assertEquals("unchanged raw snapshot must not emit", 1, emitted.size)
    }

    @Test
    fun detectsSameTypeWifiRoamOnGatewayOrIpOrHandleChange() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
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
        assertEquals(1, emitted.size)
        assertTrue(emitted[0].isInitial)

        // Same-type Wi-Fi roam: still WIFI on wlan0, but new IP and gateway.
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("10.0.2.44/24"),
            routes = listOf("0.0.0.0/0->10.0.2.1@wlan0"),
        )
        scheduler.flush()
        assertEquals(2, emitted.size)
        assertFalse(emitted[1].isInitial)
        assertEquals(listOf("10.0.2.44/24"), emitted[1].linkAddresses)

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
        assertEquals(3, emitted.size)
        assertFalse(emitted[2].isInitial)
        assertEquals(200L, emitted[2].networkHandle)
    }

    @Test
    fun onLostEmitsLostSnapshotSoReconnectingToSameNetworkEmits() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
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
        assertEquals(1, emitted.size)
        assertTrue(emitted[0].isInitial)

        // Drop network: emits LOST with isInitial = false.
        tracker.onLost(100L)
        scheduler.flush()
        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.LOST, emitted[1].status)
        assertFalse(emitted[1].isInitial)
        assertNull(emitted[1].networkHandle)

        // Reconnect to the exact same network handle/IP/gateway: must emit SATISFIED.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )
        scheduler.flush()
        assertEquals(3, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[2].status)
        assertFalse(emitted[2].isInitial)
        assertEquals(100L, emitted[2].networkHandle)
    }

    @Test
    fun debounceCoalescesBurstIntoSingleEmission() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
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
        assertEquals(1, emitted.size)

        // Switch to cellular: 3 callbacks arrive before debounce fires -> 1 emit.
        tracker.onAvailable(2L)
        tracker.onCapabilitiesChanged(2L, setOf("CELLULAR", "INTERNET", "VALIDATED"))
        tracker.onLinkPropertiesChanged(2L, "rmnet_data0", listOf("100.64.0.9/32"), emptyList())
        scheduler.flush()

        assertEquals(2, emitted.size)
        assertFalse(emitted[1].isInitial)
        assertEquals(listOf("rmnet_data0"), emitted[1].interfaces)
        assertTrue(emitted[1].capabilities.contains("CELLULAR"))
    }

    @Test
    fun staleOnLostForPreviousNetworkDoesNotClobberNewNetwork() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(100L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.flush()
        assertEquals(1, emitted.size)

        tracker.onAvailable(200L)
        tracker.onCapabilitiesChanged(200L, setOf("CELLULAR", "INTERNET"))
        tracker.onLinkPropertiesChanged(200L, "rmnet_data0", listOf("100.64.0.9/32"), emptyList())
        // Stale onLost for previous network 100 must be ignored.
        tracker.onLost(100L)
        scheduler.flush()

        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[1].status)
        assertEquals(200L, emitted[1].networkHandle)
    }

    @Test
    fun coldStartOfflineEmitsInitialLostThenFirstOnlineTransition() {
        val scheduler = FakeScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.markInitiallyOffline()
        assertEquals(1, emitted.size)
        assertEquals(BridgeNetworkPathStatus.LOST, emitted[0].status)
        assertTrue(emitted[0].isInitial)

        tracker.onAvailable(300L)
        tracker.onCapabilitiesChanged(300L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(300L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.flush()

        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[1].status)
        assertFalse(emitted[1].isInitial)
        assertEquals(300L, emitted[1].networkHandle)
    }
}

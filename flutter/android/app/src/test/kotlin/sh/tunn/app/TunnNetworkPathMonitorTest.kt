package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.LinkProperties
import android.net.Network
import io.flutter.plugin.common.EventChannel
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.Mockito.`when`
import org.mockito.Mockito.clearInvocations
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify

class TunnNetworkPathMonitorTest {

    @Test
    fun coalescesTripleCallbackBurstWithinQuietWindow() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        // Android delivers onAvailable + onCapabilitiesChanged + onLinkPropertiesChanged
        // back-to-back on registration; debounce must coalesce them into one snapshot.
        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24", "fe80::1/64"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )

        scheduler.advanceBy(74L)
        assertEquals(0, emitted.size)

        scheduler.advanceBy(1L)
        assertEquals(1, emitted.size)
        val initial = emitted[0]
        assertEquals(BridgeNetworkPathStatus.SATISFIED, initial.status)
        assertEquals(100L, initial.networkHandle)
        assertEquals(listOf("wlan0"), initial.interfaces)
        assertEquals(listOf("192.168.1.10/24", "fe80::1/64"), initial.linkAddresses)
        assertEquals(listOf("0.0.0.0/0->192.168.1.1@wlan0"), initial.routes)
        assertEquals(listOf("INTERNET", "VALIDATED", "WIFI"), initial.capabilities)
        assertEquals(initial, tracker.currentSnapshot())

        // No second emission when the old maxWait deadline passes.
        scheduler.advanceBy(300L)
        assertEquals(1, emitted.size)
        assertEquals(0, scheduler.pendingCount())
    }

    @Test
    fun continuousCapabilitiesBurstIsCappedByMaxWaitWithoutStarvation() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("192.168.1.10/24"),
            routes = listOf("0.0.0.0/0->192.168.1.1@wlan0"),
        )

        // Fire capabilities updates every 50ms (< 75ms debounce) so trailing-edge
        // debounce keeps resetting; maxWait (250ms) must force emission at t=250ms.
        for (i in 1..4) {
            scheduler.advanceBy(50L)
            assertEquals("must not emit before maxWait at t=${scheduler.nowMs}ms", 0, emitted.size)
            tracker.onCapabilitiesChanged(100L, setOf("INTERNET", "VALIDATED", "WIFI"))
        }

        // At t=200ms still not emitted; advance 50ms to t=250ms -> maxWait fires.
        scheduler.advanceBy(50L)
        assertEquals(1, emitted.size)
        assertEquals(250L, scheduler.nowMs)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[0].status)
        assertEquals(100L, emitted[0].networkHandle)

        // Trailing debounce timer was cancelled when maxWait fired.
        scheduler.advanceBy(200L)
        assertEquals(1, emitted.size)
        assertEquals(0, scheduler.pendingCount())
    }

    @Test
    fun startupOnAvailableFollowedByOnLostBeforeDebounceEmitsLost() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        scheduler.advanceBy(30L)
        assertEquals(0, emitted.size)

        // Network drops before initial SATISFIED settles -> LOST must emit immediately
        // so Dart still gets a baseline rather than dropping it.
        tracker.onLost(100L)
        assertEquals(1, emitted.size)
        assertEquals(BridgeNetworkPathStatus.LOST, emitted[0].status)
        assertNull(emitted[0].networkHandle)
        assertEquals(emitted[0], tracker.currentSnapshot())

        // Pending timers were cancelled; advancing past debounce/maxWait emits nothing more.
        scheduler.advanceBy(300L)
        assertEquals(1, emitted.size)
        assertEquals(0, scheduler.pendingCount())
    }

    @Test
    fun detectsSameTypeWifiRoamOnGatewayOrIpOrHandleChange() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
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
        scheduler.advanceBy(75L)
        assertEquals(1, emitted.size)

        // Same-type Wi-Fi roam: still WIFI on wlan0, but new IP and gateway.
        tracker.onLinkPropertiesChanged(
            networkHandle = 100L,
            interfaceName = "wlan0",
            linkAddresses = listOf("10.0.2.44/24"),
            routes = listOf("0.0.0.0/0->10.0.2.1@wlan0"),
        )
        scheduler.advanceBy(75L)
        assertEquals(2, emitted.size)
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
        scheduler.advanceBy(75L)
        assertEquals(3, emitted.size)
        assertEquals(200L, emitted[2].networkHandle)
    }

    @Test
    fun onLostEmitsLostSnapshotSoReconnectingToSameNetworkEmits() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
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
        scheduler.advanceBy(75L)
        assertEquals(1, emitted.size)

        // Drop network: emits LOST immediately.
        tracker.onLost(100L)
        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.LOST, emitted[1].status)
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
        scheduler.advanceBy(75L)
        assertEquals(3, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[2].status)
        assertEquals(100L, emitted[2].networkHandle)
    }

    @Test
    fun staleOnLostForPreviousNetworkIsIgnored() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.onAvailable(100L)
        tracker.onCapabilitiesChanged(100L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(100L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.advanceBy(75L)
        assertEquals(1, emitted.size)

        tracker.onAvailable(200L)
        tracker.onCapabilitiesChanged(200L, setOf("CELLULAR", "INTERNET"))
        tracker.onLinkPropertiesChanged(200L, "rmnet_data0", listOf("100.64.0.9/32"), emptyList())
        // Stale onLost for previous network 100 must be ignored.
        tracker.onLost(100L)
        scheduler.advanceBy(75L)

        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[1].status)
        assertEquals(200L, emitted[1].networkHandle)
        assertTrue(emitted[1].capabilities.contains("CELLULAR"))
    }

    @Test
    fun coldStartOfflineEmitsLostThenFirstOnlineTransition() {
        val scheduler = VirtualScheduler()
        val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
        val tracker = NetworkPathTracker(
            debounceMs = 75L,
            maxWaitMs = 250L,
            scheduler = scheduler,
            onEmit = { emitted.add(it) },
        )

        tracker.markInitiallyOffline()
        assertEquals(1, emitted.size)
        assertEquals(BridgeNetworkPathStatus.LOST, emitted[0].status)
        assertEquals(emitted[0], tracker.currentSnapshot())

        // Calling markInitiallyOffline a second time is a no-op.
        tracker.markInitiallyOffline()
        assertEquals(1, emitted.size)

        tracker.onAvailable(300L)
        tracker.onCapabilitiesChanged(300L, setOf("WIFI", "INTERNET"))
        tracker.onLinkPropertiesChanged(300L, "wlan0", listOf("192.168.1.2/24"), emptyList())
        scheduler.advanceBy(75L)

        assertEquals(2, emitted.size)
        assertEquals(BridgeNetworkPathStatus.SATISFIED, emitted[1].status)
        assertEquals(300L, emitted[1].networkHandle)
    }

    private fun <T> recordingSink(): Pair<PigeonEventSink<T>, MutableList<Any?>> {
        val received = mutableListOf<Any?>()
        val raw = mock(EventChannel.EventSink::class.java) { invocation ->
            if (invocation.method.name == "success" && invocation.arguments.isNotEmpty()) {
                received.add(invocation.arguments[0])
            }
            null
        }
        return PigeonEventSink<T>(raw) to received
    }

    @Test
    fun monitorDropsStaleQueuedEventsPerSinkWithoutAffectingSiblingStream() {
        val scheduler = VirtualScheduler()
        val mainQueue = ArrayDeque<() -> Unit>()

        val context = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val network = mock(Network::class.java)
        `when`(context.applicationContext).thenReturn(context)
        `when`(context.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenReturn(network)
        `when`(cm.allNetworks).thenReturn(emptyArray())
        `when`(network.networkHandle).thenReturn(42L)

        val monitor = TunnNetworkPathMonitor(
            context = context,
            scheduler = scheduler,
            isMainThread = { false },
            postMain = { block -> mainQueue.addLast(block) },
        )

        val (pathSink1, pathEvents1) = recordingSink<BridgeNetworkPathSnapshot>()
        val (ifaceSink1, ifaceEvents1) = recordingSink<BridgeNetworkInterfacesSnapshot>()

        monitor.onListen(null, pathSink1)
        monitor.interfacesStreamHandler.onListen(null, ifaceSink1)

        val callbackCaptor = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm).registerDefaultNetworkCallback(callbackCaptor.capture())
        val cb = callbackCaptor.value

        // Drain the initial interfaces snapshot queued by interfacesStreamHandler.onListen.
        while (mainQueue.isNotEmpty()) {
            mainQueue.removeFirst().invoke()
        }
        assertEquals(1, ifaceEvents1.size)

        // Simulate background NetworkCallback firing onLost -> queues path delivery (gen 1)
        // and interfaces delivery (gen 1) onto mainQueue.
        cb.onLost(network)
        assertEquals(2, mainQueue.size)

        // Cancel and re-listen ONLY on the path stream before mainQueue drains.
        // The queued path event (gen 1) must be dropped, while the sibling
        // interfaces event (gen 1) must still be delivered.
        monitor.onCancel(null)
        val (pathSink2, pathEvents2) = recordingSink<BridgeNetworkPathSnapshot>()
        monitor.onListen(null, pathSink2)
        // onListen on an already-monitoring monitor replays currentSnapshot() synchronously.
        val replayedCount = pathEvents2.size

        while (mainQueue.isNotEmpty()) {
            mainQueue.removeFirst().invoke()
        }

        assertTrue("cancelled path sink must not receive stale queued event", pathEvents1.isEmpty())
        assertEquals(
            "new path sink must not receive stale queued event from prior subscription",
            replayedCount,
            pathEvents2.size,
        )
        assertEquals(
            "sibling interfaces stream must still receive its queued snapshot",
            2,
            ifaceEvents1.size,
        )

        // Now queue an interfaces event via onLinkPropertiesChanged, then cancel + re-listen
        // on interfacesStreamHandler before draining: the stale interfaces event must be dropped.
        val lp = mock(LinkProperties::class.java)
        `when`(lp.interfaceName).thenReturn("wlan0")
        `when`(lp.linkAddresses).thenReturn(emptyList())
        `when`(lp.routes).thenReturn(emptyList())
        cb.onLinkPropertiesChanged(network, lp)
        assertEquals(1, mainQueue.size)

        monitor.interfacesStreamHandler.onCancel(null)
        val (ifaceSink2, ifaceEvents2) = recordingSink<BridgeNetworkInterfacesSnapshot>()
        monitor.interfacesStreamHandler.onListen(null, ifaceSink2)
        // mainQueue now has: [stale gen-1 interfaces event, fresh gen-3 interfaces event].
        assertEquals(2, mainQueue.size)

        while (mainQueue.isNotEmpty()) {
            mainQueue.removeFirst().invoke()
        }

        assertEquals("cancelled interfaces sink must not receive stale event", 2, ifaceEvents1.size)
        assertEquals("new interfaces sink must receive only its own event", 1, ifaceEvents2.size)

        monitor.detach()
    }

    @Test
    fun activeNetworkFailureAfterRegisterPreservesCallbackAndUnregistersCleanly() {
        val scheduler = VirtualScheduler()
        val context = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val network = mock(Network::class.java)
        `when`(context.applicationContext).thenReturn(context)
        `when`(context.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenThrow(RuntimeException("transient binder failure"))
        `when`(cm.allNetworks).thenReturn(emptyArray())
        `when`(network.networkHandle).thenReturn(77L)

        val monitor = TunnNetworkPathMonitor(
            context = context,
            scheduler = scheduler,
            isMainThread = { true },
            postMain = { it() },
        )

        val (pathSink1, pathEvents1) = recordingSink<BridgeNetworkPathSnapshot>()
        monitor.onListen(null, pathSink1)

        val callbackCaptor = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm, times(1)).registerDefaultNetworkCallback(callbackCaptor.capture())
        val cb1 = callbackCaptor.value

        // Throwing activeNetwork must not emit a false offline snapshot or drop callback.
        assertTrue("must not emit offline on activeNetwork error", pathEvents1.isEmpty())

        // Callback remains active and delivers subsequent network updates.
        cb1.onAvailable(network)
        scheduler.advanceBy(75L)
        assertEquals(1, pathEvents1.size)

        // onCancel must cleanly unregister the preserved callback rather than leaking it.
        monitor.onCancel(null)
        verify(cm, times(1)).unregisterNetworkCallback(cb1)

        // Re-listen + detach also unregisters cleanly when activeNetwork throws.
        val (pathSink2, pathEvents2) = recordingSink<BridgeNetworkPathSnapshot>()
        monitor.onListen(null, pathSink2)
        val callbackCaptor2 = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm, times(2)).registerDefaultNetworkCallback(callbackCaptor2.capture())
        val cb2 = callbackCaptor2.allValues.last()
        assertTrue("must not emit offline on second listen activeNetwork error", pathEvents2.isEmpty())

        monitor.detach()
        verify(cm, times(1)).unregisterNetworkCallback(cb2)
    }

    @Test
    fun pathEmissionsSkipInterfaceSnapshotIpcWhenOnlyInterfacesStreamAttached() {
        val scheduler = VirtualScheduler()
        val mainQueue = ArrayDeque<() -> Unit>()

        val context = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val network = mock(Network::class.java)
        `when`(context.applicationContext).thenReturn(context)
        `when`(context.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenReturn(network)
        `when`(cm.allNetworks).thenReturn(emptyArray())
        `when`(network.networkHandle).thenReturn(88L)

        val monitor = TunnNetworkPathMonitor(
            context = context,
            scheduler = scheduler,
            isMainThread = { false },
            postMain = { block -> mainQueue.addLast(block) },
        )

        val (ifaceSink, ifaceEvents) = recordingSink<BridgeNetworkInterfacesSnapshot>()
        monitor.interfacesStreamHandler.onListen(null, ifaceSink)

        val callbackCaptor = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm).registerDefaultNetworkCallback(callbackCaptor.capture())
        val cb = callbackCaptor.value

        while (mainQueue.isNotEmpty()) {
            mainQueue.removeFirst().invoke()
        }
        assertEquals(1, ifaceEvents.size)

        clearInvocations(cm)

        // Path debounce emission with eventSink == null must skip attachInterfacesSnapshot() and postMain.
        cb.onAvailable(network)
        scheduler.advanceBy(75L)
        assertTrue("no main-thread delivery should be queued when eventSink is null", mainQueue.isEmpty())
        verify(cm, never()).activeNetwork
        verify(cm, never()).allNetworks

        // Immediate onLost emission with eventSink == null queues only the interfaces snapshot,
        // and skips attachInterfacesSnapshot() off-main.
        cb.onLost(network)
        assertEquals(1, mainQueue.size)
        verify(cm, never()).activeNetwork
        verify(cm, never()).allNetworks

        monitor.detach()
    }

    @Test
    fun cancelAndReListenDropsQueuedOffMainOnLostWithoutBuildingInterfacesSnapshot() {
        val scheduler = VirtualScheduler()
        val mainQueue = ArrayDeque<() -> Unit>()

        val context = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val network = mock(Network::class.java)
        `when`(context.applicationContext).thenReturn(context)
        `when`(context.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenReturn(network)
        `when`(cm.allNetworks).thenReturn(emptyArray())
        `when`(network.networkHandle).thenReturn(99L)

        val monitor = TunnNetworkPathMonitor(
            context = context,
            scheduler = scheduler,
            isMainThread = { false },
            postMain = { block -> mainQueue.addLast(block) },
        )

        val (pathSink1, pathEvents1) = recordingSink<BridgeNetworkPathSnapshot>()
        monitor.onListen(null, pathSink1)

        val callbackCaptor = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm).registerDefaultNetworkCallback(callbackCaptor.capture())
        val cb = callbackCaptor.value

        clearInvocations(cm)

        // Off-main onLost must queue path delivery without eagerly scanning ConnectivityManager.
        cb.onLost(network)
        assertEquals(1, mainQueue.size)
        verify(cm, never()).activeNetwork
        verify(cm, never()).allNetworks

        // Cancel and re-listen before mainQueue drains; then clear registration IPCs so we observe
        // only what draining the stale queued event triggers.
        monitor.onCancel(null)
        val (pathSink2, pathEvents2) = recordingSink<BridgeNetworkPathSnapshot>()
        monitor.onListen(null, pathSink2)
        clearInvocations(cm)

        while (mainQueue.isNotEmpty()) {
            mainQueue.removeFirst().invoke()
        }

        assertTrue("cancelled sink must not receive stale queued onLost", pathEvents1.isEmpty())
        assertTrue("new sink must not receive stale queued onLost", pathEvents2.isEmpty())
        verify(cm, never()).activeNetwork
        verify(cm, never()).allNetworks

        monitor.detach()
    }
}

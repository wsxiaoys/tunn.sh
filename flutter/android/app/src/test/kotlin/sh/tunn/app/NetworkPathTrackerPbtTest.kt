package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import java.util.Random

class NetworkPathTrackerPbtTest {

    private class VirtualScheduler : NetworkPathScheduler {
        private data class ScheduledTask(
            val id: Long,
            val runAtMs: Long,
            val task: Runnable,
            var cancelled: Boolean = false,
        )

        var nowMs: Long = 0L
            private set
        private var nextId: Long = 0L
        private val tasks = mutableListOf<ScheduledTask>()

        override fun schedule(delayMs: Long, task: Runnable): NetworkPathCancellable {
            val entry = ScheduledTask(
                id = ++nextId,
                runAtMs = nowMs + delayMs,
                task = task,
            )
            tasks.add(entry)
            return NetworkPathCancellable { entry.cancelled = true }
        }

        fun advanceBy(deltaMs: Long) {
            require(deltaMs >= 0) { "deltaMs must be non-negative" }
            val targetMs = nowMs + deltaMs
            while (true) {
                val next = tasks
                    .filter { !it.cancelled && it.runAtMs <= targetMs }
                    .minWithOrNull(compareBy<ScheduledTask> { it.runAtMs }.thenBy { it.id })
                    ?: break
                tasks.remove(next)
                nowMs = next.runAtMs
                next.task.run()
            }
            nowMs = targetMs
            tasks.removeAll { it.cancelled }
        }

        fun pendingCount(): Int = tasks.count { !it.cancelled }
    }

    private data class ExpectedActiveState(
        var handle: Long? = null,
        var available: Boolean = false,
        var iface: String = "",
        var addrs: List<String> = emptyList(),
        var routes: List<String> = emptyList(),
        var caps: List<String> = emptyList(),
        var everLost: Boolean = false,
    )

    @Test
    fun statefulPropertyBasedTestsAcross100Seeds() {
        val handles = longArrayOf(100L, 200L, 300L, 400L)
        val ifaces = arrayOf("wlan0", "rmnet_data0", "tun0", "eth0")
        val addrPool = arrayOf(
            listOf("192.168.1.10/24"),
            listOf("192.168.1.10/24", "fe80::1/64"),
            listOf("10.0.2.44/24"),
            listOf("100.64.0.9/32"),
            emptyList(),
        )
        val routePool = arrayOf(
            listOf("0.0.0.0/0->192.168.1.1@wlan0"),
            listOf("0.0.0.0/0->10.0.2.1@wlan0"),
            listOf("0.0.0.0/0->100.64.0.1@rmnet_data0"),
            emptyList(),
        )
        val capPool = arrayOf(
            setOf("INTERNET", "VALIDATED", "WIFI"),
            setOf("INTERNET", "CELLULAR"),
            setOf("INTERNET", "VALIDATED", "VPN"),
            emptySet(),
        )

        for (seed in 1L..100L) {
            val rng = Random(seed)
            val debounceMs = 20L + rng.nextInt(80).toLong() // 20..99ms
            val maxWaitMs = debounceMs + 20L + rng.nextInt(200).toLong()
            val effectiveMaxWait = maxOf(debounceMs, maxWaitMs)

            val scheduler = VirtualScheduler()
            val emitted = mutableListOf<Pair<Long, BridgeNetworkPathSnapshot>>()
            val tracker = NetworkPathTracker(
                debounceMs = debounceMs,
                maxWaitMs = maxWaitMs,
                scheduler = scheduler,
                onEmit = { snap -> emitted.add(scheduler.nowMs to snap) },
            )

            val model = ExpectedActiveState()
            val trace = mutableListOf<String>()

            // Burst tracking for Invariants 1 & 2.
            var burstStartMs: Long? = null
            var lastCallbackMs: Long? = null
            var emittedAtBurstStart: Int = 0

            fun onBurstCallback() {
                if (burstStartMs == null) {
                    burstStartMs = scheduler.nowMs
                    emittedAtBurstStart = emitted.size
                }
                lastCallbackMs = scheduler.nowMs
            }

            fun clearBurst() {
                burstStartMs = null
                lastCallbackMs = null
            }

            for (step in 0 until 100) {
                val roll = rng.nextInt(100)
                when {
                    roll < 16 -> {
                        // onAvailable(h)
                        val h = handles[rng.nextInt(handles.size)]
                        trace.add("t=${scheduler.nowMs} onAvailable($h)")
                        if (model.handle != h) {
                            model.handle = h
                            model.iface = ""
                            model.addrs = emptyList()
                            model.routes = emptyList()
                            model.caps = emptyList()
                        }
                        model.available = true
                        model.everLost = false
                        onBurstCallback()
                        tracker.onAvailable(h)
                    }

                    roll < 36 -> {
                        // onCapabilitiesChanged(h, caps)
                        val h = if (model.handle != null && rng.nextInt(4) != 0) {
                            model.handle!!
                        } else {
                            handles[rng.nextInt(handles.size)]
                        }
                        val caps = capPool[rng.nextInt(capPool.size)]
                        trace.add("t=${scheduler.nowMs} onCapabilitiesChanged($h, $caps)")
                        if (model.handle != h) {
                            model.handle = h
                            model.iface = ""
                            model.addrs = emptyList()
                            model.routes = emptyList()
                            model.caps = emptyList()
                            model.available = true
                            model.everLost = false
                        }
                        model.caps = caps.toList()
                        onBurstCallback()
                        tracker.onCapabilitiesChanged(h, caps)
                    }

                    roll < 56 -> {
                        // onLinkPropertiesChanged(h, iface, addrs, routes)
                        val h = if (model.handle != null && rng.nextInt(4) != 0) {
                            model.handle!!
                        } else {
                            handles[rng.nextInt(handles.size)]
                        }
                        val iface = ifaces[rng.nextInt(ifaces.size)]
                        val addrs = addrPool[rng.nextInt(addrPool.size)]
                        val routes = routePool[rng.nextInt(routePool.size)]
                        trace.add("t=${scheduler.nowMs} onLinkPropertiesChanged($h, $iface)")
                        if (model.handle != h) {
                            model.handle = h
                            model.iface = ""
                            model.addrs = emptyList()
                            model.routes = emptyList()
                            model.caps = emptyList()
                            model.available = true
                            model.everLost = false
                        }
                        model.iface = iface
                        model.addrs = addrs
                        model.routes = routes
                        onBurstCallback()
                        tracker.onLinkPropertiesChanged(h, iface, addrs, routes)
                    }

                    roll < 70 -> {
                        // onLost(h) - intentionally mix active and stale handles!
                        val active = model.handle
                        val stale = active != null && rng.nextBoolean()
                        val h = if (stale) {
                            handles.first { it != active }
                        } else {
                            active ?: handles[rng.nextInt(handles.size)]
                        }
                        trace.add("t=${scheduler.nowMs} onLost($h) [active=$active stale=$stale]")
                        val beforeCount = emitted.size
                        val beforePending = scheduler.pendingCount()
                        tracker.onLost(h)

                        if (stale) {
                            // Invariant 4: Stale Handle Safety.
                            assertEquals(
                                "seed=$seed step=$step: stale onLost($h) emitted while active=$active\n$trace",
                                beforeCount,
                                emitted.size,
                            )
                            assertEquals(
                                "seed=$seed step=$step: stale onLost($h) cancelled pending burst\n$trace",
                                beforePending,
                                scheduler.pendingCount(),
                            )
                        } else {
                            // Active (or null) handle lost -> emits LOST immediately.
                            assertEquals(
                                "seed=$seed step=$step: active onLost($h) did not emit LOST\n$trace",
                                beforeCount + 1,
                                emitted.size,
                            )
                            assertEquals(
                                BridgeNetworkPathStatus.LOST,
                                emitted.last().second.status,
                            )
                            model.available = false
                            model.handle = null
                            model.iface = ""
                            model.addrs = emptyList()
                            model.routes = emptyList()
                            model.caps = emptyList()
                            model.everLost = true
                            clearBurst()
                        }
                    }

                    roll < 75 -> {
                        // markInitiallyOffline()
                        trace.add("t=${scheduler.nowMs} markInitiallyOffline()")
                        val shouldEmit = model.handle == null && tracker.currentSnapshot() == null
                        val beforeCount = emitted.size
                        tracker.markInitiallyOffline()
                        if (shouldEmit) {
                            assertEquals(beforeCount + 1, emitted.size)
                            assertEquals(BridgeNetworkPathStatus.LOST, emitted.last().second.status)
                            model.everLost = true
                        } else {
                            assertEquals(beforeCount, emitted.size)
                        }
                    }

                    roll < 80 -> {
                        // reset()
                        trace.add("t=${scheduler.nowMs} reset()")
                        tracker.reset()
                        model.handle = null
                        model.available = false
                        model.iface = ""
                        model.addrs = emptyList()
                        model.routes = emptyList()
                        model.caps = emptyList()
                        model.everLost = false
                        clearBurst()
                        assertNull(tracker.currentSnapshot())
                        assertEquals(0, scheduler.pendingCount())
                    }

                    else -> {
                        // advanceBy(dt)
                        val dtOptions = longArrayOf(
                            1L,
                            debounceMs / 2,
                            debounceMs - 1L,
                            debounceMs,
                            effectiveMaxWait,
                        )
                        val dt = dtOptions[rng.nextInt(dtOptions.size)].coerceAtLeast(1L)
                        val beforeCount = emitted.size
                        trace.add("t=${scheduler.nowMs} advanceBy($dt)")
                        scheduler.advanceBy(dt)

                        // Check Invariant 2 (Quiet-Window Coalescing) & Invariant 1 (Bounded Liveness).
                        val bStart = burstStartMs
                        val lCb = lastCallbackMs
                        if (bStart != null && lCb != null && model.available) {
                            val quietDeadline = lCb + debounceMs
                            val maxDeadline = bStart + effectiveMaxWait
                            val expectedDeadline = minOf(quietDeadline, maxDeadline)

                            if (scheduler.nowMs < expectedDeadline) {
                                // Must NOT emit prematurely!
                                assertEquals(
                                    "seed=$seed step=$step: premature emission at t=${scheduler.nowMs} < deadline=$expectedDeadline\n$trace",
                                    beforeCount,
                                    emitted.size,
                                )
                            } else {
                                // Must have emitted by expectedDeadline!
                                assertTrue(
                                    "seed=$seed step=$step: missed bounded liveness at t=${scheduler.nowMs} >= deadline=$expectedDeadline\n$trace",
                                    emitted.size > emittedAtBurstStart,
                                )
                                val emitTime = emitted.last().first
                                assertTrue(
                                    "seed=$seed step=$step: emitted at $emitTime > maxDeadline=$maxDeadline\n$trace",
                                    emitTime <= maxDeadline,
                                )
                                clearBurst()
                            }
                        }
                    }
                }
            }

            // Invariant 3: Convergence after callbacks stop and virtual time advances by effectiveMaxWait.
            scheduler.advanceBy(effectiveMaxWait)
            assertEquals("seed=$seed: leftover pending tasks after settle", 0, scheduler.pendingCount())

            val finalSnap = tracker.currentSnapshot()
            if (model.available && model.handle != null) {
                assertNotNull("seed=$seed: expected non-null SATISFIED snapshot\n$trace", finalSnap)
                assertEquals(BridgeNetworkPathStatus.SATISFIED, finalSnap!!.status)
                assertEquals(model.handle, finalSnap.networkHandle)
                assertEquals(
                    if (model.iface.isEmpty()) emptyList() else listOf(model.iface),
                    finalSnap.interfaces,
                )
                assertEquals(model.addrs, finalSnap.linkAddresses)
                assertEquals(model.routes, finalSnap.routes)
                assertEquals(model.caps, finalSnap.capabilities)
            } else if (model.everLost) {
                assertNotNull("seed=$seed: expected LOST snapshot\n$trace", finalSnap)
                assertEquals(BridgeNetworkPathStatus.LOST, finalSnap!!.status)
                assertNull(finalSnap.networkHandle)
            } else {
                assertNull("seed=$seed: expected null snapshot when untouched/reset\n$trace", finalSnap)
            }
        }
    }

    @Test
    fun startupOnAvailableThenOnLostBeforeDebounceAlwaysEmitsLost() {
        for (seed in 1L..50L) {
            val rng = Random(seed + 5000L)
            val debounceMs = 20L + rng.nextInt(100).toLong()
            val maxWaitMs = debounceMs + 50L + rng.nextInt(200).toLong()
            val scheduler = VirtualScheduler()
            val emitted = mutableListOf<BridgeNetworkPathSnapshot>()
            val tracker = NetworkPathTracker(
                debounceMs = debounceMs,
                maxWaitMs = maxWaitMs,
                scheduler = scheduler,
                onEmit = { emitted.add(it) },
            )

            val h = 100L + rng.nextInt(500).toLong()
            tracker.onAvailable(h)
            val dt = rng.nextInt(debounceMs.toInt()).toLong()
            scheduler.advanceBy(dt)
            assertEquals("seed=$seed: should not emit before debounce", 0, emitted.size)

            tracker.onLost(h)
            assertEquals("seed=$seed: onLost before debounce must emit LOST", 1, emitted.size)
            assertEquals(BridgeNetworkPathStatus.LOST, emitted[0].status)
            assertNotNull("seed=$seed: currentSnapshot() must not be null", tracker.currentSnapshot())
            assertEquals(BridgeNetworkPathStatus.LOST, tracker.currentSnapshot()!!.status)

            scheduler.advanceBy(maxOf(debounceMs, maxWaitMs) * 2)
            assertEquals("seed=$seed: no stray emission after LOST", 1, emitted.size)
            assertEquals(0, scheduler.pendingCount())
        }
    }
}

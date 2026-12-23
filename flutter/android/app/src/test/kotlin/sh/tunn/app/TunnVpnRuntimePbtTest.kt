package sh.tunn.app

import android.content.Context
import android.net.VpnService
import android.os.ParcelFileDescriptor
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.`when`
import java.util.ArrayDeque
import java.util.concurrent.atomic.AtomicInteger

/**
 * Deterministic multi-seed stateful property-based tests for [TunnVpnRuntime].
 *
 * Uses [TunnVpnRuntime]'s test overrides (`nativeApi`, `executorOverride`,
 * `postMainOverride`, `startForegroundServiceOverride`,
 * `isProfileInstalledOverride`) wired to explicit FIFO worker/main queues so
 * lifecycle events, RPCs, and worker/main callbacks can be interleaved in
 * arbitrary deterministic orders across 100 seeds × 80 steps.
 */
class TunnVpnRuntimePbtTest {

    private class SplitMix64(seed: Long) {
        private var state: Long = if (seed == 0L) -7046029254386353131L else seed

        fun nextLong(): Long {
            state += -7046029254386353131L
            var z = state
            z = (z xor (z ushr 30)) * -4658895280553007687L
            z = (z xor (z ushr 27)) * -7723592293110705685L
            return z xor (z ushr 31)
        }

        fun nextInt(bound: Int): Int {
            require(bound > 0)
            return (nextLong() ushr 1).rem(bound).toInt()
        }

        fun nextBoolean(): Boolean = (nextLong() and 1L) == 1L
    }

    private data class CallbackTracker(
        val label: String,
        val count: AtomicInteger = AtomicInteger(0),
    )

    @Test
    fun runtimeStatefulPbtPreservesCallbackResourceAndSplitBrainInvariants() {
        val nodes = listOf("", "tokyo", "london", "paris")
        val exitStatuses = listOf("", "direct", "direct-wan", "peer-relay", "relayed")
        val policies = listOf("", "all", "bypass:86", "only:86")

        for (seed in 1L..100L) {
            TunnVpnRuntime.resetForTest()
            try {
                runSeed(seed, nodes, exitStatuses, policies)
            } finally {
                TunnVpnRuntime.resetForTest()
            }
        }
    }

    private fun runSeed(
        seed: Long,
        nodes: List<String>,
        exitStatuses: List<String>,
        policies: List<String>,
    ) {
        val rng = SplitMix64(seed)
        val workerQueue = ArrayDeque<Runnable>()
        val mainQueue = ArrayDeque<() -> Unit>()
        val trace = mutableListOf<String>()
        val callbacks = mutableListOf<CallbackTracker>()

        // Resource tracking: every native tunId created must be stopped when disconnected,
        // and never double-stopped.
        val nextTunSeq = AtomicInteger(0)
        val nextFdSeq = AtomicInteger(100)
        val liveTunIds = linkedSetOf<String>()
        val stoppedTunIds = mutableSetOf<String>()
        val detachedFds = mutableSetOf<Int>()
        val consumedFds = mutableSetOf<Int>()

        var nextStartSucceeds = true
        var nextProtectSucceeds = true
        var nextSetExitSucceeds = true
        var nextEstablishReturnsNull = false
        var serviceStartRequested = false
        var activeServiceAlive = false
        var registeredStatusCallback: TunnVpnStatusCallback? = null

        val context = mock(Context::class.java)
        `when`(context.applicationContext).thenReturn(context)

        fun makeService(): TunnVpnService {
            val svc = mock(TunnVpnService::class.java)
            `when`(svc.establishTun()).thenAnswer {
                if (nextEstablishReturnsNull) {
                    null
                } else {
                    val fd = nextFdSeq.incrementAndGet()
                    val pfd = mock(ParcelFileDescriptor::class.java)
                    `when`(pfd.detachFd()).thenAnswer {
                        detachedFds.add(fd)
                        fd
                    }
                    pfd
                }
            }
            return svc
        }

        var currentService = makeService()

        TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
            override fun registerProtect(vpnService: VpnService): Boolean = nextProtectSucceeds
            override fun clearProtect() = Unit
            override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean {
                registeredStatusCallback = callback
                return true
            }

            override fun clearStatusCallback() {
                registeredStatusCallback = null
            }

            override fun start(
                fd: Int,
                mtu: Int,
                relay: String,
                user: String,
                keyPEM: String,
                hostKeyLine: String,
                nodesJSON: String,
                exitNode: String,
                routePolicy: String,
                upstreamDNS: String,
            ): String {
                consumedFds.add(fd)
                if (!nextStartSucceeds) {
                    return """{"error":"dial failed"}"""
                }
                val id = "tun-$seed-${nextTunSeq.incrementAndGet()}"
                liveTunIds.add(id)
                val status = if (exitNode.isEmpty()) "" else "direct-wan"
                return """{"id":"$id","node":"$exitNode","status":"$status"}"""
            }

            override fun stop(id: String): String {
                assertFalse(
                    "seed=$seed double-stop of $id; trace=$trace",
                    stoppedTunIds.contains(id),
                )
                liveTunIds.remove(id)
                stoppedTunIds.add(id)
                return """{"ok":true}"""
            }

            override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""

            override fun setExit(id: String, nodeName: String): String {
                if (!nextSetExitSucceeds) {
                    return """{"error":"exit unreachable"}"""
                }
                val st = if (nodeName.isEmpty()) "" else "relayed"
                return """{"ok":true,"node":"$nodeName","status":"$st"}"""
            }

            override fun setRoutePolicy(id: String, policy: String): String =
                """{"ok":true,"policy":"$policy"}"""

            override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""

            override fun status(id: String): String {
                val n = nodes[rng.nextInt(nodes.size)]
                val st = if (n.isEmpty()) "" else exitStatuses[rng.nextInt(exitStatuses.size)]
                val p = policies[rng.nextInt(policies.size)]
                return """{"ok":true,"node":"$n","status":"$st","policy":"$p"}"""
            }
        }

        TunnVpnRuntime.executorOverride = { task -> workerQueue.addLast(task) }
        TunnVpnRuntime.postMainOverride = { block -> mainQueue.addLast(block) }
        TunnVpnRuntime.startForegroundServiceOverride = { _, _ ->
            serviceStartRequested = true
        }
        TunnVpnRuntime.isProfileInstalledOverride = { true }

        val emittedSnapshots = mutableListOf<TunnVpnSnapshot>()
        val listener: (TunnVpnSnapshot) -> Unit = { emittedSnapshots.add(it) }
        TunnVpnRuntime.addListener(listener)

        fun registerCallback(label: String): CallbackTracker {
            val tracker = CallbackTracker(label)
            callbacks.add(tracker)
            return tracker
        }

        fun drainAllQueues() {
            var guard = 0
            while ((workerQueue.isNotEmpty() || mainQueue.isNotEmpty()) && guard < 10_000) {
                guard += 1
                if (workerQueue.isNotEmpty()) {
                    workerQueue.removeFirst().run()
                }
                if (mainQueue.isNotEmpty()) {
                    mainQueue.removeFirst().invoke()
                }
            }
            assertTrue("seed=$seed queues failed to drain; trace=$trace", workerQueue.isEmpty() && mainQueue.isEmpty())
        }

        for (step in 0 until 80) {
            when (rng.nextInt(12)) {
                0 -> {
                    // requestStart
                    val exitNode = nodes[rng.nextInt(nodes.size)]
                    val policy = policies[rng.nextInt(policies.size)]
                    val params = TunnVpnStartParams(
                        relay = "tunn.sh:22",
                        user = "tunn.sh",
                        keyPEM = "TEST-KEY-$seed-$step",
                        hostKeyLine = "ssh-ed25519 AAAA",
                        nodesJSON = "[]",
                        exitNode = exitNode,
                        routePolicy = policy,
                        upstreamDNS = "1.1.1.1:53",
                    )
                    val tracker = registerCallback("start@$step")
                    trace.add("step $step: requestStart(exit=$exitNode, policy=$policy)")
                    TunnVpnRuntime.requestStart(context, params) {
                        tracker.count.incrementAndGet()
                    }
                }

                1 -> {
                    // onServiceStart (only when a service start was requested or OS restarts service)
                    nextEstablishReturnsNull = rng.nextInt(5) == 0
                    nextProtectSucceeds = rng.nextInt(6) != 0
                    nextStartSucceeds = rng.nextInt(4) != 0
                    if (!activeServiceAlive) {
                        currentService = makeService()
                        activeServiceAlive = true
                    }
                    serviceStartRequested = false
                    trace.add(
                        "step $step: onServiceStart(nullTun=$nextEstablishReturnsNull, protect=$nextProtectSucceeds, startOk=$nextStartSucceeds)",
                    )
                    TunnVpnRuntime.onServiceStart(currentService)
                }

                2 -> {
                    // requestStop
                    val tracker = registerCallback("stop@$step")
                    trace.add("step $step: requestStop")
                    TunnVpnRuntime.requestStop(context) {
                        tracker.count.incrementAndGet()
                    }
                }

                3 -> {
                    // onServiceRevoked
                    if (activeServiceAlive) {
                        trace.add("step $step: onServiceRevoked")
                        TunnVpnRuntime.onServiceRevoked(currentService)
                    }
                }

                4 -> {
                    // onServiceDestroyed
                    if (activeServiceAlive) {
                        trace.add("step $step: onServiceDestroyed")
                        val dying = currentService
                        activeServiceAlive = false
                        TunnVpnRuntime.onServiceDestroyed(dying)
                    }
                }

                5 -> {
                    // setExit
                    nextSetExitSucceeds = rng.nextInt(4) != 0
                    val node = nodes[rng.nextInt(nodes.size)]
                    val tracker = registerCallback("setExit@$step")
                    trace.add("step $step: setExit($node, ok=$nextSetExitSucceeds)")
                    TunnVpnRuntime.setExit(node, profileInstalled = true) {
                        tracker.count.incrementAndGet()
                    }
                }

                6 -> {
                    // queryState
                    val tracker = registerCallback("queryState@$step")
                    trace.add("step $step: queryState")
                    TunnVpnRuntime.queryState(profileInstalled = true) {
                        tracker.count.incrementAndGet()
                    }
                }

                7 -> {
                    // onTunStatusChanged (active or stale tunId)
                    val targetId = if (liveTunIds.isNotEmpty() && rng.nextBoolean()) {
                        liveTunIds.last()
                    } else {
                        "tun-stale-$step"
                    }
                    val node = nodes[rng.nextInt(nodes.size)]
                    val st = exitStatuses[rng.nextInt(exitStatuses.size)]
                    trace.add("step $step: onTunStatusChanged($targetId, $node, $st)")
                    registeredStatusCallback?.onStatusChanged(targetId, node, st)
                        ?: TunnVpnRuntime.onTunStatusChanged(targetId, node, st)
                }

                8, 9 -> {
                    // Execute next worker task
                    if (workerQueue.isNotEmpty()) {
                        trace.add("step $step: runWorker(remaining=${workerQueue.size - 1})")
                        workerQueue.removeFirst().run()
                    }
                }

                else -> {
                    // Execute next main-thread task
                    if (mainQueue.isNotEmpty()) {
                        trace.add("step $step: runMain(remaining=${mainQueue.size - 1})")
                        mainQueue.removeFirst().invoke()
                    }
                }
            }

            // Never double-complete any callback at any intermediate step.
            for (cb in callbacks) {
                assertTrue(
                    "seed=$seed step=$step callback ${cb.label} invoked ${cb.count.get()} times (>1); trace=$trace",
                    cb.count.get() <= 1,
                )
            }
        }

        // If a startForegroundService was requested without onServiceStart yet,
        // deliver onServiceStart so no pendingStart is left stranded waiting on Android OS.
        if (serviceStartRequested) {
            if (!activeServiceAlive) {
                currentService = makeService()
                activeServiceAlive = true
            }
            nextEstablishReturnsNull = false
            nextProtectSucceeds = true
            nextStartSucceeds = true
            trace.add("drain: deliver pending onServiceStart")
            TunnVpnRuntime.onServiceStart(currentService)
        }

        // Drain all queued worker and main-thread tasks to quiescence.
        drainAllQueues()

        // Invariant 1: Single-callback guarantee — every registered callback invoked EXACTLY ONCE.
        for (cb in callbacks) {
            assertEquals(
                "seed=$seed callback ${cb.label} must be invoked exactly once; trace=$trace",
                1,
                cb.count.get(),
            )
        }

        // Invariant 2: Every detached TUN fd was handed off to nativeApi.start().
        assertEquals(
            "seed=$seed every detached TUN fd must transfer to nativeApi.start(); trace=$trace",
            detachedFds,
            consumedFds,
        )

        // Invariant 3: No split-brain at quiescence.
        val snap = TunnVpnRuntime.currentSnapshot(profileInstalled = true)
        when (snap.status) {
            TunnVpnStatus.DISCONNECTED -> {
                assertTrue(
                    "seed=$seed DISCONNECTED must have zero live native tunnels, found $liveTunIds; trace=$trace",
                    liveTunIds.isEmpty(),
                )
                assertNull("seed=$seed DISCONNECTED must clear exitNode; trace=$trace", snap.exitNode)
                assertEquals("seed=$seed DISCONNECTED must clear exitStatus; trace=$trace", "", snap.exitStatus)
            }

            TunnVpnStatus.CONNECTED -> {
                assertTrue(
                    "seed=$seed CONNECTED must have an active service; trace=$trace",
                    activeServiceAlive,
                )
                assertEquals(
                    "seed=$seed CONNECTED must have exactly 1 live native tunnel, found $liveTunIds; trace=$trace",
                    1,
                    liveTunIds.size,
                )
            }

            else -> {
                // Any transient CONNECTING without a pending start should not persist after drain.
                assertTrue(
                    "seed=$seed unexpected quiescent status ${snap.status}; trace=$trace",
                    false,
                )
            }
        }

        // Final cleanup stop must leave zero leaked native tunnels and invoke stop callback once.
        val finalStop = CallbackTracker("finalStop")
        TunnVpnRuntime.requestStop(context) { finalStop.count.incrementAndGet() }
        drainAllQueues()
        assertEquals("seed=$seed finalStop callback must fire once", 1, finalStop.count.get())
        assertTrue(
            "seed=$seed final stop must leave zero live native tunnels, found $liveTunIds; trace=$trace",
            liveTunIds.isEmpty(),
        )
        assertEquals(
            "seed=$seed final stop must end DISCONNECTED",
            TunnVpnStatus.DISCONNECTED,
            TunnVpnRuntime.currentSnapshot(profileInstalled = true).status,
        )
        TunnVpnRuntime.removeListener(listener)
    }
}

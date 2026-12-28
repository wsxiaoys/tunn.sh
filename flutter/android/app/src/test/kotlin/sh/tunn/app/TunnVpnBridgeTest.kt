package sh.tunn.app

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.os.ParcelFileDescriptor
import kotlinx.coroutines.async
import kotlinx.coroutines.runBlocking
import org.json.JSONArray
import org.json.JSONObject
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when`
import java.io.File
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class TunnVpnBridgeTest {

    private class FakeVpnController : TunnVpnController {
        private val listeners = mutableSetOf<(TunnVpnSnapshot) -> Unit>()
        var snapshot = TunnVpnSnapshot(
            status = TunnVpnStatus.DISCONNECTED,
            profileInstalled = false,
        )
        var startParams: TunnVpnStartParams? = null
        var startOutcome: Result<TunnVpnSnapshot> = Result.success(
            TunnVpnSnapshot(
                status = TunnVpnStatus.CONNECTED,
                profileInstalled = true,
                exitNode = "tokyo",
                exitStatus = "direct-wan",
                routePolicy = "bypass:86",
            ),
        )
        var stopCount = 0
        var lastUpdatedNodesJson: String? = null
        var lastSetExitNode: String? = null
        var setExitOutcome: Result<TunnVpnSnapshot> = Result.success(
            TunnVpnSnapshot(
                status = TunnVpnStatus.CONNECTED,
                profileInstalled = true,
                exitNode = "london",
                exitStatus = "peer-relay",
                routePolicy = "",
            ),
        )
        var lastRoutePolicy: String? = null
        var lastRewriteHostsJson: String? = null

        override fun addListener(listener: (TunnVpnSnapshot) -> Unit) {
            listeners.add(listener)
        }

        override fun removeListener(listener: (TunnVpnSnapshot) -> Unit) {
            listeners.remove(listener)
        }

        override fun currentSnapshot(profileInstalled: Boolean): TunnVpnSnapshot =
            snapshot.copy(profileInstalled = profileInstalled)

        override fun queryState(profileInstalled: Boolean, callback: (TunnVpnSnapshot) -> Unit) {
            callback(snapshot.copy(profileInstalled = profileInstalled))
        }

        override fun start(params: TunnVpnStartParams, callback: (Result<TunnVpnSnapshot>) -> Unit) {
            startParams = params
            startOutcome.onSuccess { snapshot = it }
            callback(startOutcome)
        }

        override fun stop(callback: () -> Unit) {
            stopCount += 1
            snapshot = TunnVpnSnapshot(
                status = TunnVpnStatus.DISCONNECTED,
                profileInstalled = snapshot.profileInstalled,
            )
            callback()
        }

        override fun updateNodes(nodesJSON: String, callback: (Result<Unit>) -> Unit) {
            lastUpdatedNodesJson = nodesJSON
            callback(Result.success(Unit))
        }

        override fun setExit(
            nodeName: String,
            profileInstalled: Boolean,
            callback: (Result<TunnVpnSnapshot>) -> Unit,
        ) {
            lastSetExitNode = nodeName
            setExitOutcome.onSuccess { snapshot = it.copy(profileInstalled = profileInstalled) }
            callback(setExitOutcome.map { it.copy(profileInstalled = profileInstalled) })
        }

        override fun setRoutePolicy(policy: String, callback: (Result<Unit>) -> Unit) {
            lastRoutePolicy = policy
            callback(Result.success(Unit))
        }

        override fun setRewriteHosts(originsJSON: String, callback: (Result<Unit>) -> Unit) {
            lastRewriteHostsJson = originsJSON
            callback(Result.success(Unit))
        }

        fun emitExternal(next: TunnVpnSnapshot) {
            snapshot = next
            for (listener in listeners.toList()) {
                listener(next)
            }
        }
    }

    @Test
    fun snapshotToBridgeMatchesFlutterContract() {
        val disconnected = TunnVpnSnapshot(
            status = TunnVpnStatus.DISCONNECTED,
            profileInstalled = false,
        ).toBridge()
        assertEquals(BridgeVpnStatus.DISCONNECTED, disconnected.status)
        assertEquals(false, disconnected.profileInstalled)
        assertEquals("", disconnected.exitStatus)
        assertEquals("", disconnected.routePolicy)
        assertNull(disconnected.exitNode)
        assertNull(disconnected.lastError)

        val connected = TunnVpnSnapshot(
            status = TunnVpnStatus.CONNECTED,
            profileInstalled = true,
            exitNode = "tokyo",
            exitStatus = "direct-wan",
            routePolicy = "bypass:86",
            lastError = "transient",
        ).toBridge()
        assertEquals(BridgeVpnStatus.CONNECTED, connected.status)
        assertEquals(true, connected.profileInstalled)
        assertEquals("tokyo", connected.exitNode)
        assertEquals("direct-wan", connected.exitStatus)
        assertEquals("bypass:86", connected.routePolicy)
        assertEquals("transient", connected.lastError)
    }

    @Test
    fun startParamsAndNodesJsonEncoding() {
        val params = TunnVpnStartParams.fromBridge(
            BridgeVpnStartConfig(
                relay = "tunn.sh:22",
                keyPem = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodes = listOf(
                    BridgeVpnNode(name = "tokyo", hostKey = "ssh-ed25519 BBBB"),
                ),
                exitNode = "tokyo",
                routePolicy = "only:86",
                rewriteHosts = listOf("laptop.tunn:22879", "mac.tunn:5173"),
            ),
        )
        assertEquals("tunn.sh:22", params.relay)
        assertEquals("KEY", params.keyPEM)
        assertEquals("ssh-ed25519 AAAA", params.hostKeyLine)
        assertEquals("tokyo", params.exitNode)
        assertEquals("only:86", params.routePolicy)

        val arr = JSONArray(params.nodesJSON)
        assertEquals(1, arr.length())
        assertEquals("tokyo", arr.getJSONObject(0).getString("name"))
        assertEquals("ssh-ed25519 BBBB", arr.getJSONObject(0).getString("host_key"))

        val rewriteArr = JSONArray(params.rewriteHostsJSON)
        assertEquals(2, rewriteArr.length())
        assertEquals("laptop.tunn:22879", rewriteArr.getString(0))
        assertEquals("mac.tunn:5173", rewriteArr.getString(1))

        assertEquals("[]", TunnVpnStartParams.encodeNodesJson(emptyList()))
        assertEquals("[]", TunnVpnStartParams.encodeStringListJson(emptyList()))
    }

    @Test
    fun jsonParsersHandleSuccessAndErrors() {
        val startOk = TunnVpnJson.parseStart("""{"id":"tun-1","node":"tokyo","status":"direct-wan"}""")
        assertTrue(startOk.ok)
        assertEquals("tun-1", startOk.id)
        assertEquals("tokyo", startOk.node)
        assertEquals("direct-wan", startOk.status)

        val startErr = TunnVpnJson.parseStart("""{"error":"dial failed"}""")
        assertFalse(startErr.ok)
        assertEquals("dial failed", startErr.error)

        val exitOk = TunnVpnJson.parseSetExit("""{"ok":true,"node":"london","status":"peer-relay"}""")
        assertTrue(exitOk.ok)
        assertEquals("london", exitOk.node)
        assertEquals("peer-relay", exitOk.status)

        val statusOk = TunnVpnJson.parseStatus("""{"ok":true,"node":"london","status":"peer-relay","policy":"bypass:86"}""")
        assertTrue(statusOk.ok)
        assertEquals("london", statusOk.node)
        assertEquals("bypass:86", statusOk.policy)

        val statusOmittedPolicy = TunnVpnJson.parseStatus("""{"ok":true,"node":"london","status":"peer-relay"}""")
        assertTrue(statusOmittedPolicy.ok)
        assertNull(statusOmittedPolicy.policy)

        val statusNullPolicy = TunnVpnJson.parseStatus("""{"ok":true,"node":"london","status":"peer-relay","policy":null}""")
        assertTrue(statusNullPolicy.ok)
        assertNull(statusNullPolicy.policy)

        val statusEmptyPolicy = TunnVpnJson.parseStatus("""{"ok":true,"node":"london","status":"peer-relay","policy":""}""")
        assertTrue(statusEmptyPolicy.ok)
        assertEquals("", statusEmptyPolicy.policy)

        val statusMissingOk = TunnVpnJson.parseStatus("""{"node":"london","status":"peer-relay"}""")
        assertFalse(statusMissingOk.ok)

        val badJson = TunnVpnJson.parseOk("not-json")
        assertFalse(badJson.ok)
        assertTrue(badJson.error!!.isNotEmpty())
    }

    @Test
    fun installProfileAlreadyInstalledAndPermissionFlow() = runBlocking {
        val controller = FakeVpnController()
        var prepareIntent: Intent? = null
        val launched = mutableListOf<Pair<Intent, Int>>()
        val events = mutableListOf<BridgeVpnSnapshot>()
        val bridge = TunnVpnBridge(
            prepareVpn = { prepareIntent },
            launchPrepareIntent = { intent, code -> launched.add(intent to code) },
            controller = controller,
            postMain = { it() },
            onStateChangedOverride = { events.add(it) },
        )

        // Already granted when prepareVpn() returns null.
        assertEquals(BridgeVpnInstallResult.ALREADY_INSTALLED, bridge.installProfile())
        assertTrue(launched.isEmpty())

        // Needs user confirmation: grant -> INSTALLED and emits snapshot.
        prepareIntent = mock(Intent::class.java)
        val grantDeferred = async { bridge.installProfile() }
        // Yield so installProfile launches the intent and suspends.
        kotlinx.coroutines.yield()
        assertEquals(1, launched.size)
        assertEquals(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, launched[0].second)

        assertTrue(bridge.onActivityResult(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, Activity.RESULT_OK))
        assertEquals(BridgeVpnInstallResult.INSTALLED, grantDeferred.await())
        assertEquals(true, events.last().profileInstalled)

        // Denied -> DENIED.
        val denyDeferred = async { bridge.installProfile() }
        kotlinx.coroutines.yield()
        assertTrue(bridge.onActivityResult(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, Activity.RESULT_CANCELED))
        assertEquals(BridgeVpnInstallResult.DENIED, denyDeferred.await())

        bridge.detach()
    }

    @Test
    fun hostApiLifecycleAndExternalDisconnectEvent() = runBlocking {
        val controller = FakeVpnController()
        var installed = false
        val events = mutableListOf<BridgeVpnSnapshot>()
        val bridge = TunnVpnBridge(
            prepareVpn = { if (installed) null else mock(Intent::class.java) },
            launchPrepareIntent = { _, _ -> },
            controller = controller,
            postMain = { it() },
            onStateChangedOverride = { events.add(it) },
        )

        // Start fails with not_installed before permission is granted.
        try {
            bridge.start(
                BridgeVpnStartConfig(
                    relay = "tunn.sh:22",
                    keyPem = "PEM",
                    hostKeyLine = "",
                    nodes = emptyList(),
                    exitNode = "tokyo",
                    routePolicy = "",
                    rewriteHosts = emptyList(),
                ),
            )
            fail("Expected VpnBridgeError(not_installed)")
        } catch (err: VpnBridgeError) {
            assertEquals("not_installed", err.code)
        }

        // Grant permission and start.
        installed = true
        val startSnap = bridge.start(
            BridgeVpnStartConfig(
                relay = "tunn.sh:22",
                keyPem = "PEM",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodes = listOf(BridgeVpnNode(name = "tokyo", hostKey = "ssh-ed25519 BBBB")),
                exitNode = "tokyo",
                routePolicy = "bypass:86",
                rewriteHosts = listOf("laptop.tunn:22879"),
            ),
        )
        assertEquals(BridgeVpnStatus.CONNECTED, startSnap.status)
        assertEquals("tokyo", startSnap.exitNode)
        assertEquals("direct-wan", startSnap.exitStatus)
        assertEquals("tokyo", controller.startParams?.exitNode)
        assertEquals("""["laptop.tunn:22879"]""", controller.startParams?.rewriteHostsJSON)

        // updateNodes, setExit, setRoutePolicy, setRewriteHosts, debug log no-ops.
        bridge.updateNodes(listOf(BridgeVpnNode(name = "london", hostKey = "k")))
        assertEquals("london", JSONArray(controller.lastUpdatedNodesJson).getJSONObject(0).getString("name"))

        val exitSnap = bridge.setExit("london")
        assertEquals("london", controller.lastSetExitNode)
        assertEquals("london", exitSnap.exitNode)

        bridge.setRoutePolicy("only:86")
        assertEquals("only:86", controller.lastRoutePolicy)

        bridge.setRewriteHosts(listOf("laptop.tunn:22879", "mac.tunn:3000"))
        val rewriteJson = JSONArray(controller.lastRewriteHostsJson)
        assertEquals(2, rewriteJson.length())
        assertEquals("laptop.tunn:22879", rewriteJson.getString(0))
        assertEquals("mac.tunn:3000", rewriteJson.getString(1))

        assertNull(bridge.configureDebugLog(true))
        bridge.clearDebugLog()

        // State listener forwards external disconnect (e.g. VpnService.onRevoke()).
        controller.emitExternal(
            TunnVpnSnapshot(
                status = TunnVpnStatus.DISCONNECTED,
                profileInstalled = false,
                exitNode = null,
                exitStatus = "",
            ),
        )
        val disconnectedEvent = events.last()
        assertEquals(BridgeVpnStatus.DISCONNECTED, disconnectedEvent.status)
        assertEquals(false, disconnectedEvent.profileInstalled)
        assertNull(disconnectedEvent.exitNode)
        assertEquals("", disconnectedEvent.exitStatus)

        // Stop.
        bridge.stop()
        assertEquals(1, controller.stopCount)

        bridge.detach()
    }

    @Test
    fun installProfileReturnsUnavailableWhenPrepareVpnThrows() = runBlocking {
        val controller = FakeVpnController()
        val bridge = TunnVpnBridge(
            prepareVpn = { throw SecurityException("VPN disabled by policy") },
            launchPrepareIntent = { _, _ -> },
            controller = controller,
            postMain = { it() },
        )

        try {
            bridge.installProfile()
            fail("Expected VpnBridgeError(unavailable)")
        } catch (err: VpnBridgeError) {
            assertEquals("unavailable", err.code)
        }

        val stateSnap = bridge.getState()
        assertEquals(false, stateSnap.profileInstalled)

        try {
            bridge.start(
                BridgeVpnStartConfig(
                    relay = "tunn.sh:22",
                    keyPem = "PEM",
                    hostKeyLine = "",
                    nodes = emptyList(),
                    exitNode = "tokyo",
                    routePolicy = "",
                    rewriteHosts = emptyList(),
                ),
            )
            fail("Expected VpnBridgeError(not_installed)")
        } catch (err: VpnBridgeError) {
            assertEquals("not_installed", err.code)
        }
    }

    @Test
    fun runtimeSupersedesStaleStartOnOverlappingStopAndSuppressesStaleServiceStop() {
        TunnVpnRuntime.resetForTest()
        try {
            val startEntered = CountDownLatch(1)
            val releaseStart = CountDownLatch(1)
            val stoppedIds = mutableListOf<String>()
            val workerQueue = mutableListOf<Runnable>()
            val mainQueue = mutableListOf<() -> Unit>()

            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String {
                    startEntered.countDown()
                    releaseStart.await(5, TimeUnit.SECONDS)
                    return """{"id":"tun-stale","node":"tokyo","status":"direct-wan"}"""
                }

                override fun stop(id: String): String {
                    synchronized(stoppedIds) { stoppedIds.add(id) }
                    return """{"ok":true}"""
                }

                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = """{"ok":true}"""
            }

            TunnVpnRuntime.postMainOverride = { block -> synchronized(mainQueue) { mainQueue.add(block) } }
            TunnVpnRuntime.executorOverride = { task -> synchronized(workerQueue) { workerQueue.add(task) } }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)

            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)

            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "",
            )

            // 1. Start (gen 1) and run its worker on a background thread so it blocks in nativeApi.start().
            var start1Outcome: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { start1Outcome = it }
            TunnVpnRuntime.onServiceStart(service)
            val start1Worker = synchronized(workerQueue) { workerQueue.removeAt(0) }
            val t = Thread(start1Worker)
            t.start()
            assertTrue(startEntered.await(5, TimeUnit.SECONDS))

            // 2. While gen 1 is blocked inside nativeApi.start(), requestStop (gen 2) arrives.
            var stopDone = false
            TunnVpnRuntime.requestStop(context) { stopDone = true }
            val stopWorker = synchronized(workerQueue) { workerQueue.removeAt(0) }

            // 3. Release gen 1: it must detect superseding, immediately stop "tun-stale",
            //    and fail gen 1's callback without transitioning to CONNECTED.
            releaseStart.countDown()
            t.join(5_000)

            synchronized(stoppedIds) {
                assertEquals(listOf("tun-stale"), stoppedIds)
            }
            assertEquals(TunnVpnStatus.CONNECTING, TunnVpnRuntime.currentSnapshot(true).status)

            // 4. Run gen 2's stop worker (queues stopForegroundAndSelf on mainQueue),
            //    then start gen 3 BEFORE draining mainQueue — stale stop must NOT kill the service!
            stopWorker.run()
            assertEquals(TunnVpnStatus.DISCONNECTED, TunnVpnRuntime.currentSnapshot(true).status)

            TunnVpnRuntime.requestStart(context, params) {}
            val queuedMain = synchronized(mainQueue) {
                val copy = mainQueue.toList()
                mainQueue.clear()
                copy
            }
            for (block in queuedMain) {
                block()
            }

            assertTrue(stopDone)
            assertTrue(start1Outcome?.isFailure == true)
            verify(service, never()).stopForegroundAndSelf()
            assertEquals(TunnVpnStatus.CONNECTING, TunnVpnRuntime.currentSnapshot(true).status)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun queryStateClearsStaleExitNodeAndStatusWhenTunnelIsDirect() {
        TunnVpnRuntime.resetForTest()
        try {
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"id":"tun-direct","node":"tokyo","status":"direct-wan"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = """{"ok":true,"node":"","status":"","policy":""}"""
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)

            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)

            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "",
            )

            var started: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { started = it }
            TunnVpnRuntime.onServiceStart(service)
            assertTrue(started?.isSuccess == true)
            assertEquals("tokyo", TunnVpnRuntime.currentSnapshot(true).exitNode)
            assertEquals("direct-wan", TunnVpnRuntime.currentSnapshot(true).exitStatus)

            var queried: TunnVpnSnapshot? = null
            TunnVpnRuntime.queryState(profileInstalled = true) { queried = it }

            assertEquals(TunnVpnStatus.CONNECTED, queried?.status)
            assertNull(queried?.exitNode)
            assertEquals("", queried?.exitStatus)
            assertNull(TunnVpnRuntime.currentSnapshot(true).exitNode)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).exitStatus)
            verify(service).updateNotification(null)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun onTunStatusChangedUpdatesAndEmitsOnlyWhenMatchingAndChanged() {
        TunnVpnRuntime.resetForTest()
        try {
            var registeredCallback: TunnVpnStatusCallback? = null
            var clearStatusCalls = 0
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean {
                    registeredCallback = callback
                    return true
                }

                override fun clearStatusCallback() {
                    clearStatusCalls += 1
                    registeredCallback = null
                }

                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"id":"tun-live","node":"tokyo","status":"direct-wan"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = """{"ok":true,"node":"tokyo","status":"direct-wan","policy":""}"""
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)

            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)

            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val snapshots = mutableListOf<TunnVpnSnapshot>()
            TunnVpnRuntime.addListener { snapshots.add(it) }

            // Disconnected / not-CONNECTED: callback must be ignored.
            TunnVpnRuntime.onTunStatusChanged("tun-live", "tokyo", "peer-relay")
            assertTrue(snapshots.isEmpty())

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "",
            )

            var started: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { started = it }
            TunnVpnRuntime.onServiceStart(service)
            assertTrue(started?.isSuccess == true)
            assertTrue(registeredCallback != null)
            snapshots.clear()

            // Mismatched tunId must be ignored.
            registeredCallback!!.onStatusChanged("tun-other", "tokyo", "peer-relay")
            assertTrue(snapshots.isEmpty())
            assertEquals("direct-wan", TunnVpnRuntime.currentSnapshot(true).exitStatus)

            // Duplicate status must not re-emit.
            registeredCallback!!.onStatusChanged("tun-live", "tokyo", "direct-wan")
            assertTrue(snapshots.isEmpty())

            // Matching tunId with changed status updates state and emits exactly one snapshot.
            registeredCallback!!.onStatusChanged("tun-live", "tokyo", "peer-relay")
            assertEquals(1, snapshots.size)
            assertEquals("tokyo", snapshots[0].exitNode)
            assertEquals("peer-relay", snapshots[0].exitStatus)
            assertEquals("peer-relay", TunnVpnRuntime.currentSnapshot(true).exitStatus)

            // Node cleared by Go updates exitNode to null, updates notification, and emits once.
            registeredCallback!!.onStatusChanged("tun-live", "", "idle")
            assertEquals(2, snapshots.size)
            assertNull(snapshots[1].exitNode)
            assertEquals("idle", snapshots[1].exitStatus)
            verify(service).updateNotification(null)

            // Stopping clears the status callback and ignores subsequent calls.
            TunnVpnRuntime.requestStop(context) {}
            assertEquals(1, clearStatusCalls)
            snapshots.clear()
            TunnVpnRuntime.onTunStatusChanged("tun-live", "tokyo", "direct-wan")
            assertTrue(snapshots.isEmpty())
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun setRoutePolicyDoesNotMutateCacheBeforeSuccessOrWhenInactive() {
        TunnVpnRuntime.resetForTest()
        try {
            var policyReply: () -> String = { """{"ok":true,"policy":"bypass:86"}""" }
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"id":"tun-policy","node":"tokyo","status":"direct-wan"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = policyReply()
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = """{"ok":true}"""
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            // 1. Inactive tunnel: must fail and leave cached routePolicy unchanged.
            var inactiveResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("only:86") { inactiveResult = it }
            assertTrue(inactiveResult?.isFailure == true)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)
            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "initial:1",
            )
            TunnVpnRuntime.requestStart(context, params) {}
            TunnVpnRuntime.onServiceStart(service)
            assertEquals("initial:1", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // 2. Native RPC returns ok=false: must fail and preserve "initial:1".
            policyReply = { """{"ok":false,"error":"invalid policy"}""" }
            var errResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("bad") { errResult = it }
            assertTrue(errResult?.isFailure == true)
            assertEquals("initial:1", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // 3. Native RPC throws: must fail and preserve "initial:1".
            policyReply = { throw RuntimeException("jni boom") }
            var throwResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("throw") { throwResult = it }
            assertTrue(throwResult?.isFailure == true)
            assertEquals("initial:1", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // 4. Native RPC succeeds with explicit policy: updates cache to response policy.
            policyReply = { """{"ok":true,"policy":"bypass:86"}""" }
            var okResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("only:86") { okResult = it }
            assertTrue(okResult?.isSuccess == true)
            assertEquals("bypass:86", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // 5. Native RPC succeeds with ok=true and no policy field: falls back to requested policy.
            policyReply = { """{"ok":true}""" }
            var fallbackResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("only:86") { fallbackResult = it }
            assertTrue(fallbackResult?.isSuccess == true)
            assertEquals("only:86", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // 6. Native RPC canonicalizes "all" to explicit empty policy "": clears cached routePolicy.
            policyReply = { """{"ok":true,"policy":""}""" }
            var canonicalEmptyResult: Result<Unit>? = null
            TunnVpnRuntime.setRoutePolicy("all") { canonicalEmptyResult = it }
            assertTrue(canonicalEmptyResult?.isSuccess == true)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).routePolicy)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun startRejectsEmptyOrBlankKeyPemWithoutLaunchingController() = runBlocking {
        val controller = FakeVpnController()
        val bridge = TunnVpnBridge(
            prepareVpn = { null },
            launchPrepareIntent = { _, _ -> },
            controller = controller,
            postMain = { it() },
        )

        for (badKey in listOf("", "   ")) {
            try {
                bridge.start(
                    BridgeVpnStartConfig(
                        relay = "tunn.sh:22",
                        keyPem = badKey,
                        hostKeyLine = "",
                        nodes = emptyList(),
                        exitNode = "tokyo",
                        routePolicy = "bypass:86",
                        rewriteHosts = emptyList(),
                    ),
                )
                fail("Expected VpnBridgeError(bad_args) for keyPem='$badKey'")
            } catch (err: VpnBridgeError) {
                assertEquals("bad_args", err.code)
            }
        }
        assertNull(controller.startParams)
        bridge.detach()
    }

    @Test
    fun queryStatePreservesRoutePolicyWhenOmittedAndClearsWhenExplicitlyEmpty() {
        TunnVpnRuntime.resetForTest()
        try {
            var statusReply: () -> String = { """{"ok":true,"node":"tokyo","status":"direct-wan"}""" }
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"id":"tun-qpol","node":"tokyo","status":"direct-wan"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = statusReply()
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)
            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "bypass:86",
            )
            TunnVpnRuntime.requestStart(context, params) {}
            TunnVpnRuntime.onServiceStart(service)
            assertEquals("bypass:86", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // Status payload omitting "policy" must preserve cached "bypass:86".
            var omittedSnap: TunnVpnSnapshot? = null
            TunnVpnRuntime.queryState(true) { omittedSnap = it }
            assertEquals("bypass:86", omittedSnap?.routePolicy)
            assertEquals("bypass:86", TunnVpnRuntime.currentSnapshot(true).routePolicy)

            // Status payload with explicit "policy":"" must clear cached routePolicy to Global.
            statusReply = { """{"ok":true,"node":"tokyo","status":"direct-wan","policy":""}""" }
            var clearedSnap: TunnVpnSnapshot? = null
            TunnVpnRuntime.queryState(true) { clearedSnap = it }
            assertEquals("", clearedSnap?.routePolicy)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).routePolicy)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun setExitFailureReconcilesExitNodeNotificationAndSnapshot() {
        TunnVpnRuntime.resetForTest()
        try {
            var setExitReply: () -> String = { """{"error":"dial failed"}""" }
            var statusReply: () -> String = { """{"ok":true,"node":"","status":"idle","policy":"bypass:86"}""" }
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"id":"tun-exit-err","node":"tokyo","status":"direct-wan"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = setExitReply()
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = statusReply()
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)
            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val snapshots = mutableListOf<TunnVpnSnapshot>()
            TunnVpnRuntime.addListener { snapshots.add(it) }

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "bypass:86",
            )
            TunnVpnRuntime.requestStart(context, params) {}
            TunnVpnRuntime.onServiceStart(service)
            snapshots.clear()

            // 1. Go dropped back to Direct on failed setExit -> clears exitNode, updates notification & listeners.
            var failedOutcome: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.setExit("london", profileInstalled = true) { failedOutcome = it }
            assertTrue(failedOutcome?.isFailure == true)
            val afterDrop = TunnVpnRuntime.currentSnapshot(true)
            assertNull(afterDrop.exitNode)
            assertEquals("idle", afterDrop.exitStatus)
            assertEquals("bypass:86", afterDrop.routePolicy)
            verify(service).updateNotification(null)
            assertEquals(1, snapshots.size)
            assertNull(snapshots[0].exitNode)
            assertEquals("idle", snapshots[0].exitStatus)

            // 2. Re-select tokyo, then fail setExit while status() also errors -> fallback clears to Direct.
            setExitReply = { """{"ok":true,"node":"tokyo","status":"direct-wan"}""" }
            TunnVpnRuntime.setExit("tokyo", profileInstalled = true) {}
            assertEquals("tokyo", TunnVpnRuntime.currentSnapshot(true).exitNode)
            snapshots.clear()

            setExitReply = { """{"error":"udp blocked"}""" }
            statusReply = { """{"error":"status failed"}""" }
            var fallbackOutcome: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.setExit("london", profileInstalled = true) { fallbackOutcome = it }
            assertTrue(fallbackOutcome?.isFailure == true)
            assertNull(TunnVpnRuntime.currentSnapshot(true).exitNode)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).exitStatus)
            assertEquals(1, snapshots.size)
            assertNull(snapshots[0].exitNode)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

    @Test
    fun startFailuresResetRoutePolicyCleanly() {
        TunnVpnRuntime.resetForTest()
        try {
            var startFgThrows = true
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() = Unit
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() = Unit
                override fun start(
                    fd: Int,
                    mtu: Int,
                    relay: String,
                    keyPEM: String,
                    hostKeyLine: String,
                    nodesJSON: String,
                    exitNode: String,
                    routePolicy: String,
                    upstreamDNS: String,
                ): String = """{"error":"native start failed"}"""

                override fun stop(id: String): String = """{"ok":true}"""
                override fun updateNodes(id: String, nodesJSON: String): String = """{"ok":true}"""
                override fun setExit(id: String, nodeName: String): String = """{"ok":true}"""
                override fun setRoutePolicy(id: String, policy: String): String = """{"ok":true}"""
                override fun setRewriteHosts(id: String, originsJSON: String): String = """{"ok":true}"""
                override fun status(id: String): String = """{"ok":true}"""
            }

            TunnVpnRuntime.postMainOverride = { it() }
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ ->
                if (startFgThrows) throw IllegalStateException("fg start rejected")
            }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)
            val service = mock(TunnVpnService::class.java)
            `when`(service.establishTun()).thenReturn(pfd)

            val snapshots = mutableListOf<TunnVpnSnapshot>()
            TunnVpnRuntime.addListener { snapshots.add(it) }

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "bypass:86",
            )

            // 1. Foreground service launch failure resets routePolicy.
            var fgOutcome: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { fgOutcome = it }
            assertTrue(fgOutcome?.isFailure == true)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).routePolicy)
            assertEquals("", snapshots.last().routePolicy)

            // 2. Native start failure (failPendingStart) resets routePolicy.
            startFgThrows = false
            snapshots.clear()
            var nativeOutcome: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { nativeOutcome = it }
            TunnVpnRuntime.onServiceStart(service)
            assertTrue(nativeOutcome?.isFailure == true)
            assertEquals("", TunnVpnRuntime.currentSnapshot(true).routePolicy)
            assertEquals("", snapshots.last().routePolicy)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }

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

    @Test
    fun tunFfiGoldenContractMatchesKotlinParsers() {
        val doc = loadContractFixture("testdata/contracts/tun_ffi.json")
        assertEquals("tun_ffi", doc.getString("contract"))

        val validStatusesJson = doc.getJSONArray("valid_exit_statuses")
        val validStatuses = (0 until validStatusesJson.length()).map { validStatusesJson.getString(it) }.toSet()
        assertTrue(validStatuses.contains("direct-wan"))
        assertTrue(validStatuses.contains("peer-relay"))
        assertTrue(validStatuses.contains("direct"))
        assertTrue(validStatuses.contains("idle"))
        assertTrue(validStatuses.contains("UDP blocked"))

        val startRows = doc.getJSONArray("start")
        assertTrue(startRows.length() >= 3)
        for (i in 0 until startRows.length()) {
            val row = startRows.getJSONObject(i)
            val wire = row.getJSONObject("wire")
            val expectOk = row.getBoolean("expect_ok")
            val parsed = TunnVpnJson.parseStart(wire.toString())
            assertEquals("start/${row.getString("name")}", expectOk, parsed.ok)
            if (expectOk) {
                assertEquals(wire.getString("id"), parsed.id)
                val wantNode = wire.getString("node").takeIf { it.isNotEmpty() }
                assertEquals(wantNode, parsed.node)
                assertEquals(wire.getString("status"), parsed.status)
                assertTrue("status ${parsed.status} not in valid_exit_statuses", validStatuses.contains(parsed.status))
                assertNull(parsed.error)
            } else {
                assertEquals(wire.getString("error"), parsed.error)
            }
        }

        val setExitRows = doc.getJSONArray("set_exit")
        assertTrue(setExitRows.length() >= 3)
        for (i in 0 until setExitRows.length()) {
            val row = setExitRows.getJSONObject(i)
            val wire = row.getJSONObject("wire")
            val expectOk = row.getBoolean("expect_ok")
            val parsed = TunnVpnJson.parseSetExit(wire.toString())
            assertEquals("set_exit/${row.getString("name")}", expectOk, parsed.ok)
            if (expectOk) {
                val wantNode = wire.getString("node").takeIf { it.isNotEmpty() }
                assertEquals(wantNode, parsed.node)
                assertEquals(wire.getString("status"), parsed.status)
                assertTrue("status ${parsed.status} not in valid_exit_statuses", validStatuses.contains(parsed.status))
                assertNull(parsed.error)
            } else {
                assertEquals(wire.getString("error"), parsed.error)
            }
        }

        val policyRows = doc.getJSONArray("set_route_policy")
        assertTrue(policyRows.length() >= 2)
        for (i in 0 until policyRows.length()) {
            val row = policyRows.getJSONObject(i)
            val wire = row.getJSONObject("wire")
            val expectOk = row.getBoolean("expect_ok")
            val parsed = TunnVpnJson.parseOk(wire.toString())
            assertEquals("set_route_policy/${row.getString("name")}", expectOk, parsed.ok)
            if (expectOk) {
                assertEquals(wire.getString("policy"), parsed.policy)
                assertNull(parsed.error)
            } else {
                assertEquals(wire.getString("error"), parsed.error)
            }
        }

        val statusRows = doc.getJSONArray("status")
        assertTrue(statusRows.length() >= 3)
        for (i in 0 until statusRows.length()) {
            val row = statusRows.getJSONObject(i)
            val wire = row.getJSONObject("wire")
            val expectOk = row.getBoolean("expect_ok")
            val parsed = TunnVpnJson.parseStatus(wire.toString())
            assertEquals("status/${row.getString("name")}", expectOk, parsed.ok)
            if (expectOk) {
                val wantNode = wire.getString("node").takeIf { it.isNotEmpty() }
                assertEquals(wantNode, parsed.node)
                assertEquals(wire.getString("status"), parsed.status)
                assertTrue("status ${parsed.status} not in valid_exit_statuses", validStatuses.contains(parsed.status))
                assertEquals(wire.getString("policy"), parsed.policy)
                assertNull(parsed.error)
            } else {
                assertEquals(wire.getString("error"), parsed.error)
            }
        }

        val nodesRows = doc.getJSONArray("nodes_json")
        assertTrue(nodesRows.length() >= 2)
        for (i in 0 until nodesRows.length()) {
            val row = nodesRows.getJSONObject(i)
            val name = row.getString("name")
            val rawNodes = row.getJSONArray("nodes")
            val expectedWire = row.getJSONArray("wire")
            val bridgeNodes = (0 until rawNodes.length()).map { idx ->
                val item = rawNodes.getJSONObject(idx)
                BridgeVpnNode(
                    name = item.getString("name"),
                    hostKey = item.getString("host_key"),
                )
            }
            val encoded = TunnVpnStartParams.encodeNodesJson(bridgeNodes)
            val gotArr = JSONArray(encoded)
            assertEquals("nodes_json/$name length", expectedWire.length(), gotArr.length())
            for (idx in 0 until expectedWire.length()) {
                val gotObj = gotArr.getJSONObject(idx)
                val wantObj = expectedWire.getJSONObject(idx)
                assertEquals("nodes_json/$name[$idx] key count", 2, gotObj.length())
                assertEquals("nodes_json/$name[$idx] name", wantObj.getString("name"), gotObj.getString("name"))
                assertEquals("nodes_json/$name[$idx] host_key", wantObj.getString("host_key"), gotObj.getString("host_key"))
            }
        }

        val okRows = doc.getJSONArray("ok")
        assertTrue(okRows.length() >= 2)
        for (i in 0 until okRows.length()) {
            val row = okRows.getJSONObject(i)
            val wire = row.getJSONObject("wire")
            val expectOk = row.getBoolean("expect_ok")
            val parsed = TunnVpnJson.parseOk(wire.toString())
            assertEquals("ok/${row.getString("name")}", expectOk, parsed.ok)
            if (expectOk) {
                assertNull(parsed.error)
            } else {
                assertEquals(wire.getString("error"), parsed.error)
            }
        }
    }
}

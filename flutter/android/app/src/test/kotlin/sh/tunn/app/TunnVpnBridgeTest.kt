package sh.tunn.app

import android.app.Activity
import android.content.Context
import android.content.Intent
import android.net.VpnService
import android.os.ParcelFileDescriptor
import io.flutter.plugin.common.EventChannel
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel
import org.json.JSONArray
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when`
import java.util.concurrent.CountDownLatch
import java.util.concurrent.TimeUnit

class TunnVpnBridgeTest {

    private class RecordingResult : MethodChannel.Result {
        var successValue: Any? = null
        var successCalled = false
        var errorCode: String? = null
        var errorMessage: String? = null
        var notImplementedCalled = false

        override fun success(result: Any?) {
            successCalled = true
            successValue = result
        }

        override fun error(errorCode: String, errorMessage: String?, errorDetails: Any?) {
            this.errorCode = errorCode
            this.errorMessage = errorMessage
        }

        override fun notImplemented() {
            notImplementedCalled = true
        }
    }

    private class RecordingEventSink : EventChannel.EventSink {
        val events = mutableListOf<Any?>()
        override fun success(event: Any?) {
            events.add(event)
        }

        override fun error(errorCode: String?, errorMessage: String?, errorDetails: Any?) = Unit
        override fun endOfStream() = Unit
    }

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
                exitStatus = "direct_wan",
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
                exitStatus = "relayed",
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
    fun snapshotToMapMatchesFlutterContract() {
        val disconnected = TunnVpnSnapshot(
            status = TunnVpnStatus.DISCONNECTED,
            profileInstalled = false,
        ).toMap()
        assertEquals("disconnected", disconnected["status"])
        assertEquals(false, disconnected["profileInstalled"])
        assertEquals("", disconnected["exitStatus"])
        assertEquals("", disconnected["routePolicy"])
        assertFalse(disconnected.containsKey("exitNode"))
        assertFalse(disconnected.containsKey("lastError"))

        val connected = TunnVpnSnapshot(
            status = TunnVpnStatus.CONNECTED,
            profileInstalled = true,
            exitNode = "tokyo",
            exitStatus = "direct_wan",
            routePolicy = "bypass:86",
            lastError = "transient",
        ).toMap()
        assertEquals("connected", connected["status"])
        assertEquals(true, connected["profileInstalled"])
        assertEquals("tokyo", connected["exitNode"])
        assertEquals("direct_wan", connected["exitStatus"])
        assertEquals("bypass:86", connected["routePolicy"])
        assertEquals("transient", connected["lastError"])
    }

    @Test
    fun startParamsAndNodesJsonEncoding() {
        val params = TunnVpnStartParams.fromMap(
            mapOf(
                "relay" to "tunn.sh:22",
                "user" to "",
                "keyPEM" to "KEY",
                "hostKeyLine" to "ssh-ed25519 AAAA",
                "nodes" to listOf(
                    mapOf("name" to "tokyo", "host_key" to "ssh-ed25519 BBBB"),
                ),
                "exitNode" to "tokyo",
                "routePolicy" to "only:86",
                "upstreamDNS" to "1.1.1.1:53",
                "rewriteHosts" to listOf("laptop.tunn:22879", "mac.tunn:5173"),
            ),
        )!!
        assertEquals("tunn.sh:22", params.relay)
        assertEquals("tunn.sh", params.user)
        assertEquals("KEY", params.keyPEM)
        assertEquals("ssh-ed25519 AAAA", params.hostKeyLine)
        assertEquals("tokyo", params.exitNode)
        assertEquals("only:86", params.routePolicy)
        assertEquals("1.1.1.1:53", params.upstreamDNS)

        val arr = JSONArray(params.nodesJSON)
        assertEquals(1, arr.length())
        assertEquals("tokyo", arr.getJSONObject(0).getString("name"))
        assertEquals("ssh-ed25519 BBBB", arr.getJSONObject(0).getString("host_key"))

        val rewriteArr = JSONArray(params.rewriteHostsJSON)
        assertEquals(2, rewriteArr.length())
        assertEquals("laptop.tunn:22879", rewriteArr.getString(0))
        assertEquals("mac.tunn:5173", rewriteArr.getString(1))

        assertEquals("[]", TunnVpnStartParams.encodeNodesJson(null))
        assertEquals("[]", TunnVpnStartParams.encodeStringListJson(null))
    }

    @Test
    fun jsonParsersHandleSuccessAndErrors() {
        val startOk = TunnVpnJson.parseStart("""{"id":"tun-1","node":"tokyo","status":"direct_wan"}""")
        assertTrue(startOk.ok)
        assertEquals("tun-1", startOk.id)
        assertEquals("tokyo", startOk.node)
        assertEquals("direct_wan", startOk.status)

        val startErr = TunnVpnJson.parseStart("""{"error":"dial failed"}""")
        assertFalse(startErr.ok)
        assertEquals("dial failed", startErr.error)

        val exitOk = TunnVpnJson.parseSetExit("""{"ok":true,"node":"london","status":"relayed"}""")
        assertTrue(exitOk.ok)
        assertEquals("london", exitOk.node)
        assertEquals("relayed", exitOk.status)

        val statusOk = TunnVpnJson.parseStatus("""{"ok":true,"node":"london","status":"relayed","policy":"bypass:86"}""")
        assertTrue(statusOk.ok)
        assertEquals("london", statusOk.node)
        assertEquals("bypass:86", statusOk.policy)

        val badJson = TunnVpnJson.parseOk("not-json")
        assertFalse(badJson.ok)
        assertTrue(badJson.error!!.isNotEmpty())
    }

    @Test
    fun installProfileAlreadyInstalledAndPermissionFlow() {
        val controller = FakeVpnController()
        var prepareIntent: Intent? = null
        val launched = mutableListOf<Pair<Intent, Int>>()
        val bridge = TunnVpnBridge(
            prepareVpn = { prepareIntent },
            launchPrepareIntent = { intent, code -> launched.add(intent to code) },
            controller = controller,
            postMain = { it() },
        )

        // Already granted when prepareVpn() returns null.
        val resAlready = RecordingResult()
        bridge.onMethodCall(MethodCall("installProfile", null), resAlready)
        assertTrue(resAlready.successCalled)
        assertEquals("already_installed", resAlready.successValue)
        assertTrue(launched.isEmpty())

        // Needs user confirmation: grant -> "installed" and emits snapshot.
        prepareIntent = mock(Intent::class.java)
        val sink = RecordingEventSink()
        bridge.onListen(null, sink)
        val resInstall = RecordingResult()
        bridge.onMethodCall(MethodCall("installProfile", null), resInstall)
        assertFalse(resInstall.successCalled)
        assertEquals(1, launched.size)
        assertEquals(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, launched[0].second)

        assertTrue(bridge.onActivityResult(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, Activity.RESULT_OK))
        assertTrue(resInstall.successCalled)
        assertEquals("installed", resInstall.successValue)
        @Suppress("UNCHECKED_CAST")
        val lastEvent = sink.events.last() as Map<String, Any>
        assertEquals(true, lastEvent["profileInstalled"])

        // Denied -> "denied".
        val resDenied = RecordingResult()
        bridge.onMethodCall(MethodCall("installProfile", null), resDenied)
        assertTrue(bridge.onActivityResult(TunnVpnBridge.VPN_PREPARE_REQUEST_CODE, Activity.RESULT_CANCELED))
        assertEquals("denied", resDenied.successValue)
    }

    @Test
    fun methodChannelLifecycleAndExternalDisconnectEvent() {
        val controller = FakeVpnController()
        var installed = false
        val bridge = TunnVpnBridge(
            prepareVpn = { if (installed) null else mock(Intent::class.java) },
            launchPrepareIntent = { _, _ -> },
            controller = controller,
            postMain = { it() },
        )

        // Start fails with not_installed before permission is granted.
        val resNotInstalled = RecordingResult()
        bridge.onMethodCall(
            MethodCall("start", mapOf("relay" to "tunn.sh:22", "exitNode" to "tokyo")),
            resNotInstalled,
        )
        assertEquals("not_installed", resNotInstalled.errorCode)

        // Grant permission and start.
        installed = true
        val resStart = RecordingResult()
        bridge.onMethodCall(
            MethodCall(
                "start",
                mapOf(
                    "relay" to "tunn.sh:22",
                    "user" to "tunn.sh",
                    "keyPEM" to "PEM",
                    "hostKeyLine" to "ssh-ed25519 AAAA",
                    "nodes" to listOf(mapOf("name" to "tokyo", "host_key" to "ssh-ed25519 BBBB")),
                    "exitNode" to "tokyo",
                    "routePolicy" to "bypass:86",
                    "rewriteHosts" to listOf("laptop.tunn:22879"),
                ),
            ),
            resStart,
        )
        assertTrue(resStart.successCalled)
        @Suppress("UNCHECKED_CAST")
        val startMap = resStart.successValue as Map<String, Any>
        assertEquals("connected", startMap["status"])
        assertEquals("tokyo", startMap["exitNode"])
        assertEquals("direct_wan", startMap["exitStatus"])
        assertEquals("tokyo", controller.startParams?.exitNode)
        assertEquals("""["laptop.tunn:22879"]""", controller.startParams?.rewriteHostsJSON)

        // updateNodes, setExit, setRoutePolicy, setRewriteHosts.
        val resNodes = RecordingResult()
        bridge.onMethodCall(
            MethodCall("updateNodes", mapOf("nodes" to listOf(mapOf("name" to "london", "host_key" to "k")))),
            resNodes,
        )
        assertTrue(resNodes.successCalled)
        assertEquals("london", JSONArray(controller.lastUpdatedNodesJson).getJSONObject(0).getString("name"))

        val resExit = RecordingResult()
        bridge.onMethodCall(MethodCall("setExit", mapOf("node" to "london")), resExit)
        assertTrue(resExit.successCalled)
        assertEquals("london", controller.lastSetExitNode)
        @Suppress("UNCHECKED_CAST")
        assertEquals("london", (resExit.successValue as Map<String, Any>)["exitNode"])

        val resPolicy = RecordingResult()
        bridge.onMethodCall(MethodCall("setRoutePolicy", mapOf("policy" to "only:86")), resPolicy)
        assertTrue(resPolicy.successCalled)
        assertEquals("only:86", controller.lastRoutePolicy)

        val resRewrite = RecordingResult()
        bridge.onMethodCall(
            MethodCall("setRewriteHosts", mapOf("origins" to listOf("laptop.tunn:22879", "mac.tunn:3000"))),
            resRewrite,
        )
        assertTrue(resRewrite.successCalled)
        val rewriteJson = JSONArray(controller.lastRewriteHostsJson)
        assertEquals(2, rewriteJson.length())
        assertEquals("laptop.tunn:22879", rewriteJson.getString(0))
        assertEquals("mac.tunn:3000", rewriteJson.getString(1))

        // Event stream forwards external disconnect (e.g. VpnService.onRevoke()).
        val sink = RecordingEventSink()
        bridge.onListen(null, sink)
        controller.emitExternal(
            TunnVpnSnapshot(
                status = TunnVpnStatus.DISCONNECTED,
                profileInstalled = false,
                exitNode = null,
                exitStatus = "",
            ),
        )
        @Suppress("UNCHECKED_CAST")
        val disconnectedEvent = sink.events.last() as Map<String, Any>
        assertEquals("disconnected", disconnectedEvent["status"])
        assertEquals(false, disconnectedEvent["profileInstalled"])
        assertNull(disconnectedEvent["exitNode"])
        assertEquals("", disconnectedEvent["exitStatus"])

        // Stop.
        val resStop = RecordingResult()
        bridge.onMethodCall(MethodCall("stop", null), resStop)
        assertTrue(resStop.successCalled)
        assertEquals(1, controller.stopCount)

        bridge.onCancel(null)
    }

    @Test
    fun installProfileReturnsUnavailableWhenPrepareVpnThrows() {
        val controller = FakeVpnController()
        val bridge = TunnVpnBridge(
            prepareVpn = { throw SecurityException("VPN disabled by policy") },
            launchPrepareIntent = { _, _ -> },
            controller = controller,
            postMain = { it() },
        )

        val resInstall = RecordingResult()
        bridge.onMethodCall(MethodCall("installProfile", null), resInstall)
        assertFalse(resInstall.successCalled)
        assertEquals("unavailable", resInstall.errorCode)

        val resState = RecordingResult()
        bridge.onMethodCall(MethodCall("getState", null), resState)
        assertTrue(resState.successCalled)
        @Suppress("UNCHECKED_CAST")
        assertEquals(false, (resState.successValue as Map<String, Any>)["profileInstalled"])

        val resStart = RecordingResult()
        bridge.onMethodCall(
            MethodCall("start", mapOf("relay" to "tunn.sh:22", "exitNode" to "tokyo")),
            resStart,
        )
        assertEquals("not_installed", resStart.errorCode)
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
                    startEntered.countDown()
                    releaseStart.await(5, TimeUnit.SECONDS)
                    return """{"id":"tun-stale","node":"tokyo","status":"direct_wan"}"""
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
                user = "tunn.sh",
                keyPEM = "KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "tokyo",
                routePolicy = "",
                upstreamDNS = "",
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
}

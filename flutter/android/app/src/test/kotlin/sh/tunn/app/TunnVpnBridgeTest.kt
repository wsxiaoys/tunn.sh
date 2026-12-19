package sh.tunn.app

import android.app.Activity
import android.content.Intent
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

        assertEquals("[]", TunnVpnStartParams.encodeNodesJson(null))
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

        // updateNodes, setExit, setRoutePolicy.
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
}

package sh.tunn.app

import android.content.Context
import android.net.VpnService
import android.os.ParcelFileDescriptor
import org.junit.Assert.assertTrue
import org.mockito.Mockito.mock
import org.mockito.Mockito.`when`
import java.util.ArrayDeque

internal class FakeTunnVpnNativeApi : TunnVpnNativeApi {
    var registeredStatusCallback: TunnVpnStatusCallback? = null
    var clearProtectCalls: Int = 0
    var clearStatusCalls: Int = 0
    var registeredHardwareCallback: TunnHardwareKeyCallback? = null
    var hardwareCallbackRegisterCalls: Int = 0
    var clearHardwareCallbackCalls: Int = 0
    val stoppedIds = mutableListOf<String>()
    val notifiedNetworkChangeIds = mutableListOf<String>()

    var onRegisterProtect: (VpnService) -> Boolean = { true }
    var onClearProtect: () -> Unit = {}
    var onRegisterStatusCallback: (TunnVpnStatusCallback) -> Boolean = { true }
    var onClearStatusCallback: () -> Unit = {}
    var onStart: (
        fd: Int,
        mtu: Int,
        relay: String,
        keyPEM: String,
        hostKeyLine: String,
        nodesJSON: String,
        exitNode: String,
        routePolicy: String,
        upstreamDNS: String,
    ) -> String = { _, _, _, _, _, _, exitNode, _, _ ->
        val st = if (exitNode.isEmpty()) "" else "direct-wan"
        """{"id":"tun-1","node":"$exitNode","status":"$st"}"""
    }
    var onStop: (id: String) -> String = { """{"ok":true}""" }
    var onUpdateNodes: (id: String, nodesJSON: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetExit: (id: String, nodeName: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetRoutePolicy: (id: String, policy: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetRewriteHosts: (id: String, originsJSON: String) -> String = { _, _ -> """{"ok":true}""" }
    var onNotifyNetworkChange: (id: String) -> String = { """{"ok":true}""" }
    var onStatus: (id: String) -> String = { """{"ok":true}""" }

    override fun registerProtect(vpnService: VpnService): Boolean = onRegisterProtect(vpnService)

    override fun clearProtect() {
        clearProtectCalls += 1
        onClearProtect()
    }

    override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean {
        registeredStatusCallback = callback
        return onRegisterStatusCallback(callback)
    }

    override fun clearStatusCallback() {
        clearStatusCalls += 1
        registeredStatusCallback = null
        onClearStatusCallback()
    }

    override fun registerHardwareCallbacks(callback: TunnHardwareKeyCallback): Boolean {
        hardwareCallbackRegisterCalls += 1
        registeredHardwareCallback = callback
        return true
    }

    override fun clearHardwareCallbacks() {
        clearHardwareCallbackCalls += 1
        registeredHardwareCallback = null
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
    ): String = onStart(fd, mtu, relay, keyPEM, hostKeyLine, nodesJSON, exitNode, routePolicy, upstreamDNS)

    override fun stop(id: String): String {
        synchronized(stoppedIds) { stoppedIds.add(id) }
        return onStop(id)
    }

    override fun updateNodes(id: String, nodesJSON: String): String = onUpdateNodes(id, nodesJSON)

    override fun setExit(id: String, nodeName: String): String = onSetExit(id, nodeName)

    override fun setRoutePolicy(id: String, policy: String): String = onSetRoutePolicy(id, policy)

    override fun setRewriteHosts(id: String, originsJSON: String): String = onSetRewriteHosts(id, originsJSON)

    override fun notifyNetworkChange(id: String): String {
        synchronized(notifiedNetworkChangeIds) { notifiedNetworkChangeIds.add(id) }
        return onNotifyNetworkChange(id)
    }

    override fun status(id: String): String = onStatus(id)
}

internal class VpnRuntimeHarness(queued: Boolean = false) {
    val nativeApi = FakeTunnVpnNativeApi()
    val workerQueue = ArrayDeque<Runnable>()
    val mainQueue = ArrayDeque<() -> Unit>()
    val context: Context = mock(Context::class.java).also {
        `when`(it.applicationContext).thenReturn(it)
    }
    val service: TunnVpnService = makeService(fd = 42)

    init {
        TunnVpnRuntime.nativeApi = nativeApi
        if (queued) {
            TunnVpnRuntime.executorOverride = { task -> synchronized(workerQueue) { workerQueue.addLast(task) } }
            TunnVpnRuntime.postMainOverride = { block -> synchronized(mainQueue) { mainQueue.addLast(block) } }
        } else {
            TunnVpnRuntime.executorOverride = { it.run() }
            TunnVpnRuntime.postMainOverride = { it() }
        }
        TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
        TunnVpnRuntime.isProfileInstalledOverride = { true }
    }

    fun makeService(
        fd: Int = 42,
        establish: (() -> ParcelFileDescriptor?)? = null,
    ): TunnVpnService {
        val svc = mock(TunnVpnService::class.java)
        `when`(svc.applicationContext).thenReturn(context)
        if (establish != null) {
            `when`(svc.establishTun()).thenAnswer { establish() }
        } else {
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(fd)
            `when`(svc.establishTun()).thenReturn(pfd)
        }
        return svc
    }

    fun drain(maxSteps: Int = 10_000, failureMessage: String = "queues failed to drain") {
        var guard = 0
        while ((workerQueue.isNotEmpty() || mainQueue.isNotEmpty()) && guard < maxSteps) {
            guard += 1
            if (workerQueue.isNotEmpty()) {
                workerQueue.removeFirst().run()
            }
            if (mainQueue.isNotEmpty()) {
                mainQueue.removeFirst().invoke()
            }
        }
        assertTrue(failureMessage, workerQueue.isEmpty() && mainQueue.isEmpty())
    }

    fun defaultParams(
        exitNode: String = "tokyo",
        routePolicy: String = "",
        keyPEM: String = "KEY",
    ): TunnVpnStartParams = TunnVpnStartParams(
        relay = "tunn.sh:22",
        keyPEM = keyPEM,
        hostKeyLine = "ssh-ed25519 AAAA",
        nodesJSON = "[]",
        exitNode = exitNode,
        routePolicy = routePolicy,
    )
}

internal inline fun withVpnRuntimeHarness(
    queued: Boolean = false,
    block: VpnRuntimeHarness.() -> Unit,
) {
    TunnVpnRuntime.resetForTest()
    try {
        VpnRuntimeHarness(queued = queued).block()
    } finally {
        TunnVpnRuntime.resetForTest()
    }
}

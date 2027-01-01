package sh.tunn.app

import android.content.Context
import android.net.VpnService
import android.os.ParcelFileDescriptor
import org.json.JSONObject
import org.junit.Assert.assertTrue
import org.mockito.ArgumentMatchers.any
import org.mockito.Mockito.mock
import org.mockito.Mockito.`when`
import java.util.ArrayDeque

internal const val DEFAULT_TEST_NETWORK_CONFIG_JSON = """{"ok":true,"mtu":1360,"local_address":"198.18.0.2","prefix_length":15,"subnet_mask":"255.254.0.0","dns_address":"198.18.0.1","excluded_ipv4_cidrs":["10.0.0.0/8","172.16.0.0/12","192.168.0.0/16","127.0.0.0/8","169.254.0.0/16"],"included_ipv4_cidrs":["0.0.0.0/5","8.0.0.0/7","11.0.0.0/8"]}"""

internal val DEFAULT_TEST_NETWORK_CONFIG: TunnVpnNetworkConfig =
    TunnVpnJson.parseNetworkConfig(DEFAULT_TEST_NETWORK_CONFIG_JSON).getOrThrow()

internal fun anyNetworkConfig(): TunnVpnNetworkConfig =
    any(TunnVpnNetworkConfig::class.java) ?: DEFAULT_TEST_NETWORK_CONFIG

internal class FakeTunnVpnNativeApi : TunnVpnNativeApi {
    var registeredStatusCallback: TunnVpnStatusCallback? = null
    var clearProtectCalls: Int = 0
    var clearStatusCalls: Int = 0
    var registeredHardwareCallback: TunnHardwareKeyCallback? = null
    var hardwareCallbackRegisterCalls: Int = 0
    var clearHardwareCallbackCalls: Int = 0
    val stoppedIds = mutableListOf<String>()
    val setUpstreamDnsCalls = mutableListOf<Pair<String, String>>()
    val notifiedNetworkChangeIds = mutableListOf<String>()
    val setRewriteHostsCalls = mutableListOf<Pair<String, String>>()
    val setPlatformInterfacesCalls = mutableListOf<String>()
    val setNat64PrefixCalls = mutableListOf<String>()

    var onRegisterProtect: (VpnService) -> Boolean = { true }
    var onClearProtect: () -> Unit = {}
    var onRegisterStatusCallback: (TunnVpnStatusCallback) -> Boolean = { true }
    var onClearStatusCallback: () -> Unit = {}
    var onNetworkConfig: () -> String = { DEFAULT_TEST_NETWORK_CONFIG_JSON }
    var onStartJson: (
        fd: Int,
        keyPEM: String,
        configJSON: String,
    ) -> String = { _, _, configJSON ->
        val cfg = runCatching { JSONObject(configJSON) }.getOrNull()
        val exitNode = cfg?.optString("exit_node", "").orEmpty()
        val policy = cfg?.optString("route_policy", "").orEmpty()
        val st = if (exitNode.isEmpty()) "idle" else "direct-wan"
        JSONObject()
            .put("ok", true)
            .put("id", "tun-1")
            .put("node", exitNode)
            .put("status", st)
            .put("policy", policy)
            .toString()
    }
    var onStop: (id: String) -> String = { """{"ok":true}""" }
    var onUpdateNodes: (id: String, nodesJSON: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetExit: (id: String, nodeName: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetRoutePolicy: (id: String, policy: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetRewriteHosts: (id: String, originsJSON: String) -> String = { _, _ -> """{"ok":true}""" }
    var onSetUpstreamDNS: (id: String, upstreamDNS: String) -> String = { _, _ -> """{"ok":true}""" }
    var onNotifyNetworkChange: (id: String) -> String = { """{"ok":true}""" }
    var onStatus: (id: String) -> String = { """{"ok":true}""" }
    var onSetPlatformInterfaces: (interfacesJSON: String) -> String = { """{"ok":true}""" }
    var onSetNat64Prefix: (prefix: String) -> String = { """{"ok":true}""" }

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

    override fun networkConfig(): String = onNetworkConfig()

    override fun startJson(fd: Int, keyPEM: String, configJSON: String): String =
        onStartJson(fd, keyPEM, configJSON)

    override fun stop(id: String): String {
        synchronized(stoppedIds) { stoppedIds.add(id) }
        return onStop(id)
    }

    override fun updateNodes(id: String, nodesJSON: String): String = onUpdateNodes(id, nodesJSON)

    override fun setExit(id: String, nodeName: String): String = onSetExit(id, nodeName)

    override fun setRoutePolicy(id: String, policy: String): String = onSetRoutePolicy(id, policy)

    override fun setRewriteHosts(id: String, originsJSON: String): String {
        synchronized(setRewriteHostsCalls) { setRewriteHostsCalls.add(id to originsJSON) }
        return onSetRewriteHosts(id, originsJSON)
    }

    override fun setUpstreamDNS(id: String, upstreamDNS: String): String {
        synchronized(setUpstreamDnsCalls) { setUpstreamDnsCalls.add(id to upstreamDNS) }
        return onSetUpstreamDNS(id, upstreamDNS)
    }

    override fun notifyNetworkChange(id: String): String {
        synchronized(notifiedNetworkChangeIds) { notifiedNetworkChangeIds.add(id) }
        return onNotifyNetworkChange(id)
    }

    override fun status(id: String): String = onStatus(id)

    override fun setPlatformInterfaces(interfacesJSON: String): String {
        synchronized(setPlatformInterfacesCalls) { setPlatformInterfacesCalls.add(interfacesJSON) }
        return onSetPlatformInterfaces(interfacesJSON)
    }

    override fun setNat64Prefix(prefix: String): String {
        synchronized(setNat64PrefixCalls) { setNat64PrefixCalls.add(prefix) }
        return onSetNat64Prefix(prefix)
    }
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
        establish: ((TunnVpnNetworkConfig) -> ParcelFileDescriptor?)? = null,
    ): TunnVpnService {
        val svc = mock(TunnVpnService::class.java)
        `when`(svc.applicationContext).thenReturn(context)
        if (establish != null) {
            `when`(svc.establishTun(anyNetworkConfig())).thenAnswer { inv ->
                establish(inv.getArgument(0))
            }
        } else {
            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(fd)
            `when`(svc.establishTun(anyNetworkConfig())).thenReturn(pfd)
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
        nodesJSON: String = "[]",
        rewriteHostsJSON: String = "[]",
    ): TunnVpnStartParams = TunnVpnStartParams(
        relay = "tunn.sh:22",
        keyPEM = keyPEM,
        hostKeyLine = "ssh-ed25519 AAAA",
        nodesJSON = nodesJSON,
        exitNode = exitNode,
        routePolicy = routePolicy,
        rewriteHostsJSON = rewriteHostsJSON,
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

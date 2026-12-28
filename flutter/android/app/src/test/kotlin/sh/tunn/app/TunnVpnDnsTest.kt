package sh.tunn.app

import android.content.Context
import android.net.VpnService
import android.os.ParcelFileDescriptor
import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.`when`
import java.net.InetAddress
import java.util.ArrayDeque

class TunnVpnDnsTest {
    @Test
    fun formatUpstreamDnsFiltersLoopAndPreservesDualStackOrder() {
        val raw = listOf(
            InetAddress.getByName("198.18.0.1"),       // TUN virtual DNS -> skip
            InetAddress.getByName("198.18.0.2"),       // TUN local IP -> skip
            InetAddress.getByName("198.19.42.10"),     // Fake-IP subnet -> skip
            InetAddress.getByName("127.0.0.1"),        // loopback -> skip
            InetAddress.getByName("::1"),              // IPv6 loopback -> skip
            InetAddress.getByName("0.0.0.0"),          // unspecified -> skip
            InetAddress.getByName("::"),               // unspecified -> skip
            InetAddress.getByName("fe80::1"),          // link-local -> skip
            InetAddress.getByName("169.254.1.1"),      // IPv4 link-local -> skip
            InetAddress.getByName("224.0.0.251"),      // multicast -> skip
            InetAddress.getByName("192.168.1.1"),      // keep #1
            InetAddress.getByName("2606:4700:4700::1111"), // keep #2
            InetAddress.getByName("192.168.1.1"),      // duplicate -> skip
        )

        val formatted = TunnVpnService.formatUpstreamDNS(raw)
        assertEquals("192.168.1.1:53,[2606:4700:4700:0:0:0:0:1111]:53,default", formatted)
    }

    @Test
    fun formatUpstreamDnsReturnsEmptyWhenOnlyLoopOrUnusable() {
        val raw = listOf(
            InetAddress.getByName("198.18.0.1"),
            InetAddress.getByName("127.0.0.1"),
            InetAddress.getByName("::1"),
            InetAddress.getByName("fe80::1"),
        )
        assertEquals("", TunnVpnService.formatUpstreamDNS(raw))
        assertEquals("", TunnVpnService.formatUpstreamDNS(emptyList()))
    }

    @Test
    fun runtimePassesSystemUpstreamDnsCapturedBeforeEstablishTun() {
        TunnVpnRuntime.resetForTest()
        try {
            val workerQueue = ArrayDeque<Runnable>()
            val mainQueue = ArrayDeque<() -> Unit>()
            val events = mutableListOf<String>()
            var capturedUpstreamDns: String? = null

            val context = mock(Context::class.java)
            `when`(context.applicationContext).thenReturn(context)

            val pfd = mock(ParcelFileDescriptor::class.java)
            `when`(pfd.detachFd()).thenReturn(42)

            val service = mock(TunnVpnService::class.java)
            `when`(service.applicationContext).thenReturn(context)
            `when`(service.establishTun()).thenAnswer {
                events.add("establishTun")
                pfd
            }

            TunnVpnRuntime.detectUpstreamDnsOverride = {
                events.add("detectDns")
                "192.168.1.1:53,[2001:4860:4860::8888]:53,default"
            }
            TunnVpnRuntime.nativeApi = object : TunnVpnNativeApi {
                override fun registerProtect(vpnService: VpnService): Boolean = true
                override fun clearProtect() {}
                override fun registerStatusCallback(callback: TunnVpnStatusCallback): Boolean = true
                override fun clearStatusCallback() {}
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
                    events.add("nativeStart")
                    capturedUpstreamDns = upstreamDNS
                    return "{\"id\":\"tun-dns\",\"node\":\"\",\"status\":\"idle\"}"
                }
                override fun stop(id: String): String = "{\"ok\":true}"
                override fun updateNodes(id: String, nodesJSON: String): String = "{\"ok\":true}"
                override fun setExit(id: String, nodeName: String): String = "{\"ok\":true}"
                override fun setRoutePolicy(id: String, policy: String): String = "{\"ok\":true}"
                override fun setRewriteHosts(id: String, originsJSON: String): String = "{\"ok\":true}"
                override fun status(id: String): String = "{\"ok\":true}"
            }
            TunnVpnRuntime.executorOverride = { workerQueue.addLast(it) }
            TunnVpnRuntime.postMainOverride = { mainQueue.addLast(it) }
            TunnVpnRuntime.startForegroundServiceOverride = { _, _ -> }
            TunnVpnRuntime.isProfileInstalledOverride = { true }

            val params = TunnVpnStartParams(
                relay = "tunn.sh:22",
                user = "tunn.sh",
                keyPEM = "TEST-KEY",
                hostKeyLine = "ssh-ed25519 AAAA",
                nodesJSON = "[]",
                exitNode = "",
                routePolicy = "all",
            )
            var startResult: Result<TunnVpnSnapshot>? = null
            TunnVpnRuntime.requestStart(context, params) { startResult = it }
            TunnVpnRuntime.onServiceStart(service)
            while (workerQueue.isNotEmpty() || mainQueue.isNotEmpty()) {
                if (workerQueue.isNotEmpty()) workerQueue.removeFirst().run()
                if (mainQueue.isNotEmpty()) mainQueue.removeFirst().invoke()
            }

            assertTrue(startResult?.isSuccess == true)
            assertEquals("192.168.1.1:53,[2001:4860:4860::8888]:53,default", capturedUpstreamDns)
            assertEquals(listOf("detectDns", "establishTun", "nativeStart"), events)
        } finally {
            TunnVpnRuntime.resetForTest()
        }
    }
}

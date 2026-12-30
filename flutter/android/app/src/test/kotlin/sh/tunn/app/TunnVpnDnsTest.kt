package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentMatchers.any
import org.mockito.ArgumentMatchers.anyBoolean
import org.mockito.ArgumentMatchers.anyInt
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.doAnswer
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when`
import java.net.InetAddress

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
    fun runtimePassesSystemUpstreamDnsCapturedBeforeEstablishTun() = withVpnRuntimeHarness(queued = true) {
        val events = mutableListOf<String>()
        var capturedUpstreamDns: String? = null

        val pfd = mock(android.os.ParcelFileDescriptor::class.java)
        `when`(pfd.detachFd()).thenReturn(42)
        val svc = makeService {
            events.add("establishTun")
            pfd
        }

        TunnVpnRuntime.detectUpstreamDnsOverride = {
            events.add("detectDns")
            "192.168.1.1:53,[2001:4860:4860::8888]:53,default"
        }
        nativeApi.onStart = { _, _, _, _, _, _, _, _, upstreamDNS ->
            events.add("nativeStart")
            capturedUpstreamDns = upstreamDNS
            """{"id":"tun-dns","node":"","status":"idle"}"""
        }

        var startResult: Result<TunnVpnSnapshot>? = null
        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "", routePolicy = "all", keyPEM = "TEST-KEY")) {
            startResult = it
        }
        TunnVpnRuntime.onServiceStart(svc)
        drain()

        assertTrue(startResult?.isSuccess == true)
        assertEquals("192.168.1.1:53,[2001:4860:4860::8888]:53,default", capturedUpstreamDns)
        assertEquals(listOf("detectDns", "establishTun", "nativeStart"), events)
    }

    @Test
    fun computeIncludedIpv4RoutesExcludesPrivateSubnetsAndCoversFullSpaceExactly() {
        val excluded = TunnVpnService.EXCLUDED_IPV4_ROUTES
        val included = TunnVpnService.computeIncludedIpv4Routes(excluded)
        assertTrue(included.isNotEmpty())

        fun contains(cidrs: List<Ipv4Cidr>, ip: String): Boolean {
            val addr = TunnVpnService.ipv4ToLong(ip)
            return cidrs.any { cidr ->
                val base = TunnVpnService.ipv4ToLong(cidr.address)
                val size = 1L shl (32 - cidr.prefixLength)
                addr in base until (base + size)
            }
        }

        // All 5 iOS-matching excluded ranges must be excluded.
        for (ip in listOf(
            "10.0.0.0", "10.0.0.1", "10.255.255.255",
            "127.0.0.0", "127.0.0.1", "127.255.255.255",
            "169.254.0.0", "169.254.1.1", "169.254.255.255",
            "172.16.0.0", "172.20.1.5", "172.31.255.255",
            "192.168.0.0", "192.168.1.1", "192.168.255.255",
        )) {
            assertFalse("expected $ip to be excluded", contains(included, ip))
        }

        // Adjacent public IPs, Fake-IP/DNS (198.18.0.0/15), and internet IPs must be included.
        for (ip in listOf(
            "0.0.0.0", "1.1.1.1", "8.8.8.8",
            "9.255.255.255", "11.0.0.0",
            "126.255.255.255", "128.0.0.0",
            "169.253.255.255", "169.255.0.0",
            "172.15.255.255", "172.32.0.0",
            "192.167.255.255", "192.169.0.0",
            "198.18.0.1", "198.18.0.2", "198.19.255.254",
            "255.255.255.255",
        )) {
            assertTrue("expected $ip to be included", contains(included, ip))
        }

        // Union of included + excluded must partition 0..0xFFFFFFFF with zero overlap or gap.
        val allRanges = (included + excluded).map { cidr ->
            val base = TunnVpnService.ipv4ToLong(cidr.address)
            val size = 1L shl (32 - cidr.prefixLength)
            assertEquals("CIDR ${cidr.address}/${cidr.prefixLength} must be aligned", 0L, base % size)
            base to (base + size - 1L)
        }.sortedBy { it.first }
        var expectedStart = 0L
        for ((start, end) in allRanges) {
            assertEquals("no gap or overlap at $expectedStart", expectedStart, start)
            expectedStart = end + 1L
        }
        assertEquals(0x1_0000_0000L, expectedStart)
    }

    @Test
    fun configureRoutesUsesExcludeRouteOnApi33PlusAndSplitRoutesBelowApi33() {
        val builder33 = mock(VpnService.Builder::class.java)
        TunnVpnService.configureRoutes(builder33, sdkInt = Build.VERSION_CODES.TIRAMISU)
        verify(builder33).addRoute("0.0.0.0", 0)
        verify(builder33, times(TunnVpnService.EXCLUDED_IPV4_ROUTES.size))
            .excludeRoute(any(IpPrefix::class.java))

        val builder32 = mock(VpnService.Builder::class.java)
        TunnVpnService.configureRoutes(builder32, sdkInt = Build.VERSION_CODES.TIRAMISU - 1)
        val expectedSplit = TunnVpnService.computeIncludedIpv4Routes()
        verify(builder32, never()).addRoute("0.0.0.0", 0)
        verify(builder32, times(expectedSplit.size)).addRoute(anyString(), anyInt())
        verify(builder32, never()).excludeRoute(any(IpPrefix::class.java))
    }

    @Test
    fun configureMeteredSetsUnmeteredOnApi29PlusAndSkipsBelowApi29() {
        for (sdkInt in listOf(Build.VERSION_CODES.Q, Build.VERSION_CODES.TIRAMISU, 35)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureMetered(builder, sdkInt = sdkInt)
            verify(builder, times(1)).setMetered(false)
            verify(builder, never()).setMetered(true)
        }

        for (sdkInt in listOf(Build.VERSION_CODES.N, Build.VERSION_CODES.P)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureMetered(builder, sdkInt = sdkInt)
            verify(builder, never()).setMetered(anyBoolean())
        }
    }

    @Test
    fun configureTunBuilderConfiguresMeteredAndPreservesAppRoutingInvariants() {
        for (sdkInt in listOf(Build.VERSION_CODES.Q, Build.VERSION_CODES.TIRAMISU, 35)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureTunBuilder(builder, sdkInt = sdkInt)

            verify(builder).setSession("tunn.sh")
            verify(builder).setMtu(TunnVpnService.VPN_MTU)
            verify(builder).addAddress(TunnVpnService.VPN_ADDRESS, TunnVpnService.VPN_PREFIX_LENGTH)
            verify(builder).addDnsServer(TunnVpnService.VPN_DNS)
            verify(builder).setBlocking(false)
            verify(builder, times(1)).setMetered(false)
            verify(builder, never()).setMetered(true)
            verify(builder, never()).addDisallowedApplication(anyString())
            verify(builder, never()).setUnderlyingNetworks(any())
        }

        for (sdkInt in listOf(Build.VERSION_CODES.N, Build.VERSION_CODES.P)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureTunBuilder(builder, sdkInt = sdkInt)

            verify(builder).setSession("tunn.sh")
            verify(builder).setMtu(TunnVpnService.VPN_MTU)
            verify(builder).addAddress(TunnVpnService.VPN_ADDRESS, TunnVpnService.VPN_PREFIX_LENGTH)
            verify(builder).addDnsServer(TunnVpnService.VPN_DNS)
            verify(builder).setBlocking(false)
            verify(builder, never()).setMetered(anyBoolean())
            verify(builder, never()).addDisallowedApplication(anyString())
            verify(builder, never()).setUnderlyingNetworks(any())
        }
    }

    @Test
    fun networkRoamTrackerHandlesWifiCellularSwitchesAndIgnoresVpnTransport() {
        var roamCount = 0
        val tracker = TunnVpnNetworkRoamTracker { roamCount += 1 }

        // Seed baseline with Wi-Fi (handle 10). Initial callback for handle 10 must not roam.
        tracker.seedBaseline(10L)
        tracker.onAvailable(10L, isVpn = false, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_WIFI)
        tracker.onLinkPropertiesChanged(10L, isVpn = false, linkSignature = "wlan0|192.168.1.10/24")
        assertEquals(0, roamCount)

        // VPN interface callbacks must NEVER trigger a roam loop.
        tracker.onAvailable(99L, isVpn = true, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_ETHERNET)
        tracker.onCapabilitiesChanged(99L, isVpn = true, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_ETHERNET)
        tracker.onLinkPropertiesChanged(99L, isVpn = true, linkSignature = "tun0|198.18.0.2/15")
        tracker.onLost(99L)
        assertEquals(0, roamCount)

        // Make-before-break Wi-Fi -> Cellular: Cellular comes up while Wi-Fi is still up (no roam yet),
        // then Wi-Fi drops -> active physical switches to Cellular -> roam #1!
        tracker.onAvailable(20L, isVpn = false, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_CELLULAR)
        assertEquals(0, roamCount)
        tracker.onLost(10L)
        assertEquals(1, roamCount)

        // Duplicate capabilities update on active Cellular does not re-trigger roam.
        tracker.onCapabilitiesChanged(20L, isVpn = false, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_CELLULAR)
        assertEquals(1, roamCount)

        // Cellular -> Wi-Fi: higher-priority Wi-Fi arrives -> roam #2, dropping old Cellular does not duplicate.
        tracker.onAvailable(30L, isVpn = false, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_WIFI)
        assertEquals(2, roamCount)
        tracker.onLost(20L)
        assertEquals(2, roamCount)

        // Link IP change on active Wi-Fi -> roam #3.
        tracker.onLinkPropertiesChanged(30L, isVpn = false, linkSignature = "wlan0|192.168.1.50/24")
        assertEquals(2, roamCount) // first signature recorded for handle 30
        tracker.onLinkPropertiesChanged(30L, isVpn = false, linkSignature = "wlan0|10.0.5.12/24")
        assertEquals(3, roamCount)

        // Total offline then reconnect (even with reused handle) -> roam #4.
        tracker.onLost(30L)
        assertEquals(3, roamCount)
        tracker.onAvailable(30L, isVpn = false, hasInternet = true, transportPriority = TunnVpnNetworkRoamTracker.PRIORITY_WIFI)
        assertEquals(4, roamCount)
    }

    @Test
    fun runtimeOnPhysicalNetworkChangedInvokesNotifyNetworkChangeOnlyWhenConnected() = withVpnRuntimeHarness(queued = true) {
        val svc = makeService(fd = 77)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 1234L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "" }
        nativeApi.onStart = { _, _, _, _, _, _, _, _, _ ->
            """{"id":"tun-roam","node":"tokyo","status":"direct-wan"}"""
        }

        // Disconnected: roam callback must be a no-op.
        TunnVpnRuntime.onPhysicalNetworkChanged()
        drain()
        assertTrue(nativeApi.notifiedNetworkChangeIds.isEmpty())

        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "tokyo", routePolicy = "all", keyPEM = "TEST-KEY")) {}
        TunnVpnRuntime.onServiceStart(svc)
        drain()

        verify(svc).startNetworkMonitor(1234L)

        // Connected: physical roam invokes nativeApi.notifyNetworkChange(tunId).
        TunnVpnRuntime.onPhysicalNetworkChanged()
        drain()
        assertEquals(listOf("tun-roam"), nativeApi.notifiedNetworkChangeIds)

        // After stop: roam callback is ignored again.
        TunnVpnRuntime.requestStop(context) {}
        drain()
        TunnVpnRuntime.onPhysicalNetworkChanged()
        drain()
        assertEquals(listOf("tun-roam"), nativeApi.notifiedNetworkChangeIds)
    }

    private fun testVpnServiceWithConnectivityManager(
        cm: ConnectivityManager,
        request: NetworkRequest,
    ): TunnVpnService = object : TunnVpnService() {
        override fun getSystemService(name: String): Any? =
            if (name == Context.CONNECTIVITY_SERVICE) cm else null

        override fun buildPhysicalNetworkRequest(): NetworkRequest = request
    }

    private fun mockWifiCapabilities(): NetworkCapabilities =
        mock(NetworkCapabilities::class.java).also { caps ->
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(false)
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_WIFI)).thenReturn(true)
            `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(true)
        }

    @Test
    fun startNetworkMonitorAcceptsImmediateCallbackDuringRegistration() = withVpnRuntimeHarness(queued = false) {
        val runtimeSvc = makeService(fd = 77)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 10L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "" }
        nativeApi.onStart = { _, _, _, _, _, _, _, _, _ ->
            """{"id":"tun-roam","node":"tokyo","status":"direct-wan"}"""
        }
        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "tokyo", routePolicy = "all", keyPEM = "TEST-KEY")) {}
        TunnVpnRuntime.onServiceStart(runtimeSvc)

        val cm = mock(ConnectivityManager::class.java)
        val request = mock(NetworkRequest::class.java)
        val net20 = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }
        val wifiCaps = mockWifiCapabilities()
        `when`(cm.getNetworkCapabilities(net20)).thenReturn(wifiCaps)

        var registeredCallback: ConnectivityManager.NetworkCallback? = null
        doAnswer { invocation ->
            val cb = invocation.getArgument<ConnectivityManager.NetworkCallback>(1)
            registeredCallback = cb
            // Synchronously dispatch onAvailable before registerNetworkCallback returns.
            cb.onAvailable(net20)
            null
        }.`when`(cm).registerNetworkCallback(
            any(NetworkRequest::class.java),
            any(ConnectivityManager.NetworkCallback::class.java),
        )

        val svc = testVpnServiceWithConnectivityManager(cm, request)
        svc.startNetworkMonitor(initialPhysicalHandle = 10L)

        assertNotNull(registeredCallback)
        assertEquals(
            "synchronous callback during registerNetworkCallback must be accepted",
            listOf("tun-roam"),
            nativeApi.notifiedNetworkChangeIds,
        )

        svc.stopNetworkMonitor()
        verify(cm).unregisterNetworkCallback(registeredCallback!!)
    }

    @Test
    fun staleNetworkCallbackAfterStopOrRestartIsIgnoredWithoutMutatingRoamTracker() = withVpnRuntimeHarness(queued = false) {
        val runtimeSvc = makeService(fd = 77)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 10L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "" }
        nativeApi.onStart = { _, _, _, _, _, _, _, _, _ ->
            """{"id":"tun-roam","node":"tokyo","status":"direct-wan"}"""
        }
        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "tokyo", routePolicy = "all", keyPEM = "TEST-KEY")) {}
        TunnVpnRuntime.onServiceStart(runtimeSvc)

        val cm = mock(ConnectivityManager::class.java)
        val request = mock(NetworkRequest::class.java)
        val net10 = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(10L) }
        val net20 = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }
        val wifiCaps = mockWifiCapabilities()
        `when`(cm.getNetworkCapabilities(net10)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(net20)).thenReturn(wifiCaps)

        val lpA = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("wlan0")
            `when`(it.linkAddresses).thenReturn(emptyList())
        }
        val lpB = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("wlan1")
            `when`(it.linkAddresses).thenReturn(emptyList())
        }

        val registered = mutableListOf<ConnectivityManager.NetworkCallback>()
        doAnswer { invocation ->
            registered.add(invocation.getArgument(1))
            null
        }.`when`(cm).registerNetworkCallback(
            any(NetworkRequest::class.java),
            any(ConnectivityManager.NetworkCallback::class.java),
        )

        val svc = testVpnServiceWithConnectivityManager(cm, request)

        // Session 1: start and stop monitor; stale cb1 callbacks after stop must be ignored.
        svc.startNetworkMonitor(initialPhysicalHandle = 10L)
        assertEquals(1, registered.size)
        val cb1 = registered[0]
        svc.stopNetworkMonitor()

        cb1.onAvailable(net20)
        cb1.onCapabilitiesChanged(net20, wifiCaps)
        cb1.onLinkPropertiesChanged(net20, lpA)
        cb1.onLost(net10)
        assertTrue(
            "stale callbacks after stopNetworkMonitor must not trigger roam",
            nativeApi.notifiedNetworkChangeIds.isEmpty(),
        )

        // Session 2: restart monitor; stale cb1 callbacks must neither trigger roam nor mutate roamTracker.
        svc.startNetworkMonitor(initialPhysicalHandle = 10L)
        assertEquals(2, registered.size)
        val cb2 = registered[1]
        cb2.onAvailable(net10)

        cb1.onAvailable(net20)
        cb1.onCapabilitiesChanged(net20, wifiCaps)
        cb1.onLinkPropertiesChanged(net10, lpA)
        cb1.onLost(net10)
        assertTrue(
            "stale cb1 callbacks after restart must not trigger roam",
            nativeApi.notifiedNetworkChangeIds.isEmpty(),
        )

        // Confirm roamTracker state was not mutated by stale cb1.onLost or cb1.onLinkPropertiesChanged:
        // re-delivering net10 and recording the first link signature on cb2 must not roam.
        cb2.onAvailable(net10)
        cb2.onLinkPropertiesChanged(net10, lpB)
        assertTrue(
            "roamTracker must not be mutated by stale cb1 deliveries",
            nativeApi.notifiedNetworkChangeIds.isEmpty(),
        )

        // Confirm the active cb2 callback still triggers a genuine roam on link signature change.
        cb2.onLinkPropertiesChanged(net10, lpA)
        assertEquals(listOf("tun-roam"), nativeApi.notifiedNetworkChangeIds)

        svc.stopNetworkMonitor()
    }
}

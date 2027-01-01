package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkAddress
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.net.NetworkRequest
import android.net.VpnService
import android.os.Build
import org.json.JSONObject
import org.junit.Assert.assertEquals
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
    private fun loadDefaultNetworkConfigFromGolden(): TunnVpnNetworkConfig {
        val doc = loadTestFixture("testdata/contracts/tun_ffi.json")
        val rows = doc.getJSONArray("network_config")
        for (i in 0 until rows.length()) {
            val row = rows.getJSONObject(i)
            if (row.getString("name") == "default") {
                return TunnVpnJson.parseNetworkConfig(row.getJSONObject("wire").toString()).getOrThrow()
            }
        }
        throw AssertionError("default network_config row not found in tun_ffi.json")
    }

    @Test
    fun detectSystemUpstreamDnsPassesRawPhysicalResolversCommaJoinedToGo() {
        val ctx = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val wifiNet = mock(Network::class.java)
        val wifiCaps = mockWifiCapabilities()
        val lp = mock(LinkProperties::class.java)
        `when`(ctx.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenReturn(wifiNet)
        `when`(cm.getNetworkCapabilities(wifiNet)).thenReturn(wifiCaps)
        `when`(cm.getLinkProperties(wifiNet)).thenReturn(lp)
        `when`(lp.dnsServers).thenReturn(
            listOf(
                InetAddress.getByName("198.18.0.1"),
                InetAddress.getByName("192.168.1.1"),
                InetAddress.getByName("2606:4700:4700::1111"),
            ),
        )

        val rawCsv = TunnVpnService.detectSystemUpstreamDNS(ctx)
        assertEquals("198.18.0.1,192.168.1.1,2606:4700:4700:0:0:0:0:1111", rawCsv)
    }

    @Test
    fun runtimeFetchesNetworkConfigAndSystemUpstreamDnsBeforeEstablishTun() = withVpnRuntimeHarness(queued = true) {
        val events = mutableListOf<String>()
        var establishedConfig: TunnVpnNetworkConfig? = null
        var capturedConfigJson: JSONObject? = null

        val pfd = mock(android.os.ParcelFileDescriptor::class.java)
        `when`(pfd.detachFd()).thenReturn(42)
        val svc = makeService { netConfig ->
            events.add("establishTun")
            establishedConfig = netConfig
            pfd
        }

        nativeApi.onNetworkConfig = {
            events.add("networkConfig")
            DEFAULT_TEST_NETWORK_CONFIG_JSON
        }
        TunnVpnRuntime.detectUpstreamDnsOverride = {
            events.add("detectDns")
            "192.168.1.1,2001:4860:4860::8888"
        }
        nativeApi.onStartJson = { _, _, configJSON ->
            events.add("nativeStartJson")
            capturedConfigJson = JSONObject(configJSON)
            """{"ok":true,"id":"tun-dns","node":"","status":"idle","policy":"all"}"""
        }

        var startResult: Result<TunnVpnSnapshot>? = null
        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "", routePolicy = "all", keyPEM = "TEST-KEY")) {
            startResult = it
        }
        TunnVpnRuntime.onServiceStart(svc)
        drain()

        assertTrue(startResult?.isSuccess == true)
        assertEquals(DEFAULT_TEST_NETWORK_CONFIG, establishedConfig)
        assertEquals(DEFAULT_TEST_NETWORK_CONFIG.mtu, capturedConfigJson?.getInt("mtu"))
        assertEquals("192.168.1.1,2001:4860:4860::8888", capturedConfigJson?.getString("upstream_dns"))
        assertEquals(listOf("networkConfig", "detectDns", "establishTun", "nativeStartJson"), events)
    }

    @Test
    fun configureRoutesUsesExcludeRouteOnApi33PlusAndSplitRoutesBelowApi33() {
        val config = loadDefaultNetworkConfigFromGolden()

        val builder33 = mock(VpnService.Builder::class.java)
        TunnVpnService.configureRoutes(builder33, config, sdkInt = Build.VERSION_CODES.TIRAMISU)
        verify(builder33).addRoute("0.0.0.0", 0)
        verify(builder33, times(config.excludedIpv4Cidrs.size))
            .excludeRoute(any(IpPrefix::class.java))

        val builder32 = mock(VpnService.Builder::class.java)
        TunnVpnService.configureRoutes(builder32, config, sdkInt = Build.VERSION_CODES.TIRAMISU - 1)
        verify(builder32, never()).addRoute("0.0.0.0", 0)
        verify(builder32, times(config.includedIpv4Cidrs.size)).addRoute(anyString(), anyInt())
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
    fun configureTunBuilderAppliesGoNetworkConfigAndPreservesAppRoutingInvariants() {
        val customConfig = TunnVpnNetworkConfig(
            mtu = 1420,
            localAddress = "198.18.0.10",
            prefixLength = 16,
            dnsAddress = "198.18.0.53",
            excludedIpv4Cidrs = listOf(Ipv4Cidr("10.0.0.0", 8), Ipv4Cidr("192.168.0.0", 16)),
            includedIpv4Cidrs = listOf(Ipv4Cidr("1.0.0.0", 8), Ipv4Cidr("8.0.0.0", 8), Ipv4Cidr("198.18.0.0", 15)),
        )

        for (sdkInt in listOf(Build.VERSION_CODES.Q, Build.VERSION_CODES.TIRAMISU, 35)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureTunBuilder(builder, customConfig, sdkInt = sdkInt)

            verify(builder).setSession("tunn.sh")
            verify(builder).setMtu(1420)
            verify(builder).addAddress("198.18.0.10", 16)
            verify(builder).addDnsServer("198.18.0.53")
            verify(builder).setBlocking(false)
            verify(builder, times(1)).setMetered(false)
            verify(builder, never()).setMetered(true)
            verify(builder, never()).addDisallowedApplication(anyString())
            verify(builder, never()).setUnderlyingNetworks(any())
        }

        for (sdkInt in listOf(Build.VERSION_CODES.N, Build.VERSION_CODES.P)) {
            val builder = mock(VpnService.Builder::class.java)
            TunnVpnService.configureTunBuilder(builder, customConfig, sdkInt = sdkInt)

            verify(builder).setSession("tunn.sh")
            verify(builder).setMtu(1420)
            verify(builder).addAddress("198.18.0.10", 16)
            verify(builder).addDnsServer("198.18.0.53")
            verify(builder).setBlocking(false)
            verify(builder, never()).setMetered(anyBoolean())
            verify(builder, never()).addDisallowedApplication(anyString())
            verify(builder, never()).setUnderlyingNetworks(any())
        }
    }

    @Test
    fun networkRoamTrackerHandlesWifiCellularSwitchesAndIgnoresVpnTransport() {
        var roamCount = 0
        val tracker = TunnVpnNetworkRoamTracker(onRoam = { roamCount += 1 })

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
        nativeApi.onStartJson = { _, _, _ ->
            """{"ok":true,"id":"tun-roam","node":"tokyo","status":"direct-wan","policy":"all"}"""
        }

        // Disconnected: roam callback must be a no-op.
        TunnVpnRuntime.onPhysicalNetworkChanged()
        drain()
        assertTrue(nativeApi.notifiedNetworkChangeIds.isEmpty())

        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "tokyo", routePolicy = "all", keyPEM = "TEST-KEY")) {}
        TunnVpnRuntime.onServiceStart(svc)
        drain()

        verify(svc).startNetworkMonitor(1234L, "")

        // Connected: physical roam invokes setUpstreamDNS BEFORE notifyNetworkChange.
        val callOrder = mutableListOf<String>()
        nativeApi.onSetUpstreamDNS = { id, dns ->
            callOrder.add("setUpstreamDNS:$id:$dns")
            """{"ok":true}"""
        }
        nativeApi.onNotifyNetworkChange = { id ->
            callOrder.add("notifyNetworkChange:$id")
            """{"ok":true}"""
        }
        TunnVpnRuntime.onPhysicalNetworkChanged("10.0.0.53,2001:db8:64::1")
        drain()
        assertEquals(
            listOf(
                "setUpstreamDNS:tun-roam:10.0.0.53,2001:db8:64::1",
                "notifyNetworkChange:tun-roam",
            ),
            callOrder,
        )
        assertEquals(listOf("tun-roam" to "10.0.0.53,2001:db8:64::1"), nativeApi.setUpstreamDnsCalls)
        assertEquals(listOf("tun-roam"), nativeApi.notifiedNetworkChangeIds)

        // After stop: roam and DNS-only callbacks are ignored again.
        TunnVpnRuntime.requestStop(context) {}
        drain()
        TunnVpnRuntime.onPhysicalNetworkChanged("1.1.1.1")
        TunnVpnRuntime.onUpstreamDnsChanged("8.8.8.8")
        drain()
        assertEquals(listOf("tun-roam" to "10.0.0.53,2001:db8:64::1"), nativeApi.setUpstreamDnsCalls)
        assertEquals(listOf("tun-roam"), nativeApi.notifiedNetworkChangeIds)
    }

    @Test
    fun roamTrackerAndServicePushFreshDnsBeforeNotifyNetworkChange() = withVpnRuntimeHarness(queued = false) {
        val runtimeSvc = makeService(fd = 77)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 10L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "192.168.1.1" }
        nativeApi.onStartJson = { _, _, _ ->
            """{"ok":true,"id":"tun-dns-roam","node":"tokyo","status":"direct-wan","policy":"bypass:86"}"""
        }
        val events = mutableListOf<String>()
        nativeApi.onSetUpstreamDNS = { id, dns ->
            events.add("dns:$id:$dns")
            """{"ok":true}"""
        }
        nativeApi.onNotifyNetworkChange = { id ->
            events.add("roam:$id")
            """{"ok":true}"""
        }

        TunnVpnRuntime.requestStart(context, defaultParams(exitNode = "tokyo", routePolicy = "bypass:86", keyPEM = "TEST-KEY")) {}
        TunnVpnRuntime.onServiceStart(runtimeSvc)

        val cm = mock(ConnectivityManager::class.java)
        val request = mock(NetworkRequest::class.java)
        val wifiNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(10L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }
        val wifi2Net = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(30L) }
        val vpnNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(99L) }

        val wifiCaps = mockWifiCapabilities()
        val cellCaps = mock(NetworkCapabilities::class.java).also { caps ->
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(false)
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)).thenReturn(true)
            `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(true)
        }
        val vpnCaps = mock(NetworkCapabilities::class.java).also { caps ->
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(true)
            `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(true)
        }

        val wifiLp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("wlan0")
            `when`(it.linkAddresses).thenReturn(emptyList())
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("192.168.1.1")))
        }
        val cellLp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("rmnet0")
            `when`(it.linkAddresses).thenReturn(emptyList())
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("2001:db8:64::1")))
        }
        val wifi2Lp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("wlan0")
            `when`(it.linkAddresses).thenReturn(emptyList())
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("10.10.0.1")))
        }
        val vpnLp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("tun0")
            `when`(it.linkAddresses).thenReturn(emptyList())
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("198.18.0.1")))
        }

        `when`(cm.getNetworkCapabilities(wifiNet)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getNetworkCapabilities(wifi2Net)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(vpnNet)).thenReturn(vpnCaps)
        `when`(cm.getLinkProperties(wifiNet)).thenReturn(wifiLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLp)
        // Simulate wifi2Net LinkProperties not yet populated during onAvailable.
        `when`(cm.getLinkProperties(wifi2Net)).thenReturn(null)
        `when`(cm.getLinkProperties(vpnNet)).thenReturn(vpnLp)

        var cb: ConnectivityManager.NetworkCallback? = null
        doAnswer { inv ->
            cb = inv.getArgument(1)
            null
        }.`when`(cm).registerNetworkCallback(any(NetworkRequest::class.java), any(ConnectivityManager.NetworkCallback::class.java))

        val svc = testVpnServiceWithConnectivityManager(cm, request)
        svc.startNetworkMonitor(initialPhysicalHandle = 10L, initialUpstreamDns = "192.168.1.1")
        val callback = cb!!

        // Baseline Wi-Fi delivery matching startup DNS does not fire spurious updates.
        callback.onAvailable(wifiNet)
        callback.onLinkPropertiesChanged(wifiNet, wifiLp)
        // VPN interface LinkProperties must be ignored completely.
        callback.onAvailable(vpnNet)
        callback.onLinkPropertiesChanged(vpnNet, vpnLp)
        assertTrue("baseline + VPN callbacks must not fire roam/dns updates", events.isEmpty())

        // Make-before-break Wi-Fi -> Cellular (with IPv6 DNS64):
        callback.onAvailable(cellNet)
        callback.onLinkPropertiesChanged(cellNet, cellLp)
        assertTrue("secondary cellular arriving while Wi-Fi is active must not roam yet", events.isEmpty())
        callback.onLost(wifiNet)
        assertEquals(
            listOf(
                "dns:tun-dns-roam:2001:db8:64:0:0:0:0:1",
                "roam:tun-dns-roam",
            ),
            events,
        )

        // Cellular -> Wi-Fi 2 where LinkProperties arrives AFTER onAvailable:
        // onAvailable clears stale Cellular DNS ("") BEFORE notifyNetworkChange,
        // then onLinkPropertiesChanged installs Wi-Fi 2 LAN DNS ("10.10.0.1").
        events.clear()
        callback.onAvailable(wifi2Net)
        assertEquals(
            listOf(
                "dns:tun-dns-roam:",
                "roam:tun-dns-roam",
            ),
            events,
        )
        events.clear()
        callback.onLinkPropertiesChanged(wifi2Net, wifi2Lp)
        assertEquals(listOf("dns:tun-dns-roam:10.10.0.1"), events)

        svc.stopNetworkMonitor()
    }

    private fun testVpnServiceWithConnectivityManager(
        cm: ConnectivityManager,
        request: NetworkRequest,
        testSdkInt: Int = Build.VERSION.SDK_INT,
    ): TunnVpnService = object : TunnVpnService() {
        override val sdkInt: Int
            get() = testSdkInt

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
        nativeApi.onStartJson = { _, _, _ ->
            """{"ok":true,"id":"tun-roam","node":"tokyo","status":"direct-wan","policy":"all"}"""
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
        nativeApi.onStartJson = { _, _, _ ->
            """{"ok":true,"id":"tun-roam","node":"tokyo","status":"direct-wan","policy":"all"}"""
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

    @Test
    fun runtimePushesPlatformInterfacesBeforeNat64PrefixBeforeStartJsonOnVpnStart() = withVpnRuntimeHarness(queued = true) {
        val callOrder = mutableListOf<String>()
        val svc = makeService(fd = 55)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 20L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "2001:db8:64::1" }
        TunnVpnRuntime.detectPhysicalNetworkSnapshotOverride = {
            TunnPhysicalNetworkSnapshot(
                interfaces = listOf(
                    TunnPhysicalInterface(
                        name = "rmnet_data0",
                        addrs = listOf("2001:db8:c0de::1/64"),
                        isDefault = true,
                    ),
                ),
                nat64Prefix = "64:ff9b::/96",
            )
        }
        nativeApi.onSetPlatformInterfaces = { json ->
            callOrder.add("setPlatformInterfaces:$json")
            """{"ok":true}"""
        }
        nativeApi.onSetNat64Prefix = { prefix ->
            callOrder.add("setNat64Prefix:$prefix")
            """{"ok":true}"""
        }
        nativeApi.onStartJson = { _, _, _ ->
            callOrder.add("startJson")
            """{"ok":true,"id":"tun-start","node":"tokyo","status":"direct-wan","policy":"all"}"""
        }

        var result: Result<TunnVpnSnapshot>? = null
        TunnVpnRuntime.requestStart(context, defaultParams()) { result = it }
        TunnVpnRuntime.onServiceStart(svc)
        drain()

        assertTrue(result?.isSuccess == true)
        assertEquals(3, callOrder.size)
        assertTrue(callOrder[0].startsWith("setPlatformInterfaces:"))
        assertTrue(callOrder[0].contains("rmnet_data0"))
        assertTrue(!callOrder[0].contains("tun0"))
        assertEquals("setNat64Prefix:64:ff9b::/96", callOrder[1])
        assertEquals("startJson", callOrder[2])
    }

    @Test
    fun backgroundVpnRoamAndLateNat64UpdatePreserveStrictPlatformInterfacesBeforeNat64BeforeNotifyOrder() = withVpnRuntimeHarness(queued = false) {
        val runtimeSvc = makeService(fd = 88)
        TunnVpnRuntime.detectPhysicalNetworkHandleOverride = { 10L }
        TunnVpnRuntime.detectUpstreamDnsOverride = { "192.168.1.1" }
        nativeApi.onStartJson = { _, _, _ ->
            """{"ok":true,"id":"tun-nat64","node":"tokyo","status":"direct-wan","policy":"all"}"""
        }
        TunnVpnRuntime.requestStart(context, defaultParams()) {}
        TunnVpnRuntime.onServiceStart(runtimeSvc)

        val events = mutableListOf<String>()
        nativeApi.onSetPlatformInterfaces = { json ->
            events.add("ifaces:$json")
            """{"ok":true}"""
        }
        nativeApi.onSetNat64Prefix = { prefix ->
            events.add("nat64:$prefix")
            """{"ok":true}"""
        }
        nativeApi.onSetUpstreamDNS = { id, dns ->
            events.add("dns:$id:$dns")
            """{"ok":true}"""
        }
        nativeApi.onNotifyNetworkChange = { id ->
            events.add("notify:$id")
            """{"ok":true}"""
        }

        val cm = mock(ConnectivityManager::class.java)
        val request = mock(NetworkRequest::class.java)
        val wifiNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(10L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }
        val vpnNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(99L) }

        val wifiCaps = mockWifiCapabilities()
        val cellCaps = mock(NetworkCapabilities::class.java).also { caps ->
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(false)
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_CELLULAR)).thenReturn(true)
            `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(true)
        }
        val vpnCaps = mock(NetworkCapabilities::class.java).also { caps ->
            `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(true)
            `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(true)
        }

        val wifiAddr = mock(LinkAddress::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName("192.168.1.50"))
            `when`(it.prefixLength).thenReturn(24)
        }
        val cellAddr = mock(LinkAddress::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName("2001:db8:c0de::10"))
            `when`(it.prefixLength).thenReturn(64)
        }
        val vpnAddr = mock(LinkAddress::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName("198.18.0.2"))
            `when`(it.prefixLength).thenReturn(15)
        }
        val nat64A = mock(IpPrefix::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName("64:ff9b::"))
            `when`(it.prefixLength).thenReturn(96)
        }
        val nat64B = mock(IpPrefix::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName("2001:db8:64::"))
            `when`(it.prefixLength).thenReturn(96)
        }

        val wifiLp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("wlan0")
            `when`(it.linkAddresses).thenReturn(listOf(wifiAddr))
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("192.168.1.1")))
            `when`(it.nat64Prefix).thenReturn(null)
        }
        val cellLpA = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("rmnet_data0")
            `when`(it.linkAddresses).thenReturn(listOf(cellAddr))
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("2001:db8:64::1")))
            `when`(it.nat64Prefix).thenReturn(nat64A)
        }
        val cellLpB = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("rmnet_data0")
            `when`(it.linkAddresses).thenReturn(listOf(cellAddr))
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("2001:db8:64::1")))
            `when`(it.nat64Prefix).thenReturn(nat64B)
        }
        val vpnLp = mock(LinkProperties::class.java).also {
            `when`(it.interfaceName).thenReturn("tun0")
            `when`(it.linkAddresses).thenReturn(listOf(vpnAddr))
            `when`(it.dnsServers).thenReturn(listOf(InetAddress.getByName("198.18.0.1")))
            `when`(it.nat64Prefix).thenReturn(null)
        }

        `when`(cm.activeNetwork).thenReturn(vpnNet)
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, wifiNet, cellNet))
        `when`(cm.getNetworkCapabilities(wifiNet)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getNetworkCapabilities(vpnNet)).thenReturn(vpnCaps)
        `when`(cm.getLinkProperties(wifiNet)).thenReturn(wifiLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLpA)
        `when`(cm.getLinkProperties(vpnNet)).thenReturn(vpnLp)

        var cb: ConnectivityManager.NetworkCallback? = null
        doAnswer { inv ->
            cb = inv.getArgument(1)
            null
        }.`when`(cm).registerNetworkCallback(any(NetworkRequest::class.java), any(ConnectivityManager.NetworkCallback::class.java))

        val svc = testVpnServiceWithConnectivityManager(cm, request, testSdkInt = Build.VERSION_CODES.R)
        svc.startNetworkMonitor(initialPhysicalHandle = 10L, initialUpstreamDns = "192.168.1.1")
        val callback = cb!!

        callback.onAvailable(wifiNet)
        callback.onLinkPropertiesChanged(wifiNet, wifiLp)
        callback.onAvailable(cellNet)
        callback.onLinkPropertiesChanged(cellNet, cellLpA)
        events.clear()

        // Make-before-break Wi-Fi -> IPv6-only Cellular while tun0 is activeNetwork
        // and wifiNet still lingers in allNetworks during onLost:
        callback.onLost(wifiNet)
        assertEquals(4, events.size)
        assertTrue(events[0].startsWith("ifaces:"))
        val pushedIfaces = org.json.JSONArray(events[0].removePrefix("ifaces:"))
        assertEquals(1, pushedIfaces.length())
        assertEquals("rmnet_data0", pushedIfaces.getJSONObject(0).getString("name"))
        assertTrue(pushedIfaces.getJSONObject(0).getBoolean("is_default"))
        assertEquals("nat64:64:ff9b:0:0:0:0:0:0/96", events[1])
        assertEquals("dns:tun-nat64:2001:db8:64:0:0:0:0:1", events[2])
        assertEquals("notify:tun-nat64", events[3])

        // Late NAT64 prefix update on the active cellular link pushes ifaces -> nat64
        // without triggering a spurious notifyNetworkChange.
        events.clear()
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, cellNet))
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLpB)
        callback.onLinkPropertiesChanged(cellNet, cellLpB)
        assertEquals(2, events.size)
        assertTrue(events[0].startsWith("ifaces:"))
        assertEquals("nat64:2001:db8:64:0:0:0:0:0/96", events[1])

        // Cellular -> Wi-Fi (no NAT64): clears NAT64 strictly after setPlatformInterfaces
        // and before notifyNetworkChange.
        events.clear()
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, wifiNet, cellNet))
        callback.onAvailable(wifiNet)
        assertEquals(4, events.size)
        assertTrue(events[0].startsWith("ifaces:"))
        val wifiIfaces = org.json.JSONArray(events[0].removePrefix("ifaces:"))
        assertEquals("wlan0", wifiIfaces.getJSONObject(0).getString("name"))
        assertTrue(wifiIfaces.getJSONObject(0).getBoolean("is_default"))
        assertEquals("nat64:", events[1])
        assertEquals("dns:tun-nat64:192.168.1.1", events[2])
        assertEquals("notify:tun-nat64", events[3])

        svc.stopNetworkMonitor()
    }
}

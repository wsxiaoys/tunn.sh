package sh.tunn.app

import android.content.Context
import android.net.ConnectivityManager
import android.net.IpPrefix
import android.net.LinkAddress
import android.net.LinkProperties
import android.net.Network
import android.net.NetworkCapabilities
import android.os.Build
import io.flutter.plugin.common.EventChannel
import org.json.JSONArray
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when`
import java.net.InetAddress

class TunnPhysicalNetworkSnapshotTest {

    private fun mockLinkAddress(addr: String, prefixLen: Int): LinkAddress =
        mock(LinkAddress::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName(addr))
            `when`(it.prefixLength).thenReturn(prefixLen)
        }

    private fun mockIpPrefix(addr: String, prefixLen: Int): IpPrefix =
        mock(IpPrefix::class.java).also {
            `when`(it.address).thenReturn(InetAddress.getByName(addr))
            `when`(it.prefixLength).thenReturn(prefixLen)
        }

    private fun mockCapabilities(
        isVpn: Boolean = false,
        hasInternet: Boolean = true,
        transport: Int? = null,
    ): NetworkCapabilities = mock(NetworkCapabilities::class.java).also { caps ->
        `when`(caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)).thenReturn(isVpn)
        `when`(caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)).thenReturn(hasInternet)
        if (transport != null) {
            `when`(caps.hasTransport(transport)).thenReturn(true)
        }
    }

    private fun mockLinkProperties(
        ifaceName: String,
        addrs: List<Pair<String, Int>>,
        nat64: Pair<String, Int>? = null,
    ): LinkProperties {
        val mockedAddrs = addrs.map { (ip, len) -> mockLinkAddress(ip, len) }
        val mockedNat64 = nat64?.let { mockIpPrefix(it.first, it.second) }
        return mock(LinkProperties::class.java).also { lp ->
            `when`(lp.interfaceName).thenReturn(ifaceName)
            `when`(lp.linkAddresses).thenReturn(mockedAddrs)
            `when`(lp.nat64Prefix).thenReturn(mockedNat64)
        }
    }

    @Test
    fun excludesVpnTransportAndMarksBestPhysicalNetworkDefaultWhenVpnIsActive() {
        val cm = mock(ConnectivityManager::class.java)
        val vpnNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(1L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(2L) }
        val wifiNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(3L) }
        val localOnlyNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(4L) }

        val vpnCaps = mockCapabilities(isVpn = true, hasInternet = true)
        val cellCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_CELLULAR)
        val wifiCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_WIFI)
        val localOnlyCaps = mockCapabilities(hasInternet = false, transport = NetworkCapabilities.TRANSPORT_ETHERNET)

        val vpnLp = mockLinkProperties("tun0", listOf("198.18.0.2" to 15), nat64 = "64:ff9b::" to 96)
        val cellLp = mockLinkProperties("rmnet_data0", listOf("2001:db8:1::10" to 64), nat64 = "64:ff9b::" to 96)
        val wifiLp = mockLinkProperties("wlan0", listOf("192.168.1.20" to 24, "2001:db8:2::20" to 64))
        val localOnlyLp = mockLinkProperties("eth0", listOf("192.168.49.1" to 24))

        // Active system network is our in-process VPN tun0.
        `when`(cm.activeNetwork).thenReturn(vpnNet)
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, localOnlyNet, cellNet, wifiNet))
        `when`(cm.getNetworkCapabilities(vpnNet)).thenReturn(vpnCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getNetworkCapabilities(wifiNet)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(localOnlyNet)).thenReturn(localOnlyCaps)
        `when`(cm.getLinkProperties(vpnNet)).thenReturn(vpnLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLp)
        `when`(cm.getLinkProperties(wifiNet)).thenReturn(wifiLp)
        `when`(cm.getLinkProperties(localOnlyNet)).thenReturn(localOnlyLp)

        val snapshot = TunnPhysicalNetworkSnapshot.capture(cm, sdkInt = Build.VERSION_CODES.R)

        // tun0 must be excluded completely.
        assertFalse(snapshot.interfaces.any { it.name == "tun0" })
        // Only wlan0 (highest-priority internet-capable physical network) is default.
        assertEquals(listOf("wlan0", "eth0", "rmnet_data0"), snapshot.interfaces.map { it.name })
        val byName = snapshot.interfaces.associateBy { it.name }
        assertTrue(byName.getValue("wlan0").isDefault)
        assertFalse(byName.getValue("rmnet_data0").isDefault)
        assertFalse(byName.getValue("eth0").isDefault)
        assertTrue(snapshot.interfaces.none { it.isPointToPoint })
        // Default physical network (wlan0) has no NAT64 prefix, so snapshot.nat64Prefix is null.
        assertNull(snapshot.nat64Prefix)

        // Verify JSON wire format matches Go netiface schema.
        val arr = JSONArray(snapshot.toPlatformInterfacesJson())
        assertEquals(3, arr.length())
        val first = arr.getJSONObject(0)
        assertEquals("wlan0", first.getString("name"))
        assertTrue(first.getBoolean("is_default"))
        assertTrue(first.getBoolean("is_up"))
        assertFalse(first.getBoolean("is_loopback"))
        assertFalse(first.getBoolean("is_point_to_point"))
        assertEquals("192.168.1.20/24", first.getJSONArray("addrs").getString(0))
    }

    @Test
    fun extractsNat64PrefixOnApi30PlusAndSkipsBelowApi30() {
        val cm = mock(ConnectivityManager::class.java)
        val vpnNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(1L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }

        val vpnCaps = mockCapabilities(isVpn = true, hasInternet = true)
        val cellCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_CELLULAR)

        val vpnLp = mockLinkProperties("tun0", listOf("198.18.0.2" to 15))
        val cellLp = mockLinkProperties("rmnet_data0", listOf("2001:db8:c0de::1" to 64), nat64 = "64:ff9b::" to 96)

        `when`(cm.activeNetwork).thenReturn(vpnNet)
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, cellNet))
        `when`(cm.getNetworkCapabilities(vpnNet)).thenReturn(vpnCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getLinkProperties(vpnNet)).thenReturn(vpnLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLp)

        // Below API 30 (API 29): must NOT touch LinkProperties.getNat64Prefix().
        val snap29 = TunnPhysicalNetworkSnapshot.capture(cm, sdkInt = Build.VERSION_CODES.Q)
        assertEquals(listOf("rmnet_data0"), snap29.interfaces.map { it.name })
        assertTrue(snap29.interfaces.single().isDefault)
        assertNull(snap29.nat64Prefix)
        verify(cellLp, never()).nat64Prefix

        // API 30+ (Android 11+): extracts NAT64 prefix from default physical network.
        val snap30 = TunnPhysicalNetworkSnapshot.capture(cm, sdkInt = Build.VERSION_CODES.R)
        assertEquals(listOf("rmnet_data0"), snap30.interfaces.map { it.name })
        assertTrue(snap30.interfaces.single().isDefault)
        assertEquals("64:ff9b:0:0:0:0:0:0/96", snap30.nat64Prefix)

        val bridge = snap30.toBridge()
        assertEquals("64:ff9b:0:0:0:0:0:0/96", bridge.nat64Prefix)
        assertEquals(1, bridge.interfaces.size)
        assertEquals("rmnet_data0", bridge.interfaces.single().name)
        assertTrue(bridge.interfaces.single().isDefault)
    }

    @Test
    fun activePhysicalNetworkWinsWhenVpnInactiveAndExcludedHandleDropsLostNetwork() {
        val cm = mock(ConnectivityManager::class.java)
        val wifiNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(10L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }

        val wifiCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_WIFI)
        val cellCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_CELLULAR)

        val wifiLp = mockLinkProperties("wlan0", listOf("192.168.1.5" to 24))
        val cellLp = mockLinkProperties("rmnet_data0", listOf("2001:db8:c0de::5" to 64), nat64 = "2001:db8:64::" to 96)

        // When VPN is inactive and OS activeNetwork is cellular, activeNetwork wins.
        `when`(cm.activeNetwork).thenReturn(cellNet)
        `when`(cm.allNetworks).thenReturn(arrayOf(wifiNet, cellNet))
        `when`(cm.getNetworkCapabilities(wifiNet)).thenReturn(wifiCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getLinkProperties(wifiNet)).thenReturn(wifiLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLp)

        val snap = TunnPhysicalNetworkSnapshot.capture(cm, sdkInt = Build.VERSION_CODES.R)
        assertEquals("rmnet_data0", snap.interfaces.first { it.isDefault }.name)
        assertEquals("2001:db8:64:0:0:0:0:0/96", snap.nat64Prefix)

        // With excludedHandle = 10L (just-lost Wi-Fi still lingering in allNetworks),
        // wlan0 is omitted completely.
        val snapAfterLoss = TunnPhysicalNetworkSnapshot.capture(
            cm = cm,
            sdkInt = Build.VERSION_CODES.R,
            preferredDefaultHandle = 20L,
            excludedHandle = 10L,
        )
        assertEquals(listOf("rmnet_data0"), snapAfterLoss.interfaces.map { it.name })
        assertTrue(snapAfterLoss.interfaces.single().isDefault)
        assertEquals("2001:db8:64:0:0:0:0:0/96", snapAfterLoss.nat64Prefix)
    }

    @Test
    fun networkPathMonitorEmitsNonVpnInterfacesAndNat64PrefixOnBothStreams() {
        val scheduler = VirtualScheduler()
        val context = mock(Context::class.java)
        val cm = mock(ConnectivityManager::class.java)
        val vpnNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(99L) }
        val cellNet = mock(Network::class.java).also { `when`(it.networkHandle).thenReturn(20L) }

        val vpnCaps = mockCapabilities(isVpn = true, hasInternet = true)
        val cellCaps = mockCapabilities(hasInternet = true, transport = NetworkCapabilities.TRANSPORT_CELLULAR)
        val vpnLp = mockLinkProperties("tun0", listOf("198.18.0.2" to 15))
        val cellLp = mockLinkProperties("rmnet_data0", listOf("2001:db8:c0de::7" to 64), nat64 = "64:ff9b::" to 96)

        `when`(context.applicationContext).thenReturn(context)
        `when`(context.getSystemService(Context.CONNECTIVITY_SERVICE)).thenReturn(cm)
        `when`(cm.activeNetwork).thenReturn(vpnNet)
        `when`(cm.allNetworks).thenReturn(arrayOf(vpnNet, cellNet))
        `when`(cm.getNetworkCapabilities(vpnNet)).thenReturn(vpnCaps)
        `when`(cm.getNetworkCapabilities(cellNet)).thenReturn(cellCaps)
        `when`(cm.getLinkProperties(vpnNet)).thenReturn(vpnLp)
        `when`(cm.getLinkProperties(cellNet)).thenReturn(cellLp)

        val monitor = TunnNetworkPathMonitor(
            context = context,
            scheduler = scheduler,
            isMainThread = { true },
            postMain = { it() },
            sdkInt = Build.VERSION_CODES.R,
        )

        val pathEvents = mutableListOf<BridgeNetworkPathSnapshot>()
        val pathRawSink = mock(EventChannel.EventSink::class.java) { inv ->
            if (inv.method.name == "success") {
                pathEvents.add(inv.arguments[0] as BridgeNetworkPathSnapshot)
            }
            null
        }
        val ifaceEvents = mutableListOf<BridgeNetworkInterfacesSnapshot>()
        val ifaceRawSink = mock(EventChannel.EventSink::class.java) { inv ->
            if (inv.method.name == "success") {
                ifaceEvents.add(inv.arguments[0] as BridgeNetworkInterfacesSnapshot)
            }
            null
        }

        monitor.onListen(null, PigeonEventSink(pathRawSink))
        monitor.interfacesStreamHandler.onListen(null, PigeonEventSink(ifaceRawSink))

        // Standalone interfaces stream receives non-VPN physical snapshot + nat64Prefix.
        assertEquals(1, ifaceEvents.size)
        assertEquals(listOf("rmnet_data0"), ifaceEvents.single().interfaces.map { it.name })
        assertTrue(ifaceEvents.single().interfaces.single().isDefault)
        assertEquals("64:ff9b:0:0:0:0:0:0/96", ifaceEvents.single().nat64Prefix)

        // Path stream attaches the same non-VPN interfacesSnapshot + nat64Prefix.
        val cbCaptor = ArgumentCaptor.forClass(ConnectivityManager.NetworkCallback::class.java)
        verify(cm).registerDefaultNetworkCallback(cbCaptor.capture())
        cbCaptor.value.onAvailable(vpnNet)
        scheduler.advanceBy(75L)

        assertEquals(1, pathEvents.size)
        val attached = pathEvents.single().interfacesSnapshot!!
        assertEquals(listOf("rmnet_data0"), attached.interfaces.map { it.name })
        assertTrue(attached.interfaces.single().isDefault)
        assertEquals("64:ff9b:0:0:0:0:0:0/96", attached.nat64Prefix)

        monitor.detach()
    }
}

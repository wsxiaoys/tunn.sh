package sh.tunn.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.ConnectivityManager
import android.net.NetworkCapabilities
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import androidx.core.app.NotificationCompat
import java.net.InetAddress

/**
 * Android [VpnService] hosting the in-process Go `libtunn` L3/L4 TUN engine.
 */
class TunnVpnService : VpnService() {
    companion object {
        const val ACTION_START = "sh.tunn.app.action.VPN_START"
        const val ACTION_STOP = "sh.tunn.app.action.VPN_STOP"

        const val NOTIFICATION_CHANNEL_ID = "tunn_vpn"
        const val NOTIFICATION_CHANNEL_NAME = "System VPN"
        const val NOTIFICATION_ID = 0x54554E56

        const val VPN_MTU = 1360
        const val VPN_ADDRESS = "198.18.0.2"
        const val VPN_PREFIX_LENGTH = 15
        const val VPN_DNS = "198.18.0.1"

        /**
         * Reads DNS resolvers from the active physical (non-VPN) Android network
         * via [ConnectivityManager.getLinkProperties]. Call BEFORE [establishTun]
         * so the VPN interface's own virtual DNS IP ([VPN_DNS]) is never selected.
         */
        @Suppress("DEPRECATION")
        internal fun detectSystemUpstreamDNS(context: Context): String {
            val cm = runCatching {
                context.getSystemService(Context.CONNECTIVITY_SERVICE) as? ConnectivityManager
            }.getOrNull() ?: return ""

            val servers = ArrayList<InetAddress>()
            val activeNet = runCatching { cm.activeNetwork }.getOrNull()
            if (activeNet != null) {
                val caps = runCatching { cm.getNetworkCapabilities(activeNet) }.getOrNull()
                val isVpn = caps?.hasTransport(NetworkCapabilities.TRANSPORT_VPN) == true
                if (!isVpn) {
                    runCatching { cm.getLinkProperties(activeNet)?.dnsServers }
                        .getOrNull()
                        ?.let { servers.addAll(it) }
                }
            }
            if (servers.isEmpty()) {
                val networks = runCatching { cm.allNetworks }.getOrNull().orEmpty()
                for (net in networks) {
                    val caps = runCatching { cm.getNetworkCapabilities(net) }.getOrNull() ?: continue
                    if (caps.hasTransport(NetworkCapabilities.TRANSPORT_VPN)) continue
                    if (!caps.hasCapability(NetworkCapabilities.NET_CAPABILITY_INTERNET)) continue
                    runCatching { cm.getLinkProperties(net)?.dnsServers }
                        .getOrNull()
                        ?.let { servers.addAll(it) }
                }
            }
            return formatUpstreamDNS(servers, tunnelDNSIP = VPN_DNS)
        }

        /**
         * Normalizes and filters physical-network DNS [InetAddress] entries for
         * `tunn_tun_start`, skipping [tunnelDNSIP], Fake-IP (`198.18.0.0/15`),
         * loopback, unspecified, link-local, and multicast addresses. Appends
         * `"default"` when non-empty so Go's dual-stack policy defaults remain
         * available as fallbacks across network roams.
         */
        internal fun formatUpstreamDNS(
            rawServers: List<InetAddress>,
            tunnelDNSIP: String = VPN_DNS,
        ): String {
            val trimmedTunnelDNS = tunnelDNSIP.trim()
            val out = LinkedHashSet<String>()
            for (addr in rawServers) {
                if (addr.isAnyLocalAddress ||
                    addr.isLoopbackAddress ||
                    addr.isLinkLocalAddress ||
                    addr.isMulticastAddress
                ) {
                    continue
                }
                val bytes = addr.address ?: continue
                val host = addr.hostAddress?.substringBefore('%')?.trim() ?: continue
                if (host.isEmpty() || host == trimmedTunnelDNS) continue
                when (bytes.size) {
                    4 -> {
                        val b0 = bytes[0].toInt() and 0xff
                        val b1 = bytes[1].toInt() and 0xff
                        // Skip 0.0.0.0/8, 127.0.0.0/8, 169.254.0.0/16, 198.18.0.0/15, >=224.0.0.0
                        if (b0 == 0 || b0 == 127 || b0 >= 224) continue
                        if (b0 == 169 && b1 == 254) continue
                        if (b0 == 198 && (b1 and 0xfe) == 18) continue
                        out.add("$host:53")
                    }
                    16 -> {
                        out.add("[$host]:53")
                    }
                }
            }
            if (out.isEmpty()) return ""
            return (out + "default").joinToString(",")
        }
    }

    override fun onStartCommand(intent: Intent?, flags: Int, startId: Int): Int {
        if (intent?.action == ACTION_STOP) {
            TunnVpnRuntime.requestStop(this) {}
            return START_NOT_STICKY
        }
        ensureNotificationChannel()
        startForegroundCompat(buildNotification(exitNode = null))
        TunnVpnRuntime.onServiceStart(this)
        return START_NOT_STICKY
    }

    override fun onRevoke() {
        TunnVpnRuntime.onServiceRevoked(this)
        super.onRevoke()
    }

    override fun onDestroy() {
        TunnVpnRuntime.onServiceDestroyed(this)
        super.onDestroy()
    }

    internal fun establishTun(): ParcelFileDescriptor? {
        return Builder()
            .setSession("tunn.sh")
            .setMtu(VPN_MTU)
            .addAddress(VPN_ADDRESS, VPN_PREFIX_LENGTH)
            .addRoute("0.0.0.0", 0)
            .addDnsServer(VPN_DNS)
            .setBlocking(false)
            .establish()
    }

    internal fun updateNotification(exitNode: String?) {
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
        runCatching { nm.notify(NOTIFICATION_ID, buildNotification(exitNode)) }
    }

    internal fun stopForegroundAndSelf() {
        runCatching {
            if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.N) {
                stopForeground(STOP_FOREGROUND_REMOVE)
            } else {
                @Suppress("DEPRECATION")
                stopForeground(true)
            }
        }
        stopSelf()
    }

    private fun startForegroundCompat(notification: Notification) {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.UPSIDE_DOWN_CAKE) {
            startForeground(
                NOTIFICATION_ID,
                notification,
                ServiceInfo.FOREGROUND_SERVICE_TYPE_SPECIAL_USE,
            )
        } else {
            startForeground(NOTIFICATION_ID, notification)
        }
    }

    private fun ensureNotificationChannel() {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager ?: return
        if (nm.getNotificationChannel(NOTIFICATION_CHANNEL_ID) != null) return
        val channel = NotificationChannel(
            NOTIFICATION_CHANNEL_ID,
            NOTIFICATION_CHANNEL_NAME,
            NotificationManager.IMPORTANCE_LOW,
        ).apply {
            description = "Shows when tunn.sh System VPN is active"
            setSound(null, null)
            enableVibration(false)
            setShowBadge(false)
        }
        nm.createNotificationChannel(channel)
    }

    private fun buildNotification(exitNode: String?): Notification {
        val launchIntent = Intent(this, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        }
        val pendingIntent = PendingIntent.getActivity(
            this,
            NOTIFICATION_ID,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )
        val contentText = if (!exitNode.isNullOrEmpty()) {
            "Connected via $exitNode"
        } else {
            "System VPN active"
        }
        return NotificationCompat.Builder(this, NOTIFICATION_CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_stat_tunn)
            .setContentTitle("tunn.sh")
            .setContentText(contentText)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .setCategory(NotificationCompat.CATEGORY_SERVICE)
            .setOngoing(true)
            .setSilent(true)
            .setForegroundServiceBehavior(NotificationCompat.FOREGROUND_SERVICE_IMMEDIATE)
            .setContentIntent(pendingIntent)
            .build()
    }
}

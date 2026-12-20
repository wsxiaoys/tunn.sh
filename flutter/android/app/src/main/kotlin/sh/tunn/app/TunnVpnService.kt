package sh.tunn.app

import android.app.Notification
import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.content.pm.ServiceInfo
import android.net.VpnService
import android.os.Build
import android.os.ParcelFileDescriptor
import androidx.core.app.NotificationCompat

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

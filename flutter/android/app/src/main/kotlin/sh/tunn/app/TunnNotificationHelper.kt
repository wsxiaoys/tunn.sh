package sh.tunn.app

import android.app.NotificationChannel
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.NotificationManagerCompat

/**
 * Manages the `tunn_agent_alerts` notification channel, builds rich or
 * fallback alert notifications, extracts tap payloads from launch/new intents,
 * and cancels active notifications matching `(node, tab)` filters.
 */
object TunnNotificationHelper {
    private const val TAG = "TunnNotificationHelper"

    const val CHANNEL_ID = "tunn_agent_alerts"
    const val CHANNEL_NAME = "Agent Alerts"

    const val LIVE_CHANNEL_ID = "tunn_agent_live"
    const val LIVE_CHANNEL_NAME = "Live Agent Status"
    const val LIVE_SUMMARY_NOTIFICATION_ID = 0x54554E4E
    const val LIVE_SUMMARY_TAG = "tunn_live_summary"
    const val EXTRA_OPEN_INBOX = "sh.tunn.app.EXTRA_OPEN_INBOX"
    private const val LIVE_SUMMARY_END_TIMEOUT_MS = 90_000L

    internal const val EXTRA_FROM_NOTIFICATION = "sh.tunn.app.EXTRA_FROM_NOTIFICATION"
    internal const val EXTRA_TARGET_ID = "sh.tunn.app.EXTRA_TARGET_ID"
    internal const val EXTRA_TARGET_ROOM = "sh.tunn.app.EXTRA_TARGET_ROOM"
    internal const val EXTRA_TARGET_NODE = "sh.tunn.app.EXTRA_TARGET_NODE"
    internal const val EXTRA_TARGET_TAB = "sh.tunn.app.EXTRA_TARGET_TAB"
    internal const val EXTRA_TARGET_STATE = "sh.tunn.app.EXTRA_TARGET_STATE"
    internal const val EXTRA_TARGET_SINCE = "sh.tunn.app.EXTRA_TARGET_SINCE"
    internal const val EXTRA_TARGET_SNIPPET = "sh.tunn.app.EXTRA_TARGET_SNIPPET"
    internal const val EXTRA_FALLBACK_ROOM = "sh.tunn.app.EXTRA_FALLBACK_ROOM"
    internal const val EXTRA_FALLBACK_NODE = "sh.tunn.app.EXTRA_FALLBACK_NODE"
    internal const val EXTRA_FALLBACK_ID = "sh.tunn.app.EXTRA_FALLBACK_ID"

    private const val NOTIF_EXTRA_ID = "tunn_id"
    private const val NOTIF_EXTRA_ROOM = "tunn_room"
    private const val NOTIF_EXTRA_NODE = "tunn_node"
    private const val NOTIF_EXTRA_TAB = "tunn_tab"

    fun ensureChannel(context: Context) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        if (nm.getNotificationChannel(CHANNEL_ID) != null) return
        val channel = NotificationChannel(
            CHANNEL_ID,
            CHANNEL_NAME,
            NotificationManager.IMPORTANCE_HIGH,
        ).apply {
            description = "Alerts when a remote coding agent needs your attention"
            enableVibration(true)
        }
        nm.createNotificationChannel(channel)
    }

    fun ensureLiveChannel(context: Context) {
        if (Build.VERSION.SDK_INT < Build.VERSION_CODES.O) return
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        if (nm.getNotificationChannel(LIVE_CHANNEL_ID) != null) return
        val channel = NotificationChannel(
            LIVE_CHANNEL_ID,
            LIVE_CHANNEL_NAME,
            NotificationManager.IMPORTANCE_LOW,
        ).apply {
            description = "Silent ongoing count of active coding agents in your room"
            setSound(null, null)
            enableVibration(false)
            setShowBadge(false)
        }
        nm.createNotificationChannel(channel)
    }

    fun showLiveSummaryNotification(
        context: Context,
        working: Int,
        blocked: Int,
        error: Int,
        done: Int,
        isEnd: Boolean,
    ) {
        val presentation = formatLiveSummaryNotification(
            working = working,
            blocked = blocked,
            error = error,
            done = done,
            isEnd = isEnd,
        )
        if (!presentation.ongoing && !isLiveSummaryShown(context)) {
            return
        }
        ensureLiveChannel(context)

        val launchIntent = Intent(context, MainActivity::class.java).apply {
            flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
            putExtra(EXTRA_OPEN_INBOX, true)
        }
        val pendingIntent = PendingIntent.getActivity(
            context,
            LIVE_SUMMARY_NOTIFICATION_ID,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

        val builder = NotificationCompat.Builder(context, LIVE_CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_stat_tunn)
            .setContentTitle(presentation.title)
            .setContentText(presentation.text)
            .setPriority(NotificationCompat.PRIORITY_LOW)
            .setCategory(NotificationCompat.CATEGORY_STATUS)
            .setVisibility(NotificationCompat.VISIBILITY_PUBLIC)
            .setOnlyAlertOnce(true)
            .setSilent(true)
            .setOngoing(presentation.ongoing)
            .setAutoCancel(!presentation.ongoing)
            .setContentIntent(pendingIntent)

        if (!presentation.ongoing) {
            builder.setTimeoutAfter(LIVE_SUMMARY_END_TIMEOUT_MS)
        }

        try {
            NotificationManagerCompat.from(context).notify(
                LIVE_SUMMARY_TAG,
                LIVE_SUMMARY_NOTIFICATION_ID,
                builder.build(),
            )
        } catch (se: SecurityException) {
            Log.w(TAG, "Missing POST_NOTIFICATIONS permission; skipping live summary display", se)
        }
    }

    fun cancelLiveSummaryNotification(context: Context) {
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        nm.cancel(LIVE_SUMMARY_TAG, LIVE_SUMMARY_NOTIFICATION_ID)
    }

    fun isLiveSummaryShown(context: Context): Boolean {
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return false
        val active = runCatching { nm.activeNotifications }.getOrNull() ?: return false
        return active.any { sbn -> isLiveSummaryNotification(sbn.tag, sbn.id) }
    }

    private fun isLiveSummaryNotification(tag: String?, id: Int): Boolean =
        tag == LIVE_SUMMARY_TAG && id == LIVE_SUMMARY_NOTIFICATION_ID

    internal fun populateAlertLaunchIntent(
        intent: Intent,
        envelope: PushAlertEnvelope,
        presentation: PushAlertPresentation?,
    ): Intent = intent.apply {
        flags = Intent.FLAG_ACTIVITY_SINGLE_TOP or Intent.FLAG_ACTIVITY_CLEAR_TOP
        putExtra(EXTRA_FROM_NOTIFICATION, true)
        if (presentation != null) {
            putExtra(EXTRA_TARGET_ID, presentation.target["id"] ?: envelope.id)
            putExtra(EXTRA_TARGET_ROOM, presentation.target["room"] ?: envelope.room)
            putExtra(EXTRA_TARGET_NODE, presentation.target["node"] ?: envelope.node)
            putExtra(EXTRA_TARGET_TAB, presentation.target["tab"] ?: presentation.agent.tab)
            putExtra(EXTRA_TARGET_STATE, presentation.target["state"] ?: presentation.agent.state)
            putExtra(EXTRA_TARGET_SINCE, presentation.target["since"] ?: "")
            val snippet = presentation.target["snippet"] ?: presentation.snippet
            if (!snippet.isNullOrEmpty()) {
                putExtra(EXTRA_TARGET_SNIPPET, snippet)
            }
        } else {
            putExtra(EXTRA_FALLBACK_ROOM, envelope.room)
            putExtra(EXTRA_FALLBACK_NODE, envelope.node)
            putExtra(EXTRA_FALLBACK_ID, envelope.id)
        }
    }

    fun showAlertNotification(
        context: Context,
        envelope: PushAlertEnvelope,
        presentation: PushAlertPresentation?,
    ) {
        ensureChannel(context)

        val launchIntent = populateAlertLaunchIntent(
            intent = Intent(context, MainActivity::class.java),
            envelope = envelope,
            presentation = presentation,
        )

        val notificationId = envelope.id.hashCode()
        val pendingIntent = PendingIntent.getActivity(
            context,
            notificationId,
            launchIntent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE,
        )

        val title: String
        val contentText: String
        val tag: String
        val notifExtras = Bundle().apply {
            putString(NOTIF_EXTRA_ID, envelope.id)
            putString(NOTIF_EXTRA_ROOM, envelope.room)
        }

        if (presentation != null) {
            title = presentation.title
            contentText = if (presentation.body.isNotEmpty()) {
                "${presentation.subtitle} — ${presentation.body}"
            } else {
                presentation.subtitle
            }
            tag = presentation.threadIdentifier
            notifExtras.putString(NOTIF_EXTRA_NODE, presentation.target["node"] ?: envelope.node)
            notifExtras.putString(NOTIF_EXTRA_TAB, presentation.target["tab"] ?: presentation.agent.tab)
        } else {
            title = "tunn.sh"
            contentText = "An agent needs your attention"
            tag = "fallback:${envelope.node}"
            notifExtras.putString(NOTIF_EXTRA_NODE, envelope.node)
        }

        val notification = NotificationCompat.Builder(context, CHANNEL_ID)
            .setSmallIcon(R.drawable.ic_stat_tunn)
            .setContentTitle(title)
            .setContentText(contentText)
            .setStyle(NotificationCompat.BigTextStyle().bigText(contentText))
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .setDefaults(NotificationCompat.DEFAULT_ALL)
            .setCategory(NotificationCompat.CATEGORY_MESSAGE)
            .setAutoCancel(true)
            .setContentIntent(pendingIntent)
            .addExtras(notifExtras)
            .build()

        try {
            NotificationManagerCompat.from(context).notify(tag, notificationId, notification)
        } catch (se: SecurityException) {
            Log.w(TAG, "Missing POST_NOTIFICATIONS permission; skipping notification display", se)
        }
    }

    fun clearDeliveredNotifications(
        context: Context,
        node: String?,
        tab: String?,
    ) {
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        val normalizedNode = node?.takeIf { it.isNotEmpty() }
        val normalizedTab = tab?.takeIf { it.isNotEmpty() }

        if (normalizedNode == null && normalizedTab == null) {
            val active = runCatching { nm.activeNotifications }.getOrNull() ?: return
            for (sbn in active) {
                if (isLiveSummaryNotification(sbn.tag, sbn.id)) continue
                nm.cancel(sbn.tag, sbn.id)
            }
            return
        }

        val active = runCatching { nm.activeNotifications }.getOrNull() ?: return
        for (sbn in active) {
            if (isLiveSummaryNotification(sbn.tag, sbn.id)) continue
            val extras = sbn.notification.extras
            val targetNode = extras?.getString(NOTIF_EXTRA_NODE)
            val targetTab = extras?.getString(NOTIF_EXTRA_TAB)
            val tag = sbn.tag ?: ""

            val matches = when {
                normalizedNode != null && normalizedTab != null ->
                    (targetNode == normalizedNode && targetTab == normalizedTab) ||
                        tag == "$normalizedNode:$normalizedTab"
                normalizedNode != null ->
                    targetNode == normalizedNode ||
                        tag.startsWith("$normalizedNode:") ||
                        tag == "fallback:$normalizedNode"
                normalizedTab != null ->
                    targetTab == normalizedTab
                else -> false
            }

            if (matches) {
                nm.cancel(sbn.tag, sbn.id)
            }
        }
    }

    fun removeDeliveredNotificationsForDismiss(
        context: Context,
        dismiss: PushAlertDismiss,
    ) {
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        val active = runCatching { nm.activeNotifications }.getOrNull() ?: return
        for (sbn in active) {
            if (isLiveSummaryNotification(sbn.tag, sbn.id)) continue
            val extras = sbn.notification.extras
            if (deliveredNotificationMatchesDismiss(
                    notifId = extras?.getString(NOTIF_EXTRA_ID),
                    notifRoom = extras?.getString(NOTIF_EXTRA_ROOM),
                    notifNode = extras?.getString(NOTIF_EXTRA_NODE),
                    dismiss = dismiss,
                )
            ) {
                nm.cancel(sbn.tag, sbn.id)
            }
        }
    }

    fun reconcileDeliveredNotifications(
        context: Context,
        roomId: String,
        onlineNodes: Set<String>,
        activeAlertIds: Set<String>,
    ) {
        if (roomId.isEmpty() || onlineNodes.isEmpty()) return
        val nm = context.getSystemService(Context.NOTIFICATION_SERVICE) as? NotificationManager
            ?: return
        val active = runCatching { nm.activeNotifications }.getOrNull() ?: return
        for (sbn in active) {
            if (isLiveSummaryNotification(sbn.tag, sbn.id)) continue
            val extras = sbn.notification.extras
            if (deliveredNotificationShouldRemoveForRoomReconcile(
                    notifId = extras?.getString(NOTIF_EXTRA_ID),
                    notifRoom = extras?.getString(NOTIF_EXTRA_ROOM),
                    notifNode = extras?.getString(NOTIF_EXTRA_NODE),
                    roomId = roomId,
                    onlineNodes = onlineNodes,
                    activeAlertIds = activeAlertIds,
                )
            ) {
                nm.cancel(sbn.tag, sbn.id)
            }
        }
    }

    /**
     * Extracts the typed [BridgePushTapPayload] from a notification launch or
     * `onNewIntent` [Intent], returning `null` for non-notification intents.
     */
    fun extractTapPayload(intent: Intent?): BridgePushTapPayload? {
        if (intent == null || !intent.getBooleanExtra(EXTRA_FROM_NOTIFICATION, false)) {
            return null
        }

        val targetNode = intent.getStringExtra(EXTRA_TARGET_NODE)?.takeIf { it.isNotEmpty() }
        val targetTab = intent.getStringExtra(EXTRA_TARGET_TAB)?.takeIf { it.isNotEmpty() }
        if (targetNode != null && targetTab != null) {
            return BridgePushTapPayload(
                node = targetNode,
                tab = targetTab,
                state = intent.getStringExtra(EXTRA_TARGET_STATE)?.takeIf { it.isNotEmpty() },
                since = intent.getStringExtra(EXTRA_TARGET_SINCE) ?: "",
                snippet = intent.getStringExtra(EXTRA_TARGET_SNIPPET)?.takeIf { it.isNotEmpty() },
                room = intent.getStringExtra(EXTRA_TARGET_ROOM)?.takeIf { it.isNotEmpty() },
                id = intent.getStringExtra(EXTRA_TARGET_ID)?.takeIf { it.isNotEmpty() },
            )
        }

        val room = intent.getStringExtra(EXTRA_FALLBACK_ROOM)?.takeIf { it.isNotEmpty() }
        val node = intent.getStringExtra(EXTRA_FALLBACK_NODE)?.takeIf { it.isNotEmpty() }
        val id = intent.getStringExtra(EXTRA_FALLBACK_ID)?.takeIf { it.isNotEmpty() }
        if (room == null && node == null && id == null) {
            return null
        }
        return BridgePushTapPayload(
            node = node,
            tab = null,
            state = null,
            since = null,
            snippet = null,
            room = room,
            id = id,
        )
    }

    fun clearTapExtras(intent: Intent?) {
        if (intent == null) return
        intent.removeExtra(EXTRA_FROM_NOTIFICATION)
        intent.removeExtra(EXTRA_TARGET_ID)
        intent.removeExtra(EXTRA_TARGET_ROOM)
        intent.removeExtra(EXTRA_TARGET_NODE)
        intent.removeExtra(EXTRA_TARGET_TAB)
        intent.removeExtra(EXTRA_TARGET_STATE)
        intent.removeExtra(EXTRA_TARGET_SINCE)
        intent.removeExtra(EXTRA_TARGET_SNIPPET)
        intent.removeExtra(EXTRA_FALLBACK_ROOM)
        intent.removeExtra(EXTRA_FALLBACK_NODE)
        intent.removeExtra(EXTRA_FALLBACK_ID)
    }

    private fun isNetworkDiagnosticDeepLink(uri: Uri?): Boolean {
        if (uri == null) return false
        val path = uri.path
        return uri.scheme.equals("tunn", ignoreCase = true) &&
            uri.host.equals("network-diagnostic", ignoreCase = true) &&
            (path.isNullOrEmpty() || path == "/")
    }

    private fun isPairingAppLink(uri: Uri?): Boolean {
        if (uri == null) return false
        val path = uri.path
        return uri.scheme.equals("https", ignoreCase = true) &&
            uri.host.equals("app.tunn.sh", ignoreCase = true) &&
            (path.isNullOrEmpty() || path == "/")
    }

    /**
     * Extracts a `tunn://inbox` deep link from a Live Status notification tap
     * ([EXTRA_OPEN_INBOX]) or a `tunn://inbox` URI launch intent, a
     * `tunn://network-diagnostic` URI launch intent (verbatim, preserving query
     * parameters), or an `https://app.tunn.sh` pairing App Link URI (verbatim,
     * preserving the `#fragment`).
     */
    fun extractDeepLink(intent: Intent?): String? {
        if (intent == null) return null
        if (intent.getBooleanExtra(EXTRA_OPEN_INBOX, false)) {
            return "tunn://inbox"
        }
        val uri = intent.data
        if (uri != null &&
            uri.scheme.equals("tunn", ignoreCase = true) &&
            uri.host.equals("inbox", ignoreCase = true)
        ) {
            return "tunn://inbox"
        }
        if (isNetworkDiagnosticDeepLink(uri)) {
            return uri?.toString()
        }
        if (isPairingAppLink(uri)) {
            return uri?.toString()
        }
        return null
    }

    fun clearDeepLinkExtras(intent: Intent?) {
        if (intent == null) return
        intent.removeExtra(EXTRA_OPEN_INBOX)
        val uri = intent.data
        if ((uri != null &&
                uri.scheme.equals("tunn", ignoreCase = true) &&
                uri.host.equals("inbox", ignoreCase = true)) ||
            isNetworkDiagnosticDeepLink(uri) ||
            isPairingAppLink(uri)
        ) {
            intent.data = null
        }
    }
}

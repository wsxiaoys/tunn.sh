package sh.tunn.app

import android.app.Notification
import android.app.NotificationManager
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import android.service.notification.StatusBarNotification
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentMatchers.anyBoolean
import org.mockito.ArgumentMatchers.anyString
import org.mockito.Mockito.`when`
import org.mockito.Mockito.doAnswer
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify

class TunnNotificationHelperTest {

    private fun fakeUri(
        raw: String,
        scheme: String?,
        host: String?,
        path: String?,
    ): Uri {
        val uri = mock(Uri::class.java)
        `when`(uri.scheme).thenReturn(scheme)
        `when`(uri.host).thenReturn(host)
        `when`(uri.path).thenReturn(path)
        `when`(uri.toString()).thenReturn(raw)
        return uri
    }

    private fun fakeIntent(initialData: Uri? = null): Intent {
        val extras = LinkedHashMap<String, Any?>()
        var currentData: Uri? = initialData
        val intent = mock(Intent::class.java)

        `when`(intent.putExtra(anyString(), anyBoolean())).thenAnswer { inv ->
            extras[inv.getArgument(0)] = inv.getArgument<Boolean>(1)
            intent
        }
        `when`(intent.putExtra(anyString(), anyString())).thenAnswer { inv ->
            extras[inv.getArgument(0)] = inv.getArgument<String>(1)
            intent
        }
        `when`(intent.getBooleanExtra(anyString(), anyBoolean())).thenAnswer { inv ->
            val key = inv.getArgument<String>(0)
            val fallback = inv.getArgument<Boolean>(1)
            (extras[key] as? Boolean) ?: fallback
        }
        `when`(intent.getStringExtra(anyString())).thenAnswer { inv ->
            extras[inv.getArgument(0)] as? String
        }
        doAnswer { inv ->
            extras.remove(inv.getArgument(0))
            null
        }.`when`(intent).removeExtra(anyString())
        `when`(intent.data).thenAnswer { currentData }
        `when`(intent.setData(org.mockito.ArgumentMatchers.nullable(Uri::class.java))).thenAnswer { inv ->
            currentData = inv.getArgument(0)
            intent
        }
        return intent
    }

    @Test
    fun extractAndClearNetworkDiagnosticDeepLinkPreservesQueryParameters() {
        val raw = "tunn://network-diagnostic?start=1&hold=45&loop=true&share=0"
        val intent = fakeIntent(
            initialData = fakeUri(
                raw = raw,
                scheme = "tunn",
                host = "network-diagnostic",
                path = "",
            ),
        )

        assertEquals(raw, TunnNotificationHelper.extractDeepLink(intent))

        TunnNotificationHelper.clearDeepLinkExtras(intent)
        assertNull(intent.data)
        assertNull(TunnNotificationHelper.extractDeepLink(intent))
    }

    @Test
    fun extractNetworkDiagnosticDeepLinkAcceptsTrailingSlashAndCaseInsensitiveSchemeHost() {
        val raw = "TUNN://Network-Diagnostic/?start=true"
        val intent = fakeIntent(
            initialData = fakeUri(
                raw = raw,
                scheme = "TUNN",
                host = "Network-Diagnostic",
                path = "/",
            ),
        )

        assertEquals(raw, TunnNotificationHelper.extractDeepLink(intent))

        TunnNotificationHelper.clearDeepLinkExtras(intent)
        assertNull(intent.data)
    }

    @Test
    fun extractNetworkDiagnosticDeepLinkRejectsSubpaths() {
        val raw = "tunn://network-diagnostic/extra"
        val uri = fakeUri(
            raw = raw,
            scheme = "tunn",
            host = "network-diagnostic",
            path = "/extra",
        )
        val intent = fakeIntent(initialData = uri)

        assertNull(TunnNotificationHelper.extractDeepLink(intent))

        TunnNotificationHelper.clearDeepLinkExtras(intent)
        assertEquals(uri, intent.data)
    }

    @Test
    fun extractPairingAppLinkAcceptsRootAndEmptyPathAndClearsData() {
        val slashRaw = "https://app.tunn.sh/#t=abc"
        val slashIntent = fakeIntent(
            initialData = fakeUri(
                raw = slashRaw,
                scheme = "https",
                host = "app.tunn.sh",
                path = "/",
            ),
        )
        assertEquals(slashRaw, TunnNotificationHelper.extractDeepLink(slashIntent))
        TunnNotificationHelper.clearDeepLinkExtras(slashIntent)
        assertNull(slashIntent.data)

        val emptyRaw = "https://app.tunn.sh#t=abc"
        val emptyIntent = fakeIntent(
            initialData = fakeUri(
                raw = emptyRaw,
                scheme = "https",
                host = "app.tunn.sh",
                path = "",
            ),
        )
        assertEquals(emptyRaw, TunnNotificationHelper.extractDeepLink(emptyIntent))
        TunnNotificationHelper.clearDeepLinkExtras(emptyIntent)
        assertNull(emptyIntent.data)
    }

    @Test
    fun extractPairingAppLinkRejectsLegacyAppPathAndHost() {
        val legacyPathUri = fakeUri(
            raw = "https://app.tunn.sh/app#t=abc",
            scheme = "https",
            host = "app.tunn.sh",
            path = "/app",
        )
        val legacyPathIntent = fakeIntent(initialData = legacyPathUri)
        assertNull(TunnNotificationHelper.extractDeepLink(legacyPathIntent))
        TunnNotificationHelper.clearDeepLinkExtras(legacyPathIntent)
        assertEquals(legacyPathUri, legacyPathIntent.data)

        val legacyHostUri = fakeUri(
            raw = "https://tunn.sh/app#t=abc",
            scheme = "https",
            host = "tunn.sh",
            path = "/app",
        )
        val legacyHostIntent = fakeIntent(initialData = legacyHostUri)
        assertNull(TunnNotificationHelper.extractDeepLink(legacyHostIntent))
        TunnNotificationHelper.clearDeepLinkExtras(legacyHostIntent)
        assertEquals(legacyHostUri, legacyHostIntent.data)
    }

    @Test
    fun richAlertTapPayloadIncludesRoomAndClearsAllTapExtras() {
        val envelope = PushAlertEnvelope(
            room = "hazy-gecko-59",
            node = "mac-studio",
            id = "alert-123",
            ct = "ct",
            sig = "sig",
            keys = listOf("k1"),
        )
        val presentation = PushAlertPresentation(
            title = "Claude Code",
            subtitle = "mac-studio · tab-1",
            body = "Needs confirmation",
            threadIdentifier = "mac-studio:tab-1",
            target = mapOf(
                "id" to "alert-123",
                "node" to "mac-studio",
                "tab" to "tab-1",
                "state" to "blocked",
                "since" to "2026-12-15T12:00:00Z",
                "snippet" to "Run tests?",
            ),
            agent = PushAlertAgent(
                tab = "tab-1",
                state = "blocked",
                since = "2026-12-15T12:00:00Z",
            ),
            snippet = "Run tests?",
        )

        val intent = TunnNotificationHelper.populateAlertLaunchIntent(
            intent = fakeIntent(),
            envelope = envelope,
            presentation = presentation,
        )

        val payload = TunnNotificationHelper.extractTapPayload(intent)
        assertNotNull(payload)
        assertEquals("mac-studio", payload!!.node)
        assertEquals("tab-1", payload.tab)
        assertEquals("blocked", payload.state)
        assertEquals("2026-12-15T12:00:00Z", payload.since)
        assertEquals("Run tests?", payload.snippet)
        assertEquals("hazy-gecko-59", payload.room)
        assertEquals("alert-123", payload.id)

        TunnNotificationHelper.clearTapExtras(intent)
        assertNull(intent.getStringExtra(TunnNotificationHelper.EXTRA_TARGET_ROOM))
        assertNull(TunnNotificationHelper.extractTapPayload(intent))
    }

    @Test
    fun fallbackAlertTapPayloadIncludesRoomNodeAndId() {
        val envelope = PushAlertEnvelope(
            room = "hazy-gecko-59",
            node = "mac-studio",
            id = "alert-456",
            ct = "ct",
            sig = "sig",
            keys = listOf("k1"),
        )

        val intent = TunnNotificationHelper.populateAlertLaunchIntent(
            intent = fakeIntent(),
            envelope = envelope,
            presentation = null,
        )

        val payload = TunnNotificationHelper.extractTapPayload(intent)
        assertNotNull(payload)
        assertEquals("hazy-gecko-59", payload!!.room)
        assertEquals("mac-studio", payload.node)
        assertEquals("alert-456", payload.id)
        assertNull(payload.tab)
    }

    private fun fakeBundle(values: Map<String, String?>): Bundle {
        val bundle = mock(Bundle::class.java)
        `when`(bundle.getString(anyString())).thenAnswer { inv ->
            values[inv.getArgument<String>(0)]
        }
        return bundle
    }

    private fun fakeStatusBarNotification(
        tag: String?,
        id: Int,
        notifId: String? = null,
        room: String? = null,
        node: String? = null,
        tab: String? = null,
        nullNotification: Boolean = false,
    ): StatusBarNotification {
        val sbn = mock(StatusBarNotification::class.java)
        `when`(sbn.tag).thenReturn(tag)
        `when`(sbn.id).thenReturn(id)
        if (!nullNotification) {
            val notif = mock(Notification::class.java)
            val extras = LinkedHashMap<String, String?>()
            if (notifId != null) extras["tunn_id"] = notifId
            if (room != null) extras["tunn_room"] = room
            if (node != null) extras["tunn_node"] = node
            if (tab != null) extras["tunn_tab"] = tab
            notif.extras = fakeBundle(extras)
            `when`(sbn.notification).thenReturn(notif)
        }
        return sbn
    }

    private fun mockNotificationManagerContext(
        active: Array<StatusBarNotification>,
    ): Pair<Context, NotificationManager> {
        val context = mock(Context::class.java)
        val nm = mock(NotificationManager::class.java)
        `when`(context.getSystemService(Context.NOTIFICATION_SERVICE)).thenReturn(nm)
        `when`(nm.activeNotifications).thenReturn(active)
        return context to nm
    }

    @Test
    fun isLiveSummaryShownReturnsTrueWhenMatchingNotificationIsActive() {
        val context = mock(Context::class.java)
        val nm = mock(NotificationManager::class.java)
        `when`(context.getSystemService(Context.NOTIFICATION_SERVICE)).thenReturn(nm)
        val activeNotifications = arrayOf(
            fakeStatusBarNotification("mac-studio:tab-1", 42),
            fakeStatusBarNotification(
                TunnNotificationHelper.LIVE_SUMMARY_TAG,
                TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            ),
        )
        `when`(nm.activeNotifications).thenReturn(activeNotifications)

        assertTrue(TunnNotificationHelper.isLiveSummaryShown(context))
    }

    @Test
    fun isLiveSummaryShownReturnsFalseWhenNoMatchingNotificationIsActive() {
        val context = mock(Context::class.java)
        val nm = mock(NotificationManager::class.java)
        `when`(context.getSystemService(Context.NOTIFICATION_SERVICE)).thenReturn(nm)

        // Empty active notifications list.
        `when`(nm.activeNotifications).thenReturn(emptyArray())
        assertFalse(TunnNotificationHelper.isLiveSummaryShown(context))

        // Non-matching tag or id.
        val nonMatchingNotifications = arrayOf(
            fakeStatusBarNotification("other_tag", TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID),
            fakeStatusBarNotification(TunnNotificationHelper.LIVE_SUMMARY_TAG, 1234),
            fakeStatusBarNotification(null, TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID),
        )
        `when`(nm.activeNotifications).thenReturn(nonMatchingNotifications)
        assertFalse(TunnNotificationHelper.isLiveSummaryShown(context))

        // activeNotifications throws -> guarded by runCatching.
        `when`(nm.activeNotifications).thenThrow(SecurityException("denied"))
        assertFalse(TunnNotificationHelper.isLiveSummaryShown(context))

        // Missing NotificationManager service.
        `when`(context.getSystemService(Context.NOTIFICATION_SERVICE)).thenReturn(null)
        assertFalse(TunnNotificationHelper.isLiveSummaryShown(context))
    }

    @Test
    fun showLiveSummaryNotificationSkipsNonOngoingWhenNotCurrentlyShown() {
        val context = mock(Context::class.java)
        val nm = mock(NotificationManager::class.java)
        `when`(context.getSystemService(Context.NOTIFICATION_SERVICE)).thenReturn(nm)
        `when`(nm.activeNotifications).thenReturn(emptyArray())

        // Zero active agents (ongoing=false) with no existing live summary must
        // return early without creating channels or posting an "All done" alert.
        TunnNotificationHelper.showLiveSummaryNotification(
            context = context,
            working = 0,
            blocked = 0,
            error = 0,
            done = 2,
            isEnd = false,
        )
        TunnNotificationHelper.showLiveSummaryNotification(
            context = context,
            working = 0,
            blocked = 0,
            error = 0,
            done = 0,
            isEnd = true,
        )

        verify(nm, times(2)).activeNotifications
        verify(context, never()).applicationContext
    }

    @Test
    fun clearDeliveredNotificationsAllCancelsAlertsAndPreservesLiveSummary() {
        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
        val rich = fakeStatusBarNotification(
            tag = "workstation-a:tab-1",
            id = 10,
            notifId = "a1",
            room = "room-1",
            node = "workstation-a",
            tab = "tab-1",
        )
        val fallback = fakeStatusBarNotification(
            tag = "fallback:workstation-b",
            id = 20,
            notifId = "a2",
            room = "room-1",
            node = "workstation-b",
        )
        val nullNotif = fakeStatusBarNotification(
            tag = "orphan",
            id = 30,
            nullNotification = true,
        )
        val (context, nm) = mockNotificationManagerContext(arrayOf(live, rich, fallback, nullNotif))

        TunnNotificationHelper.clearDeliveredNotifications(context, node = null, tab = null)

        verify(nm).cancel("workstation-a:tab-1", 10)
        verify(nm).cancel("fallback:workstation-b", 20)
        verify(nm).cancel("orphan", 30)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }

    @Test
    fun clearDeliveredNotificationsNodeAndTabMatchesExtrasOrTagAndPreservesOthers() {
        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            node = "node-a",
            tab = "tab-1",
        )
        val matchByExtras = fakeStatusBarNotification(
            tag = "custom-tag",
            id = 1,
            node = "node-a",
            tab = "tab-1",
        )
        val matchByTag = fakeStatusBarNotification(
            tag = "node-a:tab-1",
            id = 2,
            nullNotification = true,
        )
        val otherTab = fakeStatusBarNotification(
            tag = "node-a:tab-2",
            id = 3,
            node = "node-a",
            tab = "tab-2",
        )
        val otherNode = fakeStatusBarNotification(
            tag = "node-b:tab-1",
            id = 4,
            node = "node-b",
            tab = "tab-1",
        )
        val fallback = fakeStatusBarNotification(
            tag = "fallback:node-a",
            id = 5,
            node = "node-a",
        )
        val (context, nm) = mockNotificationManagerContext(
            arrayOf(live, matchByExtras, matchByTag, otherTab, otherNode, fallback),
        )

        TunnNotificationHelper.clearDeliveredNotifications(context, node = "node-a", tab = "tab-1")

        verify(nm).cancel("custom-tag", 1)
        verify(nm).cancel("node-a:tab-1", 2)
        verify(nm, never()).cancel("node-a:tab-2", 3)
        verify(nm, never()).cancel("node-b:tab-1", 4)
        verify(nm, never()).cancel("fallback:node-a", 5)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }

    @Test
    fun clearDeliveredNotificationsNodeOnlyIncludesFallbackAndTagPrefixWithoutPrefixCollision() {
        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            node = "node-1",
        )
        val matchByExtra = fakeStatusBarNotification(tag = "other", id = 1, node = "node-1", tab = "t1")
        val matchByTagPrefix = fakeStatusBarNotification(tag = "node-1:t2", id = 2)
        val matchFallback = fakeStatusBarNotification(tag = "fallback:node-1", id = 3)
        val similarNode = fakeStatusBarNotification(tag = "node-10:t1", id = 4, node = "node-10", tab = "t1")
        val otherFallback = fakeStatusBarNotification(tag = "fallback:node-10", id = 5)
        val (context, nm) = mockNotificationManagerContext(
            arrayOf(live, matchByExtra, matchByTagPrefix, matchFallback, similarNode, otherFallback),
        )

        TunnNotificationHelper.clearDeliveredNotifications(context, node = "node-1", tab = "")

        verify(nm).cancel("other", 1)
        verify(nm).cancel("node-1:t2", 2)
        verify(nm).cancel("fallback:node-1", 3)
        verify(nm, never()).cancel("node-10:t1", 4)
        verify(nm, never()).cancel("fallback:node-10", 5)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }

    @Test
    fun clearDeliveredNotificationsTabOnlyMatchesTargetTabAcrossNodes() {
        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            tab = "tab-x",
        )
        val matchA = fakeStatusBarNotification(tag = "node-a:tab-x", id = 1, node = "node-a", tab = "tab-x")
        val matchB = fakeStatusBarNotification(tag = "node-b:tab-x", id = 2, node = "node-b", tab = "tab-x")
        val otherTab = fakeStatusBarNotification(tag = "node-a:tab-y", id = 3, node = "node-a", tab = "tab-y")
        val noTab = fakeStatusBarNotification(tag = "fallback:node-a", id = 4, node = "node-a")
        val (context, nm) = mockNotificationManagerContext(arrayOf(live, matchA, matchB, otherTab, noTab))

        TunnNotificationHelper.clearDeliveredNotifications(context, node = "", tab = "tab-x")

        verify(nm).cancel("node-a:tab-x", 1)
        verify(nm).cancel("node-b:tab-x", 2)
        verify(nm, never()).cancel("node-a:tab-y", 3)
        verify(nm, never()).cancel("fallback:node-a", 4)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }

    @Test
    fun removeDeliveredNotificationsForDismissCancelsMatchingAlertsOnly() {
        val dismiss = PushAlertDismiss(
            v = 1,
            action = "dismiss",
            id = "alert-1",
            room = "room-1",
            node = "workstation-a",
            sig = "sig",
        )
        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            notifId = "alert-1",
            room = "room-1",
            node = "workstation-a",
        )
        val exactMatch = fakeStatusBarNotification(
            tag = "workstation-a:tab-1",
            id = 1,
            notifId = "alert-1",
            room = "room-1",
            node = "workstation-a",
        )
        val idOnlyMatch = fakeStatusBarNotification(
            tag = "fallback:workstation-a",
            id = 2,
            notifId = "alert-1",
        )
        val wrongId = fakeStatusBarNotification(
            tag = "workstation-a:tab-1",
            id = 3,
            notifId = "alert-2",
            room = "room-1",
            node = "workstation-a",
        )
        val wrongRoom = fakeStatusBarNotification(
            tag = "workstation-a:tab-1",
            id = 4,
            notifId = "alert-1",
            room = "room-2",
            node = "workstation-a",
        )
        val wrongNode = fakeStatusBarNotification(
            tag = "workstation-b:tab-1",
            id = 5,
            notifId = "alert-1",
            room = "room-1",
            node = "workstation-b",
        )
        val missingNotif = fakeStatusBarNotification(tag = "orphan", id = 6, nullNotification = true)
        val (context, nm) = mockNotificationManagerContext(
            arrayOf(live, exactMatch, idOnlyMatch, wrongId, wrongRoom, wrongNode, missingNotif),
        )

        TunnNotificationHelper.removeDeliveredNotificationsForDismiss(context, dismiss)

        verify(nm).cancel("workstation-a:tab-1", 1)
        verify(nm).cancel("fallback:workstation-a", 2)
        verify(nm, never()).cancel("workstation-a:tab-1", 3)
        verify(nm, never()).cancel("workstation-a:tab-1", 4)
        verify(nm, never()).cancel("workstation-b:tab-1", 5)
        verify(nm, never()).cancel("orphan", 6)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }

    @Test
    fun reconcileDeliveredNotificationsCancelsStaleOnlineRoomAlertsAndGuardsEmptyInputs() {
        // Empty roomId or onlineNodes must return before querying NotificationManager.
        val guardContext = mock(Context::class.java)
        TunnNotificationHelper.reconcileDeliveredNotifications(
            context = guardContext,
            roomId = "",
            onlineNodes = setOf("node-a"),
            activeAlertIds = emptySet(),
        )
        TunnNotificationHelper.reconcileDeliveredNotifications(
            context = guardContext,
            roomId = "room-1",
            onlineNodes = emptySet(),
            activeAlertIds = emptySet(),
        )
        verify(guardContext, never()).getSystemService(Context.NOTIFICATION_SERVICE)

        val live = fakeStatusBarNotification(
            tag = TunnNotificationHelper.LIVE_SUMMARY_TAG,
            id = TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
            notifId = "stale-1",
            room = "room-1",
            node = "node-a",
        )
        val staleOnline = fakeStatusBarNotification(
            tag = "node-a:tab-1",
            id = 1,
            notifId = "stale-1",
            room = "room-1",
            node = "node-a",
        )
        val stillActive = fakeStatusBarNotification(
            tag = "node-a:tab-2",
            id = 2,
            notifId = "active-1",
            room = "room-1",
            node = "node-a",
        )
        val offlineNode = fakeStatusBarNotification(
            tag = "node-offline:tab-1",
            id = 3,
            notifId = "stale-2",
            room = "room-1",
            node = "node-offline",
        )
        val otherRoom = fakeStatusBarNotification(
            tag = "node-a:tab-3",
            id = 4,
            notifId = "stale-3",
            room = "room-2",
            node = "node-a",
        )
        val missingExtras = fakeStatusBarNotification(tag = "orphan", id = 5, nullNotification = true)
        val (context, nm) = mockNotificationManagerContext(
            arrayOf(live, staleOnline, stillActive, offlineNode, otherRoom, missingExtras),
        )

        TunnNotificationHelper.reconcileDeliveredNotifications(
            context = context,
            roomId = "room-1",
            onlineNodes = setOf("node-a"),
            activeAlertIds = setOf("active-1"),
        )

        verify(nm).cancel("node-a:tab-1", 1)
        verify(nm, never()).cancel("node-a:tab-2", 2)
        verify(nm, never()).cancel("node-offline:tab-1", 3)
        verify(nm, never()).cancel("node-a:tab-3", 4)
        verify(nm, never()).cancel("orphan", 5)
        verify(nm, never()).cancel(
            TunnNotificationHelper.LIVE_SUMMARY_TAG,
            TunnNotificationHelper.LIVE_SUMMARY_NOTIFICATION_ID,
        )
    }
}

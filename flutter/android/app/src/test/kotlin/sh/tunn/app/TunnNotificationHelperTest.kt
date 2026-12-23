package sh.tunn.app

import android.app.NotificationManager
import android.content.Context
import android.content.Intent
import android.net.Uri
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

    private fun fakeStatusBarNotification(tag: String?, id: Int): StatusBarNotification {
        val sbn = mock(StatusBarNotification::class.java)
        `when`(sbn.tag).thenReturn(tag)
        `when`(sbn.id).thenReturn(id)
        return sbn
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
}

package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class TunnBrowserPoliciesTest {

    @Test
    fun isValidLoadUrlMatchesIosBadUrlValidation() {
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("http://laptop.tunn:8080"))
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("https://example.com/path?a=1#frag"))
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("about:blank"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl(""))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("   "))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("http://"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("https://example.com/a b"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("no-scheme"))
    }

    @Test
    fun isLocalProxyHostMatchesBareHostAndHostWithPort() {
        assertTrue(TunnBrowserPolicies.isLocalProxyHost("127.0.0.1", "127.0.0.1", 8080))
        assertTrue(TunnBrowserPolicies.isLocalProxyHost("127.0.0.1:8080", "127.0.0.1", 8080))
        assertFalse(TunnBrowserPolicies.isLocalProxyHost("127.0.0.1:9090", "127.0.0.1", 8080))
        assertFalse(TunnBrowserPolicies.isLocalProxyHost("127.0.0.1:0", "127.0.0.1", 0))
        assertFalse(TunnBrowserPolicies.isLocalProxyHost("example.com", "127.0.0.1", 8080))
        assertFalse(TunnBrowserPolicies.isLocalProxyHost(null, "127.0.0.1", 8080))
        assertFalse(TunnBrowserPolicies.isLocalProxyHost("127.0.0.1", "", 8080))
    }

    @Test
    fun shouldProceedProxyAuthEnforcesRealmUserAndRetryBudget() {
        assertTrue(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "127.0.0.1",
                realm = "tunn.sh",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "u",
                consecutiveFailures = 0,
            ),
        )
        assertTrue(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "127.0.0.1:18080",
                realm = "tunn.sh",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "u",
                consecutiveFailures = 1,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "127.0.0.1",
                realm = "tunn.sh",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "u",
                consecutiveFailures = TunnBrowserPolicies.MAX_CONSECUTIVE_PROXY_AUTH_FAILURES,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "127.0.0.1",
                realm = "other-realm",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "u",
                consecutiveFailures = 0,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "127.0.0.1",
                realm = "tunn.sh",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "",
                consecutiveFailures = 0,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldProceedProxyAuth(
                host = "example.com",
                realm = "tunn.sh",
                proxyHost = "127.0.0.1",
                proxyPort = 18080,
                proxyUser = "u",
                consecutiveFailures = 0,
            ),
        )
    }

    @Test
    fun evaluateRenderProcessReloadCapsConsecutiveReloadsAndResetsAfterCooldown() {
        val first = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 1_000L,
            lastReloadElapsedMs = 0L,
            consecutiveReloads = 0,
        )
        assertTrue(first.shouldReload)
        assertEquals(1, first.nextConsecutiveReloads)
        assertEquals(1_000L, first.nextLastReloadElapsedMs)

        val second = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L,
            lastReloadElapsedMs = first.nextLastReloadElapsedMs,
            consecutiveReloads = first.nextConsecutiveReloads,
        )
        assertTrue(second.shouldReload)
        assertEquals(2, second.nextConsecutiveReloads)
        assertEquals(5_000L, second.nextLastReloadElapsedMs)

        // Third crash within the 30s window must not reload (breaks crash loop).
        val third = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS,
            lastReloadElapsedMs = second.nextLastReloadElapsedMs,
            consecutiveReloads = second.nextConsecutiveReloads,
        )
        assertFalse(third.shouldReload)
        assertEquals(2, third.nextConsecutiveReloads)
        assertEquals(5_000L, third.nextLastReloadElapsedMs)

        // Strictly past the cooldown window resets the budget.
        val afterCooldown = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS + 1L,
            lastReloadElapsedMs = third.nextLastReloadElapsedMs,
            consecutiveReloads = third.nextConsecutiveReloads,
        )
        assertTrue(afterCooldown.shouldReload)
        assertEquals(1, afterCooldown.nextConsecutiveReloads)
        assertEquals(5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS + 1L, afterCooldown.nextLastReloadElapsedMs)
    }

    @Test
    fun nextChromeCollapsedAppliesScrollHysteresis() {
        // Near top always expands chrome regardless of delta.
        assertFalse(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 16, lastScrollY = 0, currentlyCollapsed = true))
        assertFalse(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 0, lastScrollY = 0, currentlyCollapsed = true))

        // Scrolling down past +24 collapses.
        assertTrue(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 100, lastScrollY = 75, currentlyCollapsed = false))
        // Exactly +24 stays unchanged.
        assertFalse(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 100, lastScrollY = 76, currentlyCollapsed = false))

        // Scrolling up past -16 expands.
        assertFalse(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 83, lastScrollY = 100, currentlyCollapsed = true))
        // Exactly -16 stays collapsed.
        assertTrue(TunnBrowserPolicies.nextChromeCollapsed(scrollY = 84, lastScrollY = 100, currentlyCollapsed = true))
    }

    @Test
    fun pageZoomClampingAndTextZoomConversion() {
        assertEquals(0.5, TunnBrowserPolicies.clampPageZoom(0.1), 0.0)
        assertEquals(3.0, TunnBrowserPolicies.clampPageZoom(5.0), 0.0)
        assertEquals(1.25, TunnBrowserPolicies.clampPageZoom(1.25), 0.0)

        assertEquals(50, TunnBrowserPolicies.pageZoomToTextZoom(0.2))
        assertEquals(150, TunnBrowserPolicies.pageZoomToTextZoom(1.5))
        assertEquals(300, TunnBrowserPolicies.pageZoomToTextZoom(4.0))

        assertEquals(0.5, TunnBrowserPolicies.textZoomToPageZoom(25), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.textZoomToPageZoom(100), 0.0)
        assertEquals(3.0, TunnBrowserPolicies.textZoomToPageZoom(500), 0.0)
    }

    @Test
    fun normalizeProgressClampsToUnitInterval() {
        assertEquals(0.0, TunnBrowserPolicies.normalizeProgress(-10), 0.0)
        assertEquals(0.0, TunnBrowserPolicies.normalizeProgress(0), 0.0)
        assertEquals(0.42, TunnBrowserPolicies.normalizeProgress(42), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.normalizeProgress(100), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.normalizeProgress(150), 0.0)
    }

    @Test
    fun activeFindMatchIsOneBasedWhenMatchesExist() {
        assertEquals(0, TunnBrowserPolicies.activeFindMatch(0, 0))
        assertEquals(0, TunnBrowserPolicies.activeFindMatch(3, 0))
        assertEquals(1, TunnBrowserPolicies.activeFindMatch(0, 5))
        assertEquals(5, TunnBrowserPolicies.activeFindMatch(4, 5))
    }

    @Test
    fun decodeEvaluateJavascriptResultHandlesNullQuotedStringsAndPrimitives() {
        assertNull(TunnBrowserPolicies.decodeEvaluateJavascriptResult(null))
        assertNull(TunnBrowserPolicies.decodeEvaluateJavascriptResult("null"))
        assertEquals("hello", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"hello\""))
        assertEquals("line1\n\"quoted\"", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"line1\\n\\\"quoted\\\"\""))
        assertEquals("", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"\""))
        assertEquals("42", TunnBrowserPolicies.decodeEvaluateJavascriptResult("42"))
        assertEquals("true", TunnBrowserPolicies.decodeEvaluateJavascriptResult("true"))
        assertEquals("{\"a\":1}", TunnBrowserPolicies.decodeEvaluateJavascriptResult("{\"a\":1}"))
        // Malformed JSON string falls back to raw text without throwing.
        assertEquals("\"unterminated\\\"", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"unterminated\\\""))
    }

    @Test
    fun dialogTitleForHostFallsBackToPage() {
        assertEquals("localhost", TunnBrowserPolicies.dialogTitleForHost("localhost"))
        assertEquals("Page", TunnBrowserPolicies.dialogTitleForHost(""))
        assertEquals("Page", TunnBrowserPolicies.dialogTitleForHost(null))
    }
}

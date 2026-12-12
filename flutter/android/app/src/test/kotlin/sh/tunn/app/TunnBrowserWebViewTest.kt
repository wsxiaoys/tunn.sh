package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Test

class TunnBrowserWebViewTest {

    @Test
    fun schemeDecisionAllowsWebSchemes() {
        val allowed = listOf("http", "https", "HTTP", "HTTPS", "about", "data", "blob", "javascript")
        for (scheme in allowed) {
            assertEquals(
                "Expected $scheme to load in WebView",
                BrowserSchemeDecision.ALLOW_IN_WEBVIEW,
                TunnBrowserWebView.schemeDecision(scheme),
            )
        }
        assertEquals(
            "Expected null scheme to load in WebView",
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW,
            TunnBrowserWebView.schemeDecision(null),
        )
    }

    @Test
    fun schemeDecisionOpensAllowlistedExternalSchemes() {
        val external = listOf("mailto", "tel", "sms", "MAILTO", "Tel", "SMS")
        for (scheme in external) {
            assertEquals(
                "Expected $scheme to open externally",
                BrowserSchemeDecision.OPEN_EXTERNALLY,
                TunnBrowserWebView.schemeDecision(scheme),
            )
        }
    }

    @Test
    fun schemeDecisionBlocksOtherSchemes() {
        val blocked = listOf("file", "intent", "market", "facetime", "custom", "")
        for (scheme in blocked) {
            assertEquals(
                "Expected $scheme to be blocked",
                BrowserSchemeDecision.BLOCK,
                TunnBrowserWebView.schemeDecision(scheme),
            )
        }
    }

    @Test
    fun pooledReuseDecisionReloadsNeverLoadedEntryWhenTargetUrlExists() {
        val decision = pooledReuseDecision(
            hasLoadedOnce = false,
            hasCommittedUrl = false,
            targetUrl = "http://localhost:3000",
        )
        assertNotEquals(PooledReuse.REUSE_AS_IS, decision)
        assertEquals(PooledReuse.REUSE_AND_LOAD, decision)
    }

    @Test
    fun pooledReuseDecisionReusesGenuinelyLoadedEntryAsIs() {
        assertEquals(
            PooledReuse.REUSE_AS_IS,
            pooledReuseDecision(
                hasLoadedOnce = true,
                hasCommittedUrl = true,
                targetUrl = "http://localhost:3000",
            ),
        )
        assertEquals(
            PooledReuse.REUSE_AS_IS,
            pooledReuseDecision(
                hasLoadedOnce = true,
                hasCommittedUrl = true,
                targetUrl = null,
            ),
        )
    }

    @Test
    fun pooledReuseDecisionRecreatesNeverLoadedEntryWithoutTargetUrl() {
        assertEquals(
            PooledReuse.RECREATE,
            pooledReuseDecision(
                hasLoadedOnce = false,
                hasCommittedUrl = false,
                targetUrl = null,
            ),
        )
        assertEquals(
            PooledReuse.RECREATE,
            pooledReuseDecision(
                hasLoadedOnce = false,
                hasCommittedUrl = false,
                targetUrl = "",
            ),
        )
    }

    @Test
    fun pooledReuseDecisionNeverReusesAsIsWithoutBothLoadAndCommittedUrl() {
        assertEquals(
            PooledReuse.REUSE_AND_LOAD,
            pooledReuseDecision(
                hasLoadedOnce = true,
                hasCommittedUrl = false,
                targetUrl = "http://localhost:3000/app",
            ),
        )
        assertEquals(
            PooledReuse.RECREATE,
            pooledReuseDecision(
                hasLoadedOnce = true,
                hasCommittedUrl = false,
                targetUrl = null,
            ),
        )
        assertEquals(
            PooledReuse.REUSE_AND_LOAD,
            pooledReuseDecision(
                hasLoadedOnce = false,
                hasCommittedUrl = true,
                targetUrl = "http://localhost:3000/app",
            ),
        )
        assertEquals(
            PooledReuse.RECREATE,
            pooledReuseDecision(
                hasLoadedOnce = false,
                hasCommittedUrl = true,
                targetUrl = "",
            ),
        )
    }
}

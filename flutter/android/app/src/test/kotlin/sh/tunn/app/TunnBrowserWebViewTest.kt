package sh.tunn.app

import org.junit.Assert.assertEquals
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
}

package sh.tunn.app

import android.net.Uri
import android.webkit.WebSettings
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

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
    fun configureWebSettingsDisablesFileAndContentAccess() {
        val settings = mock(WebSettings::class.java)
        TunnBrowserWebView.configureWebSettings(settings, pageZoom = 1.0)

        verify(settings).allowFileAccess = false
        verify(settings).allowContentAccess = false
        verify(settings).javaScriptEnabled = true
    }

    @Test
    fun dispatchLoadUrlEnforcesSchemePolicy() {
        val loaded = mutableListOf<String>()
        val external = mutableListOf<Uri>()

        fun parseFake(url: String): Uri {
            val uri = mock(Uri::class.java)
            val scheme = url.substringBefore(":", missingDelimiterValue = "")
            whenever(uri.scheme).thenReturn(scheme.ifEmpty { null })
            whenever(uri.toString()).thenReturn(url)
            return uri
        }

        assertEquals(
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW,
            TunnBrowserWebView.dispatchLoadUrl(
                url = "https://example.com/app",
                parseUri = ::parseFake,
                loadInWebView = loaded::add,
                openExternal = external::add,
            ),
        )
        assertEquals(listOf("https://example.com/app"), loaded)
        assertTrue(external.isEmpty())

        assertEquals(
            BrowserSchemeDecision.OPEN_EXTERNALLY,
            TunnBrowserWebView.dispatchLoadUrl(
                url = "mailto:dev@example.com",
                parseUri = ::parseFake,
                loadInWebView = loaded::add,
                openExternal = external::add,
            ),
        )
        assertEquals(1, loaded.size)
        assertEquals(1, external.size)

        assertEquals(
            BrowserSchemeDecision.BLOCK,
            TunnBrowserWebView.dispatchLoadUrl(
                url = "file:///etc/hosts",
                parseUri = ::parseFake,
                loadInWebView = loaded::add,
                openExternal = external::add,
            ),
        )
        assertEquals(1, loaded.size)
        assertEquals(1, external.size)
    }

    @Test
    fun dispatchOpenNewTabEnforcesSchemePolicyForLongPressLinks() {
        val openedTabs = mutableListOf<String>()
        val openedExternal = mutableListOf<Uri>()

        fun parseFake(url: String): Uri {
            val uri = mock(Uri::class.java)
            val scheme = url.substringBefore(":", missingDelimiterValue = "")
            whenever(uri.scheme).thenReturn(scheme.ifEmpty { null })
            whenever(uri.toString()).thenReturn(url)
            return uri
        }

        assertEquals(
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW,
            TunnBrowserWebView.dispatchOpenNewTab(
                url = "https://workstation-a.tunn:8080/dashboard",
                parseUri = ::parseFake,
                openNewTab = openedTabs::add,
                openExternal = openedExternal::add,
            ),
        )
        assertEquals(listOf("https://workstation-a.tunn:8080/dashboard"), openedTabs)
        assertTrue(openedExternal.isEmpty())

        for (extUrl in listOf("mailto:dev@example.com", "tel:+15551234567", "sms:+15551234567")) {
            assertEquals(
                BrowserSchemeDecision.OPEN_EXTERNALLY,
                TunnBrowserWebView.dispatchOpenNewTab(
                    url = extUrl,
                    parseUri = ::parseFake,
                    openNewTab = openedTabs::add,
                    openExternal = openedExternal::add,
                ),
            )
        }
        assertEquals(1, openedTabs.size)
        assertEquals(3, openedExternal.size)

        for (blockedUrl in listOf("file:///etc/passwd", "tunn://pair/abc", "intent://scan/#Intent;end")) {
            assertEquals(
                BrowserSchemeDecision.BLOCK,
                TunnBrowserWebView.dispatchOpenNewTab(
                    url = blockedUrl,
                    parseUri = ::parseFake,
                    openNewTab = openedTabs::add,
                    openExternal = openedExternal::add,
                ),
            )
        }
        assertEquals(1, openedTabs.size)
        assertEquals(3, openedExternal.size)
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

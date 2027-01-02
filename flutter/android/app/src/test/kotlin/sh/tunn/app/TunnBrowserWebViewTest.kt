package sh.tunn.app

import android.net.Uri
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.swiperefreshlayout.widget.SwipeRefreshLayout
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNotEquals
import org.junit.Assert.assertNull
import org.junit.Assert.assertSame
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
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
    fun configureSwipeRefreshLayoutEnablesAndWiresCallbacksByDefault() {
        val swipeRefresh = mock(SwipeRefreshLayout::class.java)
        var canScrollUp = true
        var refreshCalls = 0

        TunnBrowserWebView.configureSwipeRefreshLayout(
            swipeRefreshLayout = swipeRefresh,
            pullToRefreshEnabled = true,
            canChildScrollUp = { canScrollUp },
            onRefresh = { refreshCalls += 1 },
        )

        verify(swipeRefresh).isEnabled = true

        val scrollCaptor = ArgumentCaptor.forClass(
            SwipeRefreshLayout.OnChildScrollUpCallback::class.java,
        )
        verify(swipeRefresh).setOnChildScrollUpCallback(scrollCaptor.capture())
        assertTrue(scrollCaptor.value.canChildScrollUp(swipeRefresh, null))
        canScrollUp = false
        assertFalse(scrollCaptor.value.canChildScrollUp(swipeRefresh, null))

        val refreshCaptor = ArgumentCaptor.forClass(
            SwipeRefreshLayout.OnRefreshListener::class.java,
        )
        verify(swipeRefresh).setOnRefreshListener(refreshCaptor.capture())
        refreshCaptor.value.onRefresh()
        verify(swipeRefresh).isRefreshing = false
        assertEquals(1, refreshCalls)
    }

    @Test
    fun configureSwipeRefreshLayoutDisablesSwipeRefreshWhenDisabled() {
        val swipeRefresh = mock(SwipeRefreshLayout::class.java)
        var refreshCalls = 0

        TunnBrowserWebView.configureSwipeRefreshLayout(
            swipeRefreshLayout = swipeRefresh,
            pullToRefreshEnabled = false,
            canChildScrollUp = { false },
            onRefresh = { refreshCalls += 1 },
        )

        verify(swipeRefresh).isEnabled = false
        verify(swipeRefresh).isRefreshing = false
        verify(swipeRefresh).setOnChildScrollUpCallback(null)
        verify(swipeRefresh).setOnRefreshListener(null)
        assertEquals(0, refreshCalls)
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

    @Test
    fun parseInitialProxyParamsValidatesCreationParamsAndRejectsInvalidInputs() {
        assertEquals(
            BridgeBrowserProxyConfig(host = "", port = 0L),
            TunnBrowserWebView.parseInitialProxyParams(emptyMap()),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "", port = 0L),
            TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "", "proxyPort" to 0)),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to " 127.0.0.1 ", "proxyPort" to 1080)),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "::1", port = 65535L),
            TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "::1", "proxyPort" to 65535L)),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "[::1]", port = 8080L),
            TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "[::1]", "proxyPort" to 8080)),
        )

        // Invalid combinations must fail validation instead of silently clearing or crashing.
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1", "proxyPort" to 0)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1")))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "", "proxyPort" to 8080)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyPort" to 8080)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "bad host", "proxyPort" to 8080)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1", "proxyPort" to -1)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1", "proxyPort" to 65536)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1", "proxyPort" to 4294967296L)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "[::1", "proxyPort" to 8080)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to 1234, "proxyPort" to 8080)))
        assertNull(TunnBrowserWebView.parseInitialProxyParams(mapOf("proxyHost" to "127.0.0.1", "proxyPort" to "8080")))
    }

    @Test
    fun proxyControllerAppliesBracketedIpv6RuleAndFlushesPendingUrlOnlyAfterCompletion() {
        val loadedUrls = mutableListOf<String>()
        val appliedRules = mutableListOf<String>()
        var pendingApplyCallback: (() -> Unit)? = null

        val controller = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "::1", port = 65535L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { ruleUrl, onApplied ->
                appliedRules.add(ruleUrl)
                pendingApplyCallback = onApplied
            },
            clearProxyOverride = { error("clearProxyOverride should not be called") },
            logWarning = { _, _ -> },
        )

        controller.pendingLoadUrl = "http://workstation-a.tunn:8080"
        var completionError: Throwable? = RuntimeException("sentinel")
        controller.applyProxy { err -> completionError = err }

        assertEquals(listOf("http://[::1]:65535"), appliedRules)
        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())

        // Complete async setProxyOverride -> proxyReady flips true and queued URL loads.
        pendingApplyCallback!!.invoke()
        assertTrue(controller.isProxyReady)
        assertNull(completionError)
        assertEquals(listOf("http://workstation-a.tunn:8080"), loadedUrls)

        // Already-bracketed IPv6 must not double-bracket.
        controller.updateProxy(BridgeBrowserProxyConfig(host = "[::1]", port = 65535L)) { err ->
            completionError = err
        }
        assertEquals(listOf("http://[::1]:65535", "http://[::1]:65535"), appliedRules)
        pendingApplyCallback.invoke()
        assertTrue(controller.isProxyReady)
        assertNull(completionError)
    }

    @Test
    fun proxyControllerFailsClosedWhenProxyOverrideUnsupportedForNonEmptyProxy() {
        val loadedUrls = mutableListOf<String>()
        var setCalls = 0
        var clearCalls = 0

        val controller = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { false },
            setProxyOverride = { _, _ -> setCalls += 1 },
            clearProxyOverride = { _ -> clearCalls += 1 },
            logWarning = { _, _ -> },
        )

        controller.pendingLoadUrl = "https://internal.tunn/secret"
        var callbackError: Throwable? = null
        controller.applyProxy { err -> callbackError = err }

        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())
        assertEquals(0, setCalls)
        assertEquals(0, clearCalls)
        assertTrue(callbackError is IllegalStateException)

        // Subsequent load requests stay queued and are never loaded unproxied.
        controller.requestLoadOrQueue("https://internal.tunn/next")
        assertTrue(loadedUrls.isEmpty())
    }

    @Test
    fun proxyControllerAllowsClearSentinelWhenProxyOverrideUnsupported() {
        val loadedUrls = mutableListOf<String>()
        var clearCalls = 0

        val controller = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "", port = 0L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { false },
            setProxyOverride = { _, _ -> error("setProxyOverride should not be called") },
            clearProxyOverride = { _ -> clearCalls += 1 },
            logWarning = { _, _ -> },
        )

        controller.pendingLoadUrl = "https://workstation-a.tunn/vpn"
        var completionCalled = false
        var completionError: Throwable? = RuntimeException("sentinel")
        controller.applyProxy { err ->
            completionCalled = true
            completionError = err
        }

        assertTrue(completionCalled)
        assertNull(completionError)
        assertTrue(controller.isProxyReady)
        assertEquals(0, clearCalls)
        assertEquals(listOf("https://workstation-a.tunn/vpn"), loadedUrls)
    }

    @Test
    fun proxyControllerFailsClosedOnInvalidInitialParamsAndRenderRecovery() {
        val loadedUrls = mutableListOf<String>()
        var setCalls = 0
        var clearCalls = 0
        val warnings = mutableListOf<String>()

        val controller = TunnBrowserProxyController(
            initialProxy = TunnBrowserWebView.parseInitialProxyParams(
                mapOf("proxyHost" to "127.0.0.1", "proxyPort" to 0),
            ),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, _ -> setCalls += 1 },
            clearProxyOverride = { _ -> clearCalls += 1 },
            logWarning = { msg, _ -> warnings.add(msg) },
        )

        controller.pendingLoadUrl = "https://internal.tunn/init"
        // Must not throw during init (onComplete = null) and must not load unproxied.
        controller.applyProxy()

        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())
        assertEquals(0, setCalls)
        assertEquals(0, clearCalls)
        assertEquals(1, warnings.size)

        // Render process recovery must stay fail-closed rather than treating invalid params as clear.
        controller.reapplyForRecovery("https://internal.tunn/recovered")
        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())
        assertEquals(0, setCalls)
        assertEquals(0, clearCalls)
    }

    @Test
    fun proxyControllerCatchesSetAndClearExceptionsWithoutCrashingOrLoadingUnproxied() {
        val loadedUrls = mutableListOf<String>()
        val setBoom = IllegalArgumentException("Invalid proxy rule")
        val clearBoom = RuntimeException("Clear failed")
        var shouldThrowSet = true

        val controller = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "::1", port = 8080L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied ->
                if (shouldThrowSet) throw setBoom
                onApplied()
            },
            clearProxyOverride = { _ -> throw clearBoom },
            logWarning = { _, _ -> },
        )

        controller.pendingLoadUrl = "https://internal.tunn/private"
        var capturedError: Throwable? = null
        controller.applyProxy { err -> capturedError = err }

        assertSame(setBoom, capturedError)
        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())

        // clearProxyOverride exception is also caught without crashing or loading unproxied.
        capturedError = null
        controller.updateProxy(BridgeBrowserProxyConfig(host = "", port = 0L)) { err ->
            capturedError = err
        }
        assertSame(clearBoom, capturedError)
        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())

        // Once a valid update succeeds later, pending URL flushes normally.
        shouldThrowSet = false
        capturedError = RuntimeException("sentinel")
        controller.updateProxy(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L)) { err ->
            capturedError = err
        }
        assertNull(capturedError)
        assertTrue(controller.isProxyReady)
        assertEquals(listOf("https://internal.tunn/private"), loadedUrls)
    }

    @Test
    fun proxyControllerIgnoresStaleAsyncCompletionAfterSubsequentFailure() {
        val loadedUrls = mutableListOf<String>()
        var staleCallback: (() -> Unit)? = null
        var failNext = false

        val controller = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied ->
                if (failNext) {
                    throw IllegalStateException("Proxy update failed")
                }
                staleCallback = onApplied
            },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )

        controller.pendingLoadUrl = "https://internal.tunn/page"
        var firstCallbackDone = false
        controller.applyProxy { firstCallbackDone = true }
        assertFalse(controller.isProxyReady)

        // Newer update fails synchronously -> controller must stay fail-closed even when stale callback fires.
        failNext = true
        var secondError: Throwable? = null
        controller.updateProxy(BridgeBrowserProxyConfig(host = "::1", port = 8080L)) { err ->
            secondError = err
        }
        assertTrue(secondError is IllegalStateException)
        assertFalse(controller.isProxyReady)

        staleCallback!!.invoke()
        assertTrue(firstCallbackDone)
        assertFalse(controller.isProxyReady)
        assertTrue(loadedUrls.isEmpty())
    }

    @Test
    fun handleRequestLoadUrlResetsRenderReloadBudgetOnlyForAllowedInWebViewSchemes() {
        fun parseFake(url: String): Uri? {
            if (url == "invalid://unparseable") return null
            val uri = mock(Uri::class.java)
            val scheme = url.substringBefore(":", missingDelimiterValue = "")
            whenever(uri.scheme).thenReturn(scheme.ifEmpty { null })
            whenever(uri.toString()).thenReturn(url)
            return uri
        }

        // Simulate an exhausted crash-loop reload budget (2 crashes within 30s).
        var consecutiveReloads = 0
        var lastReloadElapsedMs = 0L
        var lastRecordedUrl: String? = "https://example.com/crashy"
        val queuedUrls = mutableListOf<String>()
        val openedExternal = mutableListOf<String>()

        val firstCrash = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 1_000L,
            lastReloadElapsedMs = lastReloadElapsedMs,
            consecutiveReloads = consecutiveReloads,
        )
        assertTrue(firstCrash.shouldReload)
        consecutiveReloads = firstCrash.nextConsecutiveReloads
        lastReloadElapsedMs = firstCrash.nextLastReloadElapsedMs

        val secondCrash = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L,
            lastReloadElapsedMs = lastReloadElapsedMs,
            consecutiveReloads = consecutiveReloads,
        )
        assertTrue(secondCrash.shouldReload)
        consecutiveReloads = secondCrash.nextConsecutiveReloads
        lastReloadElapsedMs = secondCrash.nextLastReloadElapsedMs

        val suppressedCrash = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 6_000L,
            lastReloadElapsedMs = lastReloadElapsedMs,
            consecutiveReloads = consecutiveReloads,
        )
        assertFalse(suppressedCrash.shouldReload)

        // External, blocked, and unparseable URLs must NOT reset the reload budget,
        // overwrite lastRecordedUrl, or queue into requestLoadOrQueue; external URLs
        // hand off immediately via openExternal and blocked URLs are silent no-ops.
        val nonResetCases = listOf(
            "mailto:dev@example.com" to BrowserSchemeDecision.OPEN_EXTERNALLY,
            "tel:+15551234567" to BrowserSchemeDecision.OPEN_EXTERNALLY,
            "sms:+15551234567" to BrowserSchemeDecision.OPEN_EXTERNALLY,
            "file:///etc/hosts" to BrowserSchemeDecision.BLOCK,
            "intent://scan/#Intent;end" to BrowserSchemeDecision.BLOCK,
            "custom://action" to BrowserSchemeDecision.BLOCK,
            "invalid://unparseable" to BrowserSchemeDecision.BLOCK,
        )
        for ((url, expectedDecision) in nonResetCases) {
            val decision = TunnBrowserWebView.handleRequestLoadUrl(
                url = url,
                parseUri = ::parseFake,
                onAllowInWebView = { allowedUrl ->
                    consecutiveReloads = 0
                    lastReloadElapsedMs = 0L
                    lastRecordedUrl = allowedUrl
                },
                requestLoadOrQueue = queuedUrls::add,
                openExternal = { uri -> openedExternal.add(uri.toString()) },
            )
            assertEquals("Unexpected decision for $url", expectedDecision, decision)
            assertEquals("Budget count must stay exhausted for $url", 2, consecutiveReloads)
            assertEquals("Budget timestamp must stay untouched for $url", 5_000L, lastReloadElapsedMs)
            assertEquals("https://example.com/crashy", lastRecordedUrl)
        }
        assertTrue("External/blocked URLs must never enter requestLoadOrQueue", queuedUrls.isEmpty())
        assertEquals(
            listOf("mailto:dev@example.com", "tel:+15551234567", "sms:+15551234567"),
            openedExternal,
        )
        assertFalse(
            TunnBrowserPolicies.evaluateRenderProcessReload(
                nowElapsedMs = 6_500L,
                lastReloadElapsedMs = lastReloadElapsedMs,
                consecutiveReloads = consecutiveReloads,
            ).shouldReload,
        )

        // Explicit navigation to an allowed in-WebView URL resets the reload budget immediately.
        val allowDecision = TunnBrowserWebView.handleRequestLoadUrl(
            url = "https://workstation-a.tunn:8080/fresh",
            parseUri = ::parseFake,
            onAllowInWebView = { allowedUrl ->
                consecutiveReloads = 0
                lastReloadElapsedMs = 0L
                lastRecordedUrl = allowedUrl
            },
            requestLoadOrQueue = queuedUrls::add,
            openExternal = { uri -> openedExternal.add(uri.toString()) },
        )
        assertEquals(BrowserSchemeDecision.ALLOW_IN_WEBVIEW, allowDecision)
        assertEquals(0, consecutiveReloads)
        assertEquals(0L, lastReloadElapsedMs)
        assertEquals("https://workstation-a.tunn:8080/fresh", lastRecordedUrl)
        assertEquals(listOf("https://workstation-a.tunn:8080/fresh"), queuedUrls)
        assertEquals(3, openedExternal.size)

        // Recovery reload is allowed again immediately after navigating to the new page.
        val recoveredCrash = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 7_000L,
            lastReloadElapsedMs = lastReloadElapsedMs,
            consecutiveReloads = consecutiveReloads,
        )
        assertTrue(recoveredCrash.shouldReload)
        assertEquals(1, recoveredCrash.nextConsecutiveReloads)
        assertEquals(7_000L, recoveredCrash.nextLastReloadElapsedMs)
    }

    @Test
    fun handleRequestLoadUrlPreservesQueuedPendingLoadUrlWhileProxyNotReady() {
        fun parseFake(url: String): Uri {
            val uri = mock(Uri::class.java)
            val scheme = url.substringBefore(":", missingDelimiterValue = "")
            whenever(uri.scheme).thenReturn(scheme.ifEmpty { null })
            whenever(uri.toString()).thenReturn(url)
            return uri
        }

        val loadedUrls = mutableListOf<String>()
        val openedExternal = mutableListOf<String>()
        var completeProxyApply: (() -> Unit)? = null

        val proxyController = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied -> completeProxyApply = onApplied },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )
        proxyController.pendingLoadUrl = "https://workstation-a.tunn:8080/app"
        proxyController.applyProxy()
        assertFalse(proxyController.isProxyReady)

        // External and blocked loadUrl calls must NOT clobber the queued https:// load.
        var lastRecordedUrl = "https://workstation-a.tunn:8080/app"
        assertEquals(
            BrowserSchemeDecision.OPEN_EXTERNALLY,
            TunnBrowserWebView.handleRequestLoadUrl(
                url = "mailto:dev@example.com",
                parseUri = ::parseFake,
                onAllowInWebView = { lastRecordedUrl = it },
                requestLoadOrQueue = proxyController::requestLoadOrQueue,
                openExternal = { uri -> openedExternal.add(uri.toString()) },
            ),
        )
        assertEquals(
            BrowserSchemeDecision.BLOCK,
            TunnBrowserWebView.handleRequestLoadUrl(
                url = "file:///etc/hosts",
                parseUri = ::parseFake,
                onAllowInWebView = { lastRecordedUrl = it },
                requestLoadOrQueue = proxyController::requestLoadOrQueue,
                openExternal = { uri -> openedExternal.add(uri.toString()) },
            ),
        )

        assertEquals(listOf("mailto:dev@example.com"), openedExternal)
        assertEquals("https://workstation-a.tunn:8080/app", lastRecordedUrl)
        assertEquals("https://workstation-a.tunn:8080/app", proxyController.pendingLoadUrl)
        assertTrue(loadedUrls.isEmpty())

        // Once proxy finishes applying, the original queued https:// URL flushes intact.
        completeProxyApply!!.invoke()
        assertTrue(proxyController.isProxyReady)
        assertEquals(listOf("https://workstation-a.tunn:8080/app"), loadedUrls)
    }

    @Test
    fun handleInitialUrlAndAllowedInWebViewInitialUrlEnforceSchemePolicy() {
        fun parseFake(url: String): Uri {
            val uri = mock(Uri::class.java)
            val scheme = url.substringBefore(":", missingDelimiterValue = "")
            whenever(uri.scheme).thenReturn(scheme.ifEmpty { null })
            whenever(uri.toString()).thenReturn(url)
            return uri
        }

        val allowed = mutableListOf<String>()
        val external = mutableListOf<String>()

        assertNull(TunnBrowserWebView.allowedInWebViewInitialUrl(null, ::parseFake))
        assertNull(TunnBrowserWebView.allowedInWebViewInitialUrl("", ::parseFake))
        assertNull(
            TunnBrowserWebView.handleInitialUrl(
                url = null,
                parseUri = ::parseFake,
                onAllowInWebView = allowed::add,
                openExternal = { external.add(it.toString()) },
            ),
        )

        assertEquals(
            "https://workstation-a.tunn:8080/home",
            TunnBrowserWebView.allowedInWebViewInitialUrl("https://workstation-a.tunn:8080/home", ::parseFake),
        )
        assertEquals(
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW,
            TunnBrowserWebView.handleInitialUrl(
                url = "https://workstation-a.tunn:8080/home",
                parseUri = ::parseFake,
                onAllowInWebView = allowed::add,
                openExternal = { external.add(it.toString()) },
            ),
        )
        assertEquals(listOf("https://workstation-a.tunn:8080/home"), allowed)
        assertTrue(external.isEmpty())

        assertNull(TunnBrowserWebView.allowedInWebViewInitialUrl("mailto:dev@example.com", ::parseFake))
        assertEquals(
            BrowserSchemeDecision.OPEN_EXTERNALLY,
            TunnBrowserWebView.handleInitialUrl(
                url = "mailto:dev@example.com",
                parseUri = ::parseFake,
                onAllowInWebView = allowed::add,
                openExternal = { external.add(it.toString()) },
            ),
        )
        assertEquals(1, allowed.size)
        assertEquals(listOf("mailto:dev@example.com"), external)

        for (blocked in listOf("file:///etc/hosts", "ftp://example.com/a", "http://", "no-scheme")) {
            assertNull("Expected $blocked excluded from pooled initialUrl", TunnBrowserWebView.allowedInWebViewInitialUrl(blocked, ::parseFake))
            assertEquals(
                BrowserSchemeDecision.BLOCK,
                TunnBrowserWebView.handleInitialUrl(
                    url = blocked,
                    parseUri = ::parseFake,
                    onAllowInWebView = allowed::add,
                    openExternal = { external.add(it.toString()) },
                ),
            )
        }
        assertEquals(1, allowed.size)
        assertEquals(1, external.size)
    }

    @Test
    fun handleReusedInitialUrlQueuesSameDocumentFragmentChangeAndPreservesOrdinaryTabs() {
        val paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
        val paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"

        // 1. Valid proxy: same-document `#` fragment change queues pendingLoadUrl and flushes on applyProxy().
        val loadedUrls = mutableListOf<String>()
        val validController = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = loadedUrls::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied -> onApplied() },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )
        var lastRequestedUrl: String? = paneAUrl
        val routed = TunnBrowserWebView.handleReusedInitialUrl(
            currentUrl = paneAUrl,
            allowedInitialUrl = paneBUrl,
            onSameDocumentFragmentChange = { target ->
                validController.pendingLoadUrl = target
                lastRequestedUrl = target
            },
        )
        assertTrue(routed)
        assertEquals(paneBUrl, lastRequestedUrl)
        assertEquals(paneBUrl, validController.pendingLoadUrl)
        validController.applyProxy()
        assertTrue(validController.isProxyReady)
        assertEquals(listOf(paneBUrl), loadedUrls)

        // 2. Invalid proxy: same-document `#` fragment change stays fail-closed until updateProxy succeeds.
        val failClosedLoaded = mutableListOf<String>()
        val failClosedController = TunnBrowserProxyController(
            initialProxy = TunnBrowserWebView.parseInitialProxyParams(
                mapOf("proxyHost" to "127.0.0.1", "proxyPort" to 0),
            ),
            isDisposed = { false },
            onIssueLoad = failClosedLoaded::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied -> onApplied() },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )
        var failClosedLastUrl: String? = paneAUrl
        assertTrue(
            TunnBrowserWebView.handleReusedInitialUrl(
                currentUrl = paneAUrl,
                allowedInitialUrl = paneBUrl,
                onSameDocumentFragmentChange = { target ->
                    failClosedController.pendingLoadUrl = target
                    failClosedLastUrl = target
                },
            ),
        )
        assertEquals(paneBUrl, failClosedLastUrl)
        failClosedController.applyProxy()
        assertFalse(failClosedController.isProxyReady)
        assertEquals(paneBUrl, failClosedController.pendingLoadUrl)
        assertTrue(failClosedLoaded.isEmpty())

        // 3. Ordinary Browser tabs (differing path/query/origin, identical URL, or missing fragment) stay untouched.
        val untouchedLoaded = mutableListOf<String>()
        val untouchedController = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = untouchedLoaded::add,
            isProxyOverrideSupported = { true },
            setProxyOverride = { _, onApplied -> onApplied() },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )
        val liveBrowserUrl = "http://workstation-a.tunn:3000/dashboard?tab=1#top"
        var browserLastUrl: String? = liveBrowserUrl
        for (
            nonFragmentTarget in listOf(
                liveBrowserUrl,
                "http://workstation-a.tunn:3000/settings?tab=1#top",
                "http://workstation-a.tunn:3000/dashboard?tab=2#other",
                "http://workstation-b.tunn:3000/dashboard?tab=1#other",
                "http://workstation-a.tunn:3000/dashboard?tab=1",
                "http://workstation-a.tunn:3000/dashboard?tab=1#",
                null,
            )
        ) {
            assertFalse(
                "Expected no reload for target=$nonFragmentTarget",
                TunnBrowserWebView.handleReusedInitialUrl(
                    currentUrl = liveBrowserUrl,
                    allowedInitialUrl = nonFragmentTarget,
                    onSameDocumentFragmentChange = { target ->
                        untouchedController.pendingLoadUrl = target
                        browserLastUrl = target
                    },
                ),
            )
        }
        untouchedController.applyProxy()
        assertEquals(liveBrowserUrl, browserLastUrl)
        assertNull(untouchedController.pendingLoadUrl)
        assertTrue(untouchedLoaded.isEmpty())
    }

    @Test
    fun reusedInitCoordinatorSuppressesStaleNavPushDuringAsyncProxyOverrideAndRevealsAfterCommit() {
        val paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
        val paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
        val canvasArgb = TunnBrowserPolicies.parseBackgroundColorArgb(0xFF1E1E2EL)!!

        val events = mutableListOf<String>()
        val loadedUrls = mutableListOf<String>()
        var pendingProxyCallback: (() -> Unit)? = null

        lateinit var coordinator: TunnBrowserReusedInitCoordinator
        val proxyController = TunnBrowserProxyController(
            initialProxy = BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            isDisposed = { false },
            onIssueLoad = { url ->
                loadedUrls.add(url)
                events.add("issueLoad:$url")
                coordinator.onLoadIssued(url)
            },
            isProxyOverrideSupported = { true },
            // Non-immediate async setProxyOverride callback mimicking Chromium mainExecutor.
            setProxyOverride = { _, onApplied -> pendingProxyCallback = onApplied },
            clearProxyOverride = { onApplied -> onApplied() },
            logWarning = { _, _ -> },
        )

        coordinator = TunnBrowserReusedInitCoordinator(
            onShowCover = { color -> events.add("showCover:$color") },
            onDismissCover = { events.add("dismissCover") },
            onScheduleReveal = { events.add("scheduleReveal") },
            onScheduleImmediateNavPush = { events.add("immediateNavPush") },
            onPushNavigationState = { events.add("pushNavState") },
        )

        val routed = coordinator.onReusedInit(
            currentUrl = paneAUrl,
            allowedInitialUrl = paneBUrl,
            hasValidProxy = true,
            backgroundColorArgb = canvasArgb,
            onQueueFragmentLoad = { target -> proxyController.pendingLoadUrl = target },
        )
        assertTrue(routed)
        assertTrue(coordinator.isCoverVisible)
        assertEquals(paneBUrl, coordinator.pendingFragmentTargetUrl)

        proxyController.applyProxy { error ->
            if (error != null) coordinator.onApplyProxyFailed()
        }
        coordinator.scheduleInitialNavigationPushIfIdle()

        // While async setProxyOverride is still pending: cover is visible,
        // loadUrl(paneB) has not run yet, and stale urlA was NOT pushed!
        assertFalse(proxyController.isProxyReady)
        assertTrue(loadedUrls.isEmpty())
        assertEquals(listOf("showCover:$canvasArgb"), events)

        // Even if a stray visited-history callback fires before load issues, ignore it.
        coordinator.onVisitedHistoryUpdated(paneAUrl)
        assertEquals(listOf("showCover:$canvasArgb"), events)

        // Complete async setProxyOverride -> issueLoad(paneB) fires and schedules reveal.
        pendingProxyCallback!!.invoke()
        assertTrue(proxyController.isProxyReady)
        assertEquals(listOf(paneBUrl), loadedUrls)
        assertNull(coordinator.pendingFragmentTargetUrl)
        assertEquals(
            listOf(
                "showCover:$canvasArgb",
                "issueLoad:$paneBUrl",
                "scheduleReveal",
            ),
            events,
        )

        // Chromium commits the hash change -> pushes navigation state once.
        coordinator.onVisitedHistoryUpdated(paneBUrl)
        assertEquals(
            listOf(
                "showCover:$canvasArgb",
                "issueLoad:$paneBUrl",
                "scheduleReveal",
                "pushNavState",
            ),
            events,
        )

        // Visual reveal completes -> dismisses cover without duplicate nav push.
        coordinator.onRevealComplete()
        assertFalse(coordinator.isCoverVisible)
        assertEquals(
            listOf(
                "showCover:$canvasArgb",
                "issueLoad:$paneBUrl",
                "scheduleReveal",
                "pushNavState",
                "dismissCover",
            ),
            events,
        )
    }

    @Test
    fun reusedInitCoordinatorHandlesOrdinaryTabsProxyFailuresAndHandoffCleanly() {
        val paneAUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"
        val paneBUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark"
        val canvasArgb = 0xFF11111B.toInt()

        // 1. Ordinary reused Browser tab (non-fragment change): zero cover, immediate nav push.
        val browserEvents = mutableListOf<String>()
        val browserCoordinator = TunnBrowserReusedInitCoordinator(
            onShowCover = { browserEvents.add("showCover") },
            onDismissCover = { browserEvents.add("dismissCover") },
            onScheduleReveal = { browserEvents.add("scheduleReveal") },
            onScheduleImmediateNavPush = { browserEvents.add("immediateNavPush") },
            onPushNavigationState = { browserEvents.add("pushNavState") },
        )
        assertFalse(
            browserCoordinator.onReusedInit(
                currentUrl = "http://workstation-a.tunn:3000/dashboard",
                allowedInitialUrl = "http://workstation-a.tunn:3000/settings",
                hasValidProxy = true,
                backgroundColorArgb = null,
                onQueueFragmentLoad = { error("Ordinary tab must not queue reload") },
            ),
        )
        browserCoordinator.scheduleInitialNavigationPushIfIdle()
        assertFalse(browserCoordinator.isCoverVisible)
        assertEquals(listOf("immediateNavPush"), browserEvents)

        // 2. Proxy apply failure dismisses active cover immediately and does not emit stale nav.
        val failedEvents = mutableListOf<String>()
        val failedCoordinator = TunnBrowserReusedInitCoordinator(
            onShowCover = { failedEvents.add("showCover") },
            onDismissCover = { failedEvents.add("dismissCover") },
            onScheduleReveal = { failedEvents.add("scheduleReveal") },
            onScheduleImmediateNavPush = { failedEvents.add("immediateNavPush") },
            onPushNavigationState = { failedEvents.add("pushNavState") },
        )
        assertTrue(
            failedCoordinator.onReusedInit(
                currentUrl = paneAUrl,
                allowedInitialUrl = paneBUrl,
                hasValidProxy = true,
                backgroundColorArgb = canvasArgb,
                onQueueFragmentLoad = {},
            ),
        )
        failedCoordinator.onApplyProxyFailed()
        failedCoordinator.scheduleInitialNavigationPushIfIdle()
        assertFalse(failedCoordinator.isCoverVisible)
        assertEquals(listOf("showCover", "dismissCover"), failedEvents)

        // 3. Handoff/dispose (reset) while cover is active dismisses cover cleanly.
        val handoffEvents = mutableListOf<String>()
        val handoffCoordinator = TunnBrowserReusedInitCoordinator(
            onShowCover = { handoffEvents.add("showCover") },
            onDismissCover = { handoffEvents.add("dismissCover") },
            onScheduleReveal = { handoffEvents.add("scheduleReveal") },
            onScheduleImmediateNavPush = { handoffEvents.add("immediateNavPush") },
            onPushNavigationState = { handoffEvents.add("pushNavState") },
        )
        assertTrue(
            handoffCoordinator.onReusedInit(
                currentUrl = paneAUrl,
                allowedInitialUrl = paneBUrl,
                hasValidProxy = true,
                backgroundColorArgb = canvasArgb,
                onQueueFragmentLoad = {},
            ),
        )
        handoffCoordinator.reset()
        assertFalse(handoffCoordinator.isCoverVisible)
        assertEquals(listOf("showCover", "dismissCover"), handoffEvents)

        // 4. Reveal fallback pushes navigation state when doUpdateVisitedHistory did not fire.
        val fallbackEvents = mutableListOf<String>()
        val fallbackCoordinator = TunnBrowserReusedInitCoordinator(
            onShowCover = { fallbackEvents.add("showCover") },
            onDismissCover = { fallbackEvents.add("dismissCover") },
            onScheduleReveal = { fallbackEvents.add("scheduleReveal") },
            onScheduleImmediateNavPush = { fallbackEvents.add("immediateNavPush") },
            onPushNavigationState = { fallbackEvents.add("pushNavState") },
        )
        assertTrue(
            fallbackCoordinator.onReusedInit(
                currentUrl = paneAUrl,
                allowedInitialUrl = paneBUrl,
                hasValidProxy = true,
                backgroundColorArgb = canvasArgb,
                onQueueFragmentLoad = {},
            ),
        )
        fallbackCoordinator.onLoadIssued(paneBUrl)
        fallbackCoordinator.onRevealComplete()
        assertFalse(fallbackCoordinator.isCoverVisible)
        assertEquals(listOf("showCover", "scheduleReveal", "dismissCover", "pushNavState"), fallbackEvents)
    }

    @Test
    fun executeInWebViewLoadSkipsSameUrlReloadAndUsesInDocumentHashReplacementForFragmentUpdates() {
        val paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark&tabs=1"
        val paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=1"
        val paneBTabs2 = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=2"
        val otherPath = "http://workstation-a.tunn:7318/other?embed=1#/pane/pane-b"

        val events = mutableListOf<String>()

        // 1. Same committed URL -> Noop (never calls webView.loadUrl).
        val noopAction = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = paneA,
            committedUrl = paneA,
            pendingFragmentTargetUrl = null,
            hasInFlightNavigation = false,
            hasLoadError = false,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.Noop, noopAction)

        // 2. Fragment-only pane switch -> ReplaceFragment (in-document replaceState + hashchange).
        val replacePane = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = paneB,
            committedUrl = paneA,
            pendingFragmentTargetUrl = null,
            hasInFlightNavigation = false,
            hasLoadError = false,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.ReplaceFragment("#/pane/pane-b?theme=dark&tabs=1"), replacePane)

        // 3. Duplicate loadUrl while paneB fragment replacement is pending -> Noop.
        val duplicatePending = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = paneB,
            committedUrl = paneA,
            pendingFragmentTargetUrl = paneB,
            hasInFlightNavigation = false,
            hasLoadError = false,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.Noop, duplicatePending)

        // 4. Fragment-only `&tabs=2` update -> ReplaceFragment.
        val replaceTabs = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = paneBTabs2,
            committedUrl = paneB,
            pendingFragmentTargetUrl = null,
            hasInFlightNavigation = false,
            hasLoadError = false,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.ReplaceFragment("#/pane/pane-b?theme=dark&tabs=2"), replaceTabs)

        // 5. Retry after load error on same URL -> LoadRequest (full reload allowed).
        val retryAfterError = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = paneB,
            committedUrl = paneB,
            pendingFragmentTargetUrl = null,
            hasInFlightNavigation = false,
            hasLoadError = true,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.LoadRequest, retryAfterError)

        // 6. Different path -> LoadRequest.
        val differentPath = TunnBrowserWebView.executeInWebViewLoad(
            targetUrl = otherPath,
            committedUrl = paneB,
            pendingFragmentTargetUrl = null,
            hasInFlightNavigation = false,
            hasLoadError = false,
            onNoop = { events.add("noop") },
            onReplaceFragment = { hash -> events.add("replace:$hash") },
            onLoadRequest = { url -> events.add("load:$url") },
        )
        assertEquals(BrowserLoadUrlAction.LoadRequest, differentPath)

        assertEquals(
            listOf(
                "noop",
                "replace:#/pane/pane-b?theme=dark&tabs=1",
                "noop",
                "replace:#/pane/pane-b?theme=dark&tabs=2",
                "load:$paneB",
                "load:$otherPath",
            ),
            events,
        )

        // Verify generated JS uses safe JSON-quoted arguments, history.replaceState,
        // and HashChangeEvent("hashchange") without window.location.replace.
        val script = TunnBrowserWebView.buildReplaceFragmentScript(
            targetUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a\"quote'test",
            hash = "#/pane/a\"quote'test",
        )
        assertTrue(script.contains("window.history.replaceState(window.history.state, \"\", nextUrl);"))
        assertTrue(script.contains("HashChangeEvent"))
        assertTrue(script.contains("window.dispatchEvent(event);"))
        assertTrue(script.contains("\"hashchange\""))
        assertTrue(script.contains("window.location.origin !== target.origin"))
        assertTrue(script.contains("\\\"quote'test"))
        assertFalse(script.contains("window.location.replace"))
        assertFalse(script.contains("window.location.hash ="))
    }

    @Test
    fun replaceFragmentInWebViewDefersCoordinatorOnLoadIssuedUntilJsCompletesOrFallsBack() {
        val paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark&tabs=1"
        val paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/pane-b?theme=dark&tabs=1"
        val paneBHash = "#/pane/pane-b?theme=dark&tabs=1"
        val canvasArgb = 0xFF11111B.toInt()

        // 1. isCoverVisible == false (no backgroundColor): onLoadIssued must NOT run
        // synchronously before evaluateJavascript finishes (which would push stale Pane A).
        run {
            var liveUrl: String? = paneA
            var pendingTarget: String? = paneB
            val pushedUrls = mutableListOf<String?>()
            val fallbackLoads = mutableListOf<String>()
            var jsCallback: ((String?) -> Unit)? = null

            val coordinator = TunnBrowserReusedInitCoordinator(
                onShowCover = { error("no cover expected") },
                onDismissCover = {},
                onScheduleReveal = { error("no reveal expected") },
                onScheduleImmediateNavPush = { error("immediate push must stay suppressed") },
                onPushNavigationState = { pushedUrls.add(liveUrl) },
            )
            assertTrue(
                coordinator.onReusedInit(
                    currentUrl = paneA,
                    allowedInitialUrl = paneB,
                    hasValidProxy = true,
                    backgroundColorArgb = null,
                    onQueueFragmentLoad = {},
                ),
            )
            assertFalse(coordinator.isCoverVisible)

            TunnBrowserWebView.replaceFragmentInWebView(
                targetUrl = paneB,
                hash = paneBHash,
                isCurrentGeneration = { true },
                clearPendingIfMatching = { if (pendingTarget == it) pendingTarget = null },
                evaluateJavascript = { _, cb -> jsCallback = cb },
                liveUrlProvider = { liveUrl },
                loadUrlFallback = { fallbackLoads.add(it) },
                reusedInitCoordinator = coordinator,
                pushNavigationState = { pushedUrls.add(liveUrl) },
            )

            // Before JS callback fires: still awaiting, stale Pane A was NOT pushed!
            assertEquals(paneB, coordinator.pendingFragmentTargetUrl)
            assertTrue(coordinator.awaitingFragmentNavPush)
            assertTrue(pushedUrls.isEmpty())
            assertTrue(fallbackLoads.isEmpty())

            // Chromium runs history.replaceState + hashchange, updating liveUrl to Pane B, then invokes callback.
            liveUrl = paneB
            jsCallback!!.invoke("true")

            assertNull(pendingTarget)
            assertNull(coordinator.pendingFragmentTargetUrl)
            assertFalse(coordinator.awaitingFragmentNavPush)
            assertEquals(listOf<String?>(paneB), pushedUrls)
            assertTrue(fallbackLoads.isEmpty())
        }

        // 2. isCoverVisible == true and JS returns "false": fallback loadUrl runs BEFORE onScheduleReveal.
        run {
            var pendingTarget: String? = paneB
            val events = mutableListOf<String>()
            var jsCallback: ((String?) -> Unit)? = null

            val coordinator = TunnBrowserReusedInitCoordinator(
                onShowCover = { events.add("showCover") },
                onDismissCover = { events.add("dismissCover") },
                onScheduleReveal = { events.add("scheduleReveal") },
                onScheduleImmediateNavPush = {},
                onPushNavigationState = { events.add("pushNavState") },
            )
            assertTrue(
                coordinator.onReusedInit(
                    currentUrl = paneA,
                    allowedInitialUrl = paneB,
                    hasValidProxy = true,
                    backgroundColorArgb = canvasArgb,
                    onQueueFragmentLoad = {},
                ),
            )
            assertTrue(coordinator.isCoverVisible)

            TunnBrowserWebView.replaceFragmentInWebView(
                targetUrl = paneB,
                hash = paneBHash,
                isCurrentGeneration = { true },
                clearPendingIfMatching = { if (pendingTarget == it) pendingTarget = null },
                evaluateJavascript = { _, cb -> jsCallback = cb },
                liveUrlProvider = { paneA },
                loadUrlFallback = { events.add("fallbackLoad:$it") },
                reusedInitCoordinator = coordinator,
                pushNavigationState = { events.add("pushNavState") },
            )

            // Before JS completes: reveal has NOT been scheduled prematurely.
            assertEquals(listOf("showCover"), events)
            assertEquals(paneB, coordinator.pendingFragmentTargetUrl)

            jsCallback!!.invoke("false")
            assertNull(pendingTarget)
            assertNull(coordinator.pendingFragmentTargetUrl)
            assertEquals(
                listOf("showCover", "fallbackLoad:$paneB", "scheduleReveal"),
                events,
            )
        }

        // 3. isCoverVisible == true and evaluateJavascript throws synchronously:
        // fallback loadUrl runs BEFORE onScheduleReveal.
        run {
            var pendingTarget: String? = paneB
            val events = mutableListOf<String>()

            val coordinator = TunnBrowserReusedInitCoordinator(
                onShowCover = { events.add("showCover") },
                onDismissCover = { events.add("dismissCover") },
                onScheduleReveal = { events.add("scheduleReveal") },
                onScheduleImmediateNavPush = {},
                onPushNavigationState = { events.add("pushNavState") },
            )
            assertTrue(
                coordinator.onReusedInit(
                    currentUrl = paneA,
                    allowedInitialUrl = paneB,
                    hasValidProxy = true,
                    backgroundColorArgb = canvasArgb,
                    onQueueFragmentLoad = {},
                ),
            )

            TunnBrowserWebView.replaceFragmentInWebView(
                targetUrl = paneB,
                hash = paneBHash,
                isCurrentGeneration = { true },
                clearPendingIfMatching = { if (pendingTarget == it) pendingTarget = null },
                evaluateJavascript = { _, _ -> throw IllegalStateException("WebView destroyed") },
                liveUrlProvider = { paneA },
                loadUrlFallback = { events.add("fallbackLoad:$it") },
                reusedInitCoordinator = coordinator,
                pushNavigationState = { events.add("pushNavState") },
            )

            assertNull(pendingTarget)
            assertNull(coordinator.pendingFragmentTargetUrl)
            assertEquals(
                listOf("showCover", "fallbackLoad:$paneB", "scheduleReveal"),
                events,
            )
        }

        // 4. Stale JS callback after generation bump (e.g. goBack()/goForward()) is completely ignored.
        run {
            var generation = 1
            val capturedGen = generation
            var pendingTarget: String? = paneB
            val fallbackLoads = mutableListOf<String>()
            var jsCallback: ((String?) -> Unit)? = null

            val coordinator = TunnBrowserReusedInitCoordinator(
                onShowCover = {},
                onDismissCover = {},
                onScheduleReveal = { error("stale generation must not schedule reveal") },
                onScheduleImmediateNavPush = {},
                onPushNavigationState = { error("stale generation must not push nav") },
            )

            TunnBrowserWebView.replaceFragmentInWebView(
                targetUrl = paneB,
                hash = paneBHash,
                isCurrentGeneration = { generation == capturedGen },
                clearPendingIfMatching = { if (pendingTarget == it) pendingTarget = null },
                evaluateJavascript = { _, cb -> jsCallback = cb },
                liveUrlProvider = { paneA },
                loadUrlFallback = { fallbackLoads.add(it) },
                reusedInitCoordinator = coordinator,
                pushNavigationState = { error("stale generation must not push nav") },
            )

            // Simulate goBack() bumping generation and clearing pending target.
            generation += 1
            pendingTarget = null
            jsCallback!!.invoke("false")

            assertTrue(fallbackLoads.isEmpty())
        }
    }

    @Test
    fun proxyHttpErrorFollowedByPageStartedAndPageFinishedPreservesLoadErrorUntilRetry() {
        val tracker = TunnBrowserMainFrameLoadTracker()
        val navPushes = mutableListOf<String>()
        val emittedErrors = mutableListOf<Triple<String, Long, String>>()
        val wv = mock(WebView::class.java)

        val host = object : TunnBrowserNavigationHost {
            override val currentWebView: WebView = wv
            override val isDisposed: Boolean = false
            override fun openExternalUri(uri: Uri) = Unit

            override fun onMainFramePageStarted(url: String?) {
                if (tracker.onMainFramePageStarted(url)) {
                    navPushes.add("started:$url")
                }
            }

            override fun onMainFramePageFinished(url: String?) {
                if (tracker.onMainFramePageFinished()) {
                    navPushes.add("finished:$url")
                }
            }

            override fun onMainFrameLoadError(url: String, code: Long, message: String) {
                tracker.onMainFrameLoadError(url, fromHttpError = false)
                emittedErrors.add(Triple(url, code, message))
            }

            override fun onMainFrameHttpLoadError(url: String, code: Long, message: String) {
                tracker.onMainFrameLoadError(url, fromHttpError = true)
                emittedErrors.add(Triple(url, code, message))
            }

            override fun onRenderProcessGone(): Boolean = false
        }

        val client = TunnBrowserWebViewClient(host)
        val url = "http://workstation-a.tunn:17318/"

        val uri = mock(Uri::class.java)
        whenever(uri.toString()).thenReturn(url)
        val req = mock(WebResourceRequest::class.java)
        whenever(req.isForMainFrame).thenReturn(true)
        whenever(req.url).thenReturn(uri)

        val resp = mock(WebResourceResponse::class.java)
        whenever(resp.statusCode).thenReturn(502)
        whenever(resp.reasonPhrase).thenReturn("Bad Gateway")
        whenever(resp.mimeType).thenReturn("text/plain")
        whenever(resp.responseHeaders).thenReturn(mapOf("X-Tunn-Proxy-Error" to "1"))

        // Order A: onPageStarted -> onReceivedHttpError -> onPageFinished.
        client.onPageStarted(wv, url, null)
        client.onReceivedHttpError(wv, req, resp)
        client.onPageFinished(wv, url)

        assertTrue(tracker.mainFrameLoadFailed)
        assertEquals(
            listOf(Triple(url, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway")),
            emittedErrors,
        )
        assertEquals(listOf("started:$url"), navPushes)
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = url,
                committedUrl = url,
                hasLoadError = tracker.mainFrameLoadFailed,
            ),
        )

        // Order B (Chromium HTTP error commit order): onReceivedHttpError -> onPageStarted -> onPageFinished.
        navPushes.clear()
        emittedErrors.clear()
        tracker.onExplicitNavigationStart()
        client.onReceivedHttpError(wv, req, resp)
        client.onPageStarted(wv, url, null)
        client.onPageFinished(wv, url)

        assertTrue(tracker.mainFrameLoadFailed)
        assertEquals(
            listOf(Triple(url, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway")),
            emittedErrors,
        )
        assertTrue("Error-body start/finish must not push nav state and wipe overlay", navPushes.isEmpty())

        // Retry succeeds (HTTP 200): explicit retry or fresh onPageStarted clears failure so onPageFinished pushes nav state.
        tracker.onExplicitNavigationStart()
        client.onPageStarted(wv, url, null)
        client.onPageFinished(wv, url)

        assertFalse(tracker.mainFrameLoadFailed)
        assertEquals(listOf("started:$url", "finished:$url"), navPushes)
    }

    @Test
    fun proxyHttpErrorOrderBMatchesFragmentStrippedErrorUrlWithFullFragmentNavigationUrl() {
        val tracker = TunnBrowserMainFrameLoadTracker()
        val navPushes = mutableListOf<String>()
        val emittedErrors = mutableListOf<Triple<String, Long, String>>()
        val wv = mock(WebView::class.java)

        val host = object : TunnBrowserNavigationHost {
            override val currentWebView: WebView = wv
            override val isDisposed: Boolean = false
            override fun openExternalUri(uri: Uri) = Unit

            override fun onMainFramePageStarted(url: String?) {
                if (tracker.onMainFramePageStarted(url)) {
                    navPushes.add("started:$url")
                }
            }

            override fun onMainFramePageFinished(url: String?) {
                if (tracker.onMainFramePageFinished()) {
                    navPushes.add("finished:$url")
                }
            }

            override fun onMainFrameLoadError(url: String, code: Long, message: String) {
                tracker.onMainFrameLoadError(url, fromHttpError = false)
                emittedErrors.add(Triple(url, code, message))
            }

            override fun onMainFrameHttpLoadError(url: String, code: Long, message: String) {
                tracker.onMainFrameLoadError(url, fromHttpError = true)
                emittedErrors.add(Triple(url, code, message))
            }

            override fun onRenderProcessGone(): Boolean = false
        }

        val client = TunnBrowserWebViewClient(host)
        val httpErrorUrl = "http://workstation-a.tunn:17318/?embed=1"
        val fullFragmentUrl = "http://workstation-a.tunn:17318/?embed=1#/pane/pane-a?theme=dark"

        val uri = mock(Uri::class.java)
        whenever(uri.toString()).thenReturn(httpErrorUrl)
        val req = mock(WebResourceRequest::class.java)
        whenever(req.isForMainFrame).thenReturn(true)
        whenever(req.url).thenReturn(uri)

        val resp = mock(WebResourceResponse::class.java)
        whenever(resp.statusCode).thenReturn(502)
        whenever(resp.reasonPhrase).thenReturn("Bad Gateway")
        whenever(resp.mimeType).thenReturn("text/plain")
        whenever(resp.responseHeaders).thenReturn(mapOf("X-Tunn-Proxy-Error" to "1"))

        // Order B on Standalone Chat: onReceivedHttpError gets the fragment-stripped HTTP URL,
        // while onPageStarted and onPageFinished get the full `#/pane/...` URL.
        client.onReceivedHttpError(wv, req, resp)
        client.onPageStarted(wv, fullFragmentUrl, null)
        client.onPageFinished(wv, fullFragmentUrl)

        assertTrue(tracker.mainFrameLoadFailed)
        assertEquals(
            listOf(Triple(httpErrorUrl, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway")),
            emittedErrors,
        )
        assertTrue(
            "Fragment-bearing error-body start/finish must not push nav state and dismiss overlay",
            navPushes.isEmpty(),
        )

        // Navigating to a different document base clears failure cleanly even without onExplicitNavigationStart.
        val otherBaseUrl = "http://workstation-a.tunn:17318/other?embed=1#/pane/pane-a"
        client.onReceivedHttpError(wv, req, resp)
        client.onPageStarted(wv, otherBaseUrl, null)
        client.onPageFinished(wv, otherBaseUrl)
        assertFalse(tracker.mainFrameLoadFailed)
        assertEquals(listOf("started:$otherBaseUrl", "finished:$otherBaseUrl"), navPushes)

        // Retry on the original `#fragment` URL clears error state and pushes navigation state on success.
        navPushes.clear()
        client.onReceivedHttpError(wv, req, resp)
        client.onPageStarted(wv, fullFragmentUrl, null)
        client.onPageFinished(wv, fullFragmentUrl)
        assertTrue(tracker.mainFrameLoadFailed)
        assertTrue(navPushes.isEmpty())

        tracker.onExplicitNavigationStart()
        client.onPageStarted(wv, fullFragmentUrl, null)
        client.onPageFinished(wv, fullFragmentUrl)
        assertFalse(tracker.mainFrameLoadFailed)
        assertEquals(listOf("started:$fullFragmentUrl", "finished:$fullFragmentUrl"), navPushes)
    }

    @Test
    fun executeLoadRequestInWebViewForcesNetworkReloadWhenRecoveringFromLoadError() {
        val paneA = "http://workstation-a.tunn:17318/?embed=1#/pane/pane-a?theme=dark"
        val paneB = "http://workstation-a.tunn:17318/?embed=1#/pane/pane-b?theme=dark"
        val otherPath = "http://workstation-a.tunn:17318/other?embed=1#/pane/pane-b"

        // 1. Retry on exact same normalized `#fragment` URL after load error -> reload().
        run {
            val events = mutableListOf<String>()
            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneA,
                committedUrl = "HTTP://Workstation-A.tunn:17318/?embed=1#/pane/pane-a?theme=dark",
                hadLoadError = true,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { _, _ -> events.add("evalJs") },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            assertEquals(listOf("reload", "dispatched:$paneA"), events)
        }

        // 2. Switching to a different `#fragment` on the same document base after a load error ->
        // replaces URL via history.replaceState and calls window.location.reload() (no plain loadUrl).
        run {
            val events = mutableListOf<String>()
            var capturedScript: String? = null
            var jsCallback: ((String?) -> Unit)? = null

            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneB,
                committedUrl = paneA,
                hadLoadError = true,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { script, cb ->
                    capturedScript = script
                    jsCallback = cb
                    events.add("evalJs")
                },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )

            assertEquals(listOf("evalJs"), events)
            val script = capturedScript!!
            assertTrue(script.contains("window.location.origin !== target.origin"))
            assertTrue(script.contains("window.history.replaceState(null, \"\", nextUrl);"))
            assertTrue(script.contains("window.location.reload();"))

            jsCallback!!.invoke("true")
            assertEquals(listOf("evalJs", "dispatched:$paneB"), events)
        }

        // 3. Same-base `#fragment` load after error falls back to loadUrl when JS returns "false"
        // (e.g. chrome-error:// origin mismatch) or throws synchronously.
        run {
            val events = mutableListOf<String>()
            var jsCallback: ((String?) -> Unit)? = null

            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneB,
                committedUrl = paneA,
                hadLoadError = true,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { _, cb ->
                    jsCallback = cb
                    events.add("evalJs")
                },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            jsCallback!!.invoke("false")
            assertEquals(listOf("evalJs", "loadUrl:$paneB", "dispatched:$paneB"), events)
        }

        run {
            val events = mutableListOf<String>()
            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneB,
                committedUrl = paneA,
                hadLoadError = true,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { _, _ -> throw IllegalStateException("WebView destroyed") },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            assertEquals(listOf("loadUrl:$paneB", "dispatched:$paneB"), events)
        }

        // 4. Stale generation callback is ignored without invoking fallback loadUrl.
        run {
            var generation = 1
            val captured = generation
            val events = mutableListOf<String>()
            var jsCallback: ((String?) -> Unit)? = null

            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneB,
                committedUrl = paneA,
                hadLoadError = true,
                isCurrentGeneration = { generation == captured },
                reload = { events.add("reload") },
                evaluateJavascript = { _, cb ->
                    jsCallback = cb
                    events.add("evalJs")
                },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            generation += 1
            jsCallback!!.invoke("false")
            assertEquals(listOf("evalJs"), events)
        }

        // 5. Different document base after error (or no prior error) uses plain loadUrl.
        run {
            val events = mutableListOf<String>()
            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = otherPath,
                committedUrl = paneA,
                hadLoadError = true,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { _, _ -> events.add("evalJs") },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            TunnBrowserWebView.executeLoadRequestInWebView(
                requestUrl = paneA,
                committedUrl = paneA,
                hadLoadError = false,
                isCurrentGeneration = { true },
                reload = { events.add("reload") },
                evaluateJavascript = { _, _ -> events.add("evalJs") },
                loadUrl = { url -> events.add("loadUrl:$url") },
                onLoadDispatched = { url -> events.add("dispatched:$url") },
            )
            assertEquals(
                listOf("loadUrl:$otherPath", "dispatched:$otherPath", "loadUrl:$paneA", "dispatched:$paneA"),
                events,
            )
        }
    }
}

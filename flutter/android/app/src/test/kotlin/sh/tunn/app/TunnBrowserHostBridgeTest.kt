package sh.tunn.app

import android.os.Handler
import android.webkit.WebView
import io.flutter.plugin.common.BinaryMessenger
import kotlinx.coroutines.CoroutineStart
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.async
import kotlinx.coroutines.runBlocking
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Assert.fail
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify

class TunnBrowserHostBridgeTest {

    private class FakeBridgeTarget(
        override var currentWebView: WebView = mock(WebView::class.java),
        override var isDisposed: Boolean = false,
    ) : TunnBrowserBridgeTarget {
        override val isLoadingPage: Boolean = false
        override val currentProgress: Double = 1.0
        var reloadRequests: Int = 0
        var historyNavigations: Int = 0
        val requestedUrls = mutableListOf<String>()
        val updatedProxies = mutableListOf<BridgeBrowserProxyConfig>()
        var nextProxyError: Throwable? = null
        var nextProxySyncThrow: Throwable? = null

        override fun requestLoadUrl(url: String) {
            requestedUrls.add(url)
        }

        override fun onHistoryNavigation() {
            historyNavigations += 1
        }

        override fun requestReload() {
            reloadRequests += 1
        }

        override fun stopRefreshing() = Unit
        override fun applyPageZoom(zoom: Double) = Unit
        override fun updateProxyConfig(
            proxy: BridgeBrowserProxyConfig,
            onComplete: (Throwable?) -> Unit,
        ) {
            updatedProxies.add(proxy)
            nextProxySyncThrow?.let {
                nextProxySyncThrow = null
                throw it
            }
            val err = nextProxyError
            nextProxyError = null
            onComplete(err)
        }
    }

    @Test
    fun findInPageAvoidsFindNextAfterZeroMatchesOrNavigationReset() = runBlocking {
        val wv = mock(WebView::class.java)
        val target = FakeBridgeTarget(currentWebView = wv)
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 1,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        // First search: calls findAllAsync and completes with 2 matches.
        val firstDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("needle", forward = true)
        }
        bridge.onFindResult(activeMatchOrdinal = 0, numberOfMatches = 2, isDoneCounting = true)
        val first = firstDeferred.await()
        assertEquals(1L, first.activeMatch)
        assertEquals(2L, first.totalMatches)
        verify(wv, times(1)).findAllAsync("needle")

        // Repeat search with lastMatchCount > 0: calls findNext(true).
        val secondDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("needle", forward = true)
        }
        bridge.onFindResult(activeMatchOrdinal = 1, numberOfMatches = 2, isDoneCounting = true)
        val second = secondDeferred.await()
        assertEquals(2L, second.activeMatch)
        assertEquals(2L, second.totalMatches)
        verify(wv, times(1)).findNext(true)

        // Search returning 0 matches: repeat with same query must call findAllAsync, NOT findNext.
        val zeroDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("missing", forward = true)
        }
        bridge.onFindResult(activeMatchOrdinal = 0, numberOfMatches = 0, isDoneCounting = true)
        val zero = zeroDeferred.await()
        assertEquals(0L, zero.activeMatch)
        assertEquals(0L, zero.totalMatches)

        val repeatZeroDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("missing", forward = true)
        }
        bridge.onFindResult(activeMatchOrdinal = 0, numberOfMatches = 0, isDoneCounting = true)
        val repeatZero = repeatZeroDeferred.await()
        assertEquals(0L, repeatZero.activeMatch)
        assertEquals(0L, repeatZero.totalMatches)
        verify(wv, times(2)).findAllAsync("missing")
        verify(wv, times(1)).findNext(true)

        // Pending find is completed with 0/0 on navigation start (resetFindState),
        // and a subsequent search for the previous query re-runs findAllAsync.
        val pendingDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("needle", forward = true)
        }
        bridge.resetFindState()
        val cancelled = pendingDeferred.await()
        assertEquals(0L, cancelled.activeMatch)
        assertEquals(0L, cancelled.totalMatches)

        val afterNavDeferred = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.findInPage("needle", forward = true)
        }
        bridge.onFindResult(activeMatchOrdinal = 0, numberOfMatches = 1, isDoneCounting = true)
        val afterNav = afterNavDeferred.await()
        assertEquals(1L, afterNav.activeMatch)
        assertEquals(1L, afterNav.totalMatches)
        verify(wv, times(3)).findAllAsync("needle")
        verify(wv, never()).findNext(false)
    }

    @Test
    fun reloadDelegatesToTargetRequestReload() {
        val wv = mock(WebView::class.java)
        val target = FakeBridgeTarget(currentWebView = wv)
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 2,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        bridge.reload()
        assertEquals(1, target.reloadRequests)
        verify(wv, never()).reload()

        target.isDisposed = true
        bridge.reload()
        assertEquals(1, target.reloadRequests)
    }

    @Test
    fun loadUrlRejectsInvalidUrlsWithBadUrlErrorAndAcceptsValidUrls() {
        val target = FakeBridgeTarget()
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 3,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        // Full URL validation matrix lives in TunnBrowserPoliciesTest; verify bridge error wrapping.
        try {
            bridge.loadUrl("http://")
            fail("expected BrowserBridgeError(bad-url)")
        } catch (e: BrowserBridgeError) {
            assertEquals("bad-url", e.code)
        }
        assertEquals(emptyList<String>(), target.requestedUrls)

        bridge.loadUrl("https://workstation-a.tunn:8080/logs?follow=1")
        // Valid external and blocked-scheme URLs must not throw bad-url; policy routing handles them.
        bridge.loadUrl("mailto:dev@example.com")
        bridge.loadUrl("file:///etc/hosts")
        assertEquals(
            listOf(
                "https://workstation-a.tunn:8080/logs?follow=1",
                "mailto:dev@example.com",
                "file:///etc/hosts",
            ),
            target.requestedUrls,
        )

        // Disposed target is a no-op even for invalid input.
        target.isDisposed = true
        bridge.loadUrl("")
        assertEquals(3, target.requestedUrls.size)
    }

    @Test
    fun updateProxyTrimsHostAllowsClearSentinelAndRejectsBadProxy() = runBlocking {
        val target = FakeBridgeTarget()
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 4,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        // Full proxy validation matrix lives in TunnBrowserPoliciesTest; verify bridge error wrapping.
        try {
            bridge.updateProxy(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 0L))
            fail("expected BrowserBridgeError(bad-proxy)")
        } catch (e: BrowserBridgeError) {
            assertEquals("bad-proxy", e.code)
        }
        assertTrue(target.updatedProxies.isEmpty())

        // Valid proxy trims host; explicit clear-proxy sentinel ("", 0) succeeds.
        bridge.updateProxy(BridgeBrowserProxyConfig(host = "  127.0.0.1  ", port = 1080L))
        bridge.updateProxy(BridgeBrowserProxyConfig(host = "", port = 0L))
        assertEquals(
            listOf(
                BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
                BridgeBrowserProxyConfig(host = "", port = 0L),
            ),
            target.updatedProxies,
        )
    }

    @Test
    fun updateProxyMapsCallbackAndSyncFailuresToBadProxyError() = runBlocking {
        val target = FakeBridgeTarget()
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 6,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        target.nextProxyError = IllegalStateException("WebView PROXY_OVERRIDE unsupported")
        try {
            bridge.updateProxy(BridgeBrowserProxyConfig(host = "::1", port = 65535L))
            fail("expected BrowserBridgeError(bad-proxy)")
        } catch (e: BrowserBridgeError) {
            assertEquals("bad-proxy", e.code)
            assertEquals("WebView PROXY_OVERRIDE unsupported", e.message)
        }

        // Null-message Throwable falls back to default message.
        target.nextProxyError = RuntimeException()
        try {
            bridge.updateProxy(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L))
            fail("expected BrowserBridgeError(bad-proxy)")
        } catch (e: BrowserBridgeError) {
            assertEquals("bad-proxy", e.code)
            assertEquals("Failed to apply WebView proxy", e.message)
        }

        // Synchronous exception from target.updateProxyConfig is also mapped cleanly.
        target.nextProxySyncThrow = IllegalArgumentException("Malformed proxy rule")
        try {
            bridge.updateProxy(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L))
            fail("expected BrowserBridgeError(bad-proxy)")
        } catch (e: BrowserBridgeError) {
            assertEquals("bad-proxy", e.code)
            assertEquals("Malformed proxy rule", e.message)
        }
    }

    @Test
    fun clearSiteDataAwaitsRemoveAllCookiesBeforeFlushStorageAndCache() = runBlocking {
        val wv = mock(WebView::class.java)
        val target = FakeBridgeTarget(currentWebView = wv)
        val steps = mutableListOf<String>()
        var cookieCallback: ((Boolean) -> Unit)? = null

        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 5,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
            removeAllCookies = { cb ->
                steps.add("removeAllCookies")
                cookieCallback = cb
            },
            flushCookies = { steps.add("flushCookies") },
            deleteWebStorage = { steps.add("deleteWebStorage") },
        )

        val clearJob = async(start = CoroutineStart.UNDISPATCHED) {
            bridge.clearSiteData()
        }

        // Must still be suspended awaiting removeAllCookies completion.
        assertFalse(clearJob.isCompleted)
        assertEquals(listOf("removeAllCookies"), steps)
        verify(wv, never()).clearCache(true)

        // Complete removeAllCookies callback -> coroutine resumes and finishes remaining cleanup.
        cookieCallback!!.invoke(true)
        clearJob.await()

        assertEquals(
            listOf("removeAllCookies", "flushCookies", "deleteWebStorage"),
            steps,
        )
        verify(wv, times(1)).clearCache(true)
    }

    @Test
    fun goBackAndGoForwardNotifyTargetHistoryNavigationWhenPossible() {
        val wv = mock(WebView::class.java)
        org.mockito.Mockito.`when`(wv.canGoBack()).thenReturn(true)
        org.mockito.Mockito.`when`(wv.canGoForward()).thenReturn(false)
        val target = FakeBridgeTarget(currentWebView = wv)
        val bridge = TunnBrowserHostBridge(
            messenger = mock(BinaryMessenger::class.java),
            viewId = 6,
            mainHandler = mock(Handler::class.java),
            target = target,
            mainDispatcher = Dispatchers.Unconfined,
        )

        bridge.goBack()
        assertEquals(1, target.historyNavigations)
        verify(wv, times(1)).goBack()

        bridge.goForward()
        assertEquals(1, target.historyNavigations)
        verify(wv, never()).goForward()

        org.mockito.Mockito.`when`(wv.canGoForward()).thenReturn(true)
        bridge.goForward()
        assertEquals(2, target.historyNavigations)
        verify(wv, times(1)).goForward()
    }
}

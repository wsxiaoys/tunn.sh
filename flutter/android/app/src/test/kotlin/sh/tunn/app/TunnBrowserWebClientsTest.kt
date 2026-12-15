package sh.tunn.app

import android.content.Context
import android.net.Uri
import android.webkit.HttpAuthHandler
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserWebClientsTest {

    private class FakeNavigationHost(
        override var currentWebView: WebView = mock(WebView::class.java),
        override var isDisposed: Boolean = false,
        override var proxyHost: String = "127.0.0.1",
        override var proxyPort: Int = 18080,
        override var proxyUser: String = "tunn",
        override var proxyPass: String = "secret",
    ) : TunnBrowserNavigationHost {
        override var consecutiveProxyAuthFailures: Int = 0
        val externalUris = mutableListOf<Uri>()
        val startedUrls = mutableListOf<String?>()
        val finishedUrls = mutableListOf<String?>()
        val loadErrors = mutableListOf<Triple<String, Long, String>>()
        var renderProcessGoneCalls = 0
        var renderProcessGoneResult = true

        override fun openExternalUri(uri: Uri) {
            externalUris.add(uri)
        }

        override fun onMainFramePageStarted(url: String?) {
            startedUrls.add(url)
        }

        override fun onMainFramePageFinished(url: String?) {
            finishedUrls.add(url)
        }

        override fun onMainFrameLoadError(url: String, code: Long, message: String) {
            loadErrors.add(Triple(url, code, message))
        }

        override fun onRenderProcessGone(): Boolean {
            renderProcessGoneCalls++
            return renderProcessGoneResult
        }
    }

    private class FakeChromeHost(
        override var isDisposed: Boolean = false,
    ) : TunnBrowserChromeHost {
        val progressEvents = mutableListOf<Int>()
        var titleCount = 0
        val favicons = mutableListOf<String?>()
        val openedTabs = mutableListOf<String>()

        override fun onProgressChanged(newProgress: Int) {
            progressEvents.add(newProgress)
        }

        override fun onTitleReceived() {
            titleCount++
        }

        override fun onFaviconReceived(iconDataUrl: String?) {
            favicons.add(iconDataUrl)
        }

        override fun onOpenNewTab(url: String) {
            openedTabs.add(url)
        }
    }

    private fun requestWithScheme(scheme: String?): Pair<WebResourceRequest, Uri> {
        val uri = mock(Uri::class.java)
        whenever(uri.scheme).thenReturn(scheme)
        val req = mock(WebResourceRequest::class.java)
        whenever(req.url).thenReturn(uri)
        return req to uri
    }

    @Test
    fun webViewClientHandlesSchemeDecisions() {
        val host = FakeNavigationHost()
        val client = TunnBrowserWebViewClient(host)

        val (httpReq, _) = requestWithScheme("https")
        assertFalse(client.shouldOverrideUrlLoading(host.currentWebView, httpReq))
        assertTrue(host.externalUris.isEmpty())

        val (mailtoReq, mailtoUri) = requestWithScheme("mailto")
        assertTrue(client.shouldOverrideUrlLoading(host.currentWebView, mailtoReq))
        assertEquals(listOf(mailtoUri), host.externalUris)

        val (intentReq, _) = requestWithScheme("intent")
        assertTrue(client.shouldOverrideUrlLoading(host.currentWebView, intentReq))
        assertEquals(1, host.externalUris.size)

        assertFalse(client.shouldOverrideUrlLoading(host.currentWebView, null as WebResourceRequest?))
    }

    @Test
    fun webViewClientProceedsProxyAuthUpToBudgetThenCancels() {
        val host = FakeNavigationHost()
        val client = TunnBrowserWebViewClient(host)

        val h1 = mock(HttpAuthHandler::class.java)
        client.onReceivedHttpAuthRequest(host.currentWebView, h1, "127.0.0.1", "tunn.sh")
        verify(h1).proceed("tunn", "secret")
        assertEquals(1, host.consecutiveProxyAuthFailures)

        val h2 = mock(HttpAuthHandler::class.java)
        client.onReceivedHttpAuthRequest(host.currentWebView, h2, "127.0.0.1:18080", "tunn.sh")
        verify(h2).proceed("tunn", "secret")
        assertEquals(2, host.consecutiveProxyAuthFailures)

        val h3 = mock(HttpAuthHandler::class.java)
        client.onReceivedHttpAuthRequest(host.currentWebView, h3, "127.0.0.1", "tunn.sh")
        verify(h3).cancel()
        verify(h3, never()).proceed("tunn", "secret")

        // Non-matching host cancels even with budget available.
        host.consecutiveProxyAuthFailures = 0
        val h4 = mock(HttpAuthHandler::class.java)
        client.onReceivedHttpAuthRequest(host.currentWebView, h4, "evil.example", "tunn.sh")
        verify(h4).cancel()
    }

    @Test
    fun webViewClientForwardsOnlyMainFrameErrors() {
        val host = FakeNavigationHost()
        val client = TunnBrowserWebViewClient(host)

        val subReq = mock(WebResourceRequest::class.java)
        whenever(subReq.isForMainFrame).thenReturn(false)
        val err = mock(WebResourceError::class.java)
        whenever(err.errorCode).thenReturn(-2)
        whenever(err.description).thenReturn("ERR_NAME_NOT_RESOLVED")

        client.onReceivedError(host.currentWebView, subReq, err)
        assertTrue(host.loadErrors.isEmpty())

        val mainReq = mock(WebResourceRequest::class.java)
        val uri = mock(Uri::class.java)
        whenever(uri.toString()).thenReturn("http://localhost:3000/")
        whenever(mainReq.isForMainFrame).thenReturn(true)
        whenever(mainReq.url).thenReturn(uri)

        client.onReceivedError(host.currentWebView, mainReq, err)
        assertEquals(
            listOf(Triple("http://localhost:3000/", -2L, "ERR_NAME_NOT_RESOLVED")),
            host.loadErrors,
        )
    }

    @Test
    fun webViewClientIgnoresRenderProcessGoneFromStaleWebView() {
        val active = mock(WebView::class.java)
        val stale = mock(WebView::class.java)
        val host = FakeNavigationHost(currentWebView = active)
        val client = TunnBrowserWebViewClient(host)
        val detail = mock(RenderProcessGoneDetail::class.java)

        assertFalse(client.onRenderProcessGone(stale, detail))
        assertEquals(0, host.renderProcessGoneCalls)

        assertTrue(client.onRenderProcessGone(active, detail))
        assertEquals(1, host.renderProcessGoneCalls)
    }

    @Test
    fun webChromeClientForwardsProgressTitleCreateWindowAndNullJsResults() {
        val host = FakeChromeHost()
        val dialogs = TunnBrowserDialogs(
            context = mock(Context::class.java),
            isDisposed = { host.isDisposed },
            onOpenNewTab = host::onOpenNewTab,
        )
        val client = TunnBrowserWebChromeClient(host, dialogs)
        val wv = mock(WebView::class.java)

        client.onProgressChanged(wv, 55)
        client.onReceivedTitle(wv, "App")
        client.onReceivedIcon(wv, null)
        assertEquals(listOf(55), host.progressEvents)
        assertEquals(1, host.titleCount)
        assertEquals(listOf<String?>(null), host.favicons)

        val hit = mock(WebView.HitTestResult::class.java)
        whenever(hit.extra).thenReturn("http://localhost:3000/new")
        whenever(wv.hitTestResult).thenReturn(hit)
        assertTrue(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = null))
        assertEquals(listOf("http://localhost:3000/new"), host.openedTabs)

        host.isDisposed = true
        assertFalse(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = null))
        assertEquals(1, host.openedTabs.size)

        assertFalse(client.onJsAlert(wv, "http://localhost", "hi", null))
        assertFalse(client.onJsConfirm(wv, "http://localhost", "ok?", null))
        assertFalse(client.onJsPrompt(wv, "http://localhost", "name?", "a", null))
    }
}

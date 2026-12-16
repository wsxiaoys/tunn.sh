package sh.tunn.app

import android.content.Context
import android.net.Uri
import android.os.Handler
import android.os.Message
import android.webkit.HttpAuthHandler
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.ArgumentMatchers.anyLong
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
        val externalUris = mutableListOf<Uri>()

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

        override fun openExternalUri(uri: Uri) {
            externalUris.add(uri)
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
        val context = mock(Context::class.java)
        val handler = mock(Handler::class.java)
        val popup = mock(WebView::class.java)
        val popupSettings = mock(WebSettings::class.java)
        whenever(popup.settings).thenReturn(popupSettings)

        val dialogs = TunnBrowserDialogs(
            context = context,
            isDisposed = { host.isDisposed },
            onOpenNewTab = host::onOpenNewTab,
        )
        val client = TunnBrowserWebChromeClient(
            host = host,
            dialogs = dialogs,
            mainHandler = handler,
            createPopupWebView = { popup },
        )
        val wv = mock(WebView::class.java)
        whenever(wv.context).thenReturn(context)

        client.onProgressChanged(wv, 55)
        client.onReceivedTitle(wv, "App")
        client.onReceivedIcon(wv, null)
        assertEquals(listOf(55), host.progressEvents)
        assertEquals(1, host.titleCount)
        assertEquals(listOf<String?>(null), host.favicons)

        // Null resultMsg must return false without violating WebViewTransport contract.
        assertFalse(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = null))

        // Valid WebViewTransport attaches popup WebView, sends message, forwards URL, and destroys popup.
        val transport = mock(WebView.WebViewTransport::class.java)
        val msg = mock(Message::class.java)
        msg.obj = transport
        assertTrue(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg))
        verify(transport).webView = popup
        verify(msg).sendToTarget()
        verify(popupSettings).allowFileAccess = false
        verify(popupSettings).allowContentAccess = false

        val popupClientCaptor = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(popup).setWebViewClient(popupClientCaptor.capture())

        val (req, uri) = requestWithScheme("https")
        whenever(uri.toString()).thenReturn("https://localhost:3000/new")
        assertTrue(popupClientCaptor.value.shouldOverrideUrlLoading(popup, req))
        assertEquals(listOf("https://localhost:3000/new"), host.openedTabs)
        verify(popup).destroy()

        host.isDisposed = true
        assertFalse(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg))
        assertEquals(1, host.openedTabs.size)

        assertFalse(client.onJsAlert(wv, "http://localhost", "hi", null))
        assertFalse(client.onJsConfirm(wv, "http://localhost", "ok?", null))
        assertFalse(client.onJsPrompt(wv, "http://localhost", "name?", "a", null))
    }

    @Test
    fun webChromeClientCreateWindowEnforcesSchemePolicyAndCleansUpOnTimeout() {
        val host = FakeChromeHost()
        val context = mock(Context::class.java)
        val handler = mock(Handler::class.java)
        val dialogs = TunnBrowserDialogs(
            context = context,
            isDisposed = { host.isDisposed },
            onOpenNewTab = host::onOpenNewTab,
        )
        val wv = mock(WebView::class.java)
        whenever(wv.context).thenReturn(context)

        // Blocked scheme (file://) must not open a tab and must still destroy popup.
        val blockedPopup = mock(WebView::class.java)
        val client1 = TunnBrowserWebChromeClient(host, dialogs, handler) { blockedPopup }
        val msg1 = mock(Message::class.java)
        msg1.obj = mock(WebView.WebViewTransport::class.java)
        assertTrue(client1.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg1))
        val captor1 = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(blockedPopup).setWebViewClient(captor1.capture())
        val (fileReq, fileUri) = requestWithScheme("file")
        whenever(fileUri.toString()).thenReturn("file:///etc/hosts")
        assertTrue(captor1.value.shouldOverrideUrlLoading(blockedPopup, fileReq))
        assertTrue(host.openedTabs.isEmpty())
        assertTrue(host.externalUris.isEmpty())
        verify(blockedPopup).destroy()

        // External scheme (mailto:) forwards to openExternalUri and destroys popup.
        val externalPopup = mock(WebView::class.java)
        val client2 = TunnBrowserWebChromeClient(host, dialogs, handler) { externalPopup }
        val msg2 = mock(Message::class.java)
        msg2.obj = mock(WebView.WebViewTransport::class.java)
        assertTrue(client2.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg2))
        val captor2 = ArgumentCaptor.forClass(WebViewClient::class.java)
        verify(externalPopup).setWebViewClient(captor2.capture())
        val (mailtoReq, mailtoUri) = requestWithScheme("mailto")
        whenever(mailtoUri.toString()).thenReturn("mailto:test@example.com")
        assertTrue(captor2.value.shouldOverrideUrlLoading(externalPopup, mailtoReq))
        assertEquals(listOf(mailtoUri), host.externalUris)
        verify(externalPopup).destroy()

        // Never-navigated popup is cleaned up when the timeout runnable fires.
        val idlePopup = mock(WebView::class.java)
        val timeoutHandler = mock(Handler::class.java)
        val client3 = TunnBrowserWebChromeClient(host, dialogs, timeoutHandler) { idlePopup }
        val msg3 = mock(Message::class.java)
        msg3.obj = mock(WebView.WebViewTransport::class.java)
        assertTrue(client3.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg3))
        val runnableCaptor = ArgumentCaptor.forClass(Runnable::class.java)
        verify(timeoutHandler).postDelayed(runnableCaptor.capture(), anyLong())
        verify(idlePopup, never()).destroy()
        runnableCaptor.value.run()
        verify(idlePopup).destroy()
    }
}

package sh.tunn.app

import android.content.Context
import android.net.Uri
import android.os.Handler
import android.os.Message
import android.webkit.RenderProcessGoneDetail
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebSettings
import android.webkit.WebView
import android.webkit.WebViewClient
import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertTrue
import org.junit.Test
import org.mockito.ArgumentCaptor
import org.mockito.ArgumentMatchers.anyLong
import org.mockito.Mockito.doThrow
import org.mockito.Mockito.mock
import org.mockito.Mockito.never
import org.mockito.Mockito.times
import org.mockito.Mockito.verify
import org.mockito.Mockito.`when` as whenever

class TunnBrowserWebClientsTest {

    private class FakeNavigationHost(
        override var currentWebView: WebView = mock(WebView::class.java),
        override var isDisposed: Boolean = false,
    ) : TunnBrowserNavigationHost {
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
        val fileChooserRequests = mutableListOf<Pair<ValueCallback<Array<Uri>>?, WebChromeClient.FileChooserParams?>>()
        var fileChooserResult = true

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

        override fun onShowFileChooser(
            filePathCallback: ValueCallback<Array<Uri>>?,
            params: WebChromeClient.FileChooserParams?,
        ): Boolean {
            fileChooserRequests.add(filePathCallback to params)
            return fileChooserResult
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

    private fun mockHttpRequest(url: String, isForMainFrame: Boolean): WebResourceRequest {
        val uri = mock(Uri::class.java)
        whenever(uri.toString()).thenReturn(url)
        val req = mock(WebResourceRequest::class.java)
        whenever(req.isForMainFrame).thenReturn(isForMainFrame)
        whenever(req.url).thenReturn(uri)
        return req
    }

    private fun mockHttpResponse(
        statusCode: Int,
        reasonPhrase: String? = "Bad Gateway",
        mimeType: String? = "text/plain",
        headers: Map<String, String>? = emptyMap(),
    ): WebResourceResponse {
        val resp = mock(WebResourceResponse::class.java)
        whenever(resp.statusCode).thenReturn(statusCode)
        whenever(resp.reasonPhrase).thenReturn(reasonPhrase)
        whenever(resp.mimeType).thenReturn(mimeType)
        whenever(resp.responseHeaders).thenReturn(headers)
        return resp
    }

    @Test
    fun webViewClientHandlesProxyGateway502HttpError() {
        val host = FakeNavigationHost()
        val client = TunnBrowserWebViewClient(host)
        val url = "http://workstation-a.tunn:17318/"

        // Tagged 502 (mixed-case header) emits ERROR_CONNECT.
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(
                statusCode = 502,
                reasonPhrase = "Bad Gateway",
                mimeType = "text/plain",
                headers = mapOf("x-tunn-proxy-error" to "1"),
            ),
        )
        assertEquals(
            listOf(Triple(url, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway")),
            host.loadErrors,
        )

        // Blank reasonPhrase falls back to "Bad Gateway".
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(
                statusCode = 502,
                reasonPhrase = "   ",
                mimeType = "text/plain",
                headers = mapOf("X-Tunn-Proxy-Error" to "1"),
            ),
        )
        assertEquals(
            Triple(url, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway"),
            host.loadErrors.last(),
        )

        // Defensive fallback: untagged text/plain 502 on .tunn host triggers load error.
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(
                statusCode = 502,
                reasonPhrase = "Bad Gateway",
                mimeType = "text/plain",
                headers = emptyMap(),
            ),
        )
        assertEquals(3, host.loadErrors.size)
        assertEquals(
            Triple(url, WebViewClient.ERROR_CONNECT.toLong(), "Bad Gateway"),
            host.loadErrors.last(),
        )
    }

    @Test
    fun webViewClientIgnoresNonProxyOrSubresourceHttpErrors() {
        val host = FakeNavigationHost()
        val client = TunnBrowserWebViewClient(host)
        val url = "http://workstation-a.tunn:17318/"

        // Subresource 502 is ignored even when tagged.
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest("http://workstation-a.tunn:17318/api/health", isForMainFrame = false),
            mockHttpResponse(
                statusCode = 502,
                headers = mapOf("X-Tunn-Proxy-Error" to "1"),
            ),
        )

        // Upstream app HTML 502 without proxy error header is NOT hijacked.
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(
                statusCode = 502,
                mimeType = "text/html",
                headers = mapOf("Content-Type" to "text/html; charset=utf-8"),
            ),
        )

        // Main-frame 404 and 500 are NOT hijacked.
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(statusCode = 404, reasonPhrase = "Not Found", mimeType = "text/plain"),
        )
        client.onReceivedHttpError(
            host.currentWebView,
            mockHttpRequest(url, isForMainFrame = true),
            mockHttpResponse(statusCode = 500, reasonPhrase = "Internal Server Error", mimeType = "text/plain"),
        )

        // Null request or response is ignored safely.
        client.onReceivedHttpError(host.currentWebView, null, mockHttpResponse(statusCode = 502))
        client.onReceivedHttpError(host.currentWebView, mockHttpRequest(url, isForMainFrame = true), null)

        assertTrue(host.loadErrors.isEmpty())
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

    @Test
    fun webChromeClientCapsPendingPopupsAtMaxAndFreesSlotOnCleanup() {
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

        val createdPopups = mutableListOf<WebView>()
        val client = TunnBrowserWebChromeClient(host, dialogs, handler) {
            mock(WebView::class.java).also { createdPopups.add(it) }
        }

        val messages = List(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS + 1) {
            mock(Message::class.java).apply {
                obj = mock(WebView.WebViewTransport::class.java)
            }
        }

        repeat(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS) { idx ->
            assertTrue(
                client.onCreateWindow(
                    wv,
                    isDialog = false,
                    isUserGesture = true,
                    resultMsg = messages[idx],
                ),
            )
        }
        assertEquals(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS, createdPopups.size)

        // 5th concurrent popup must be rejected without creating a WebView or sending the message.
        val fifthMsg = messages[TunnBrowserWebChromeClient.MAX_PENDING_POPUPS]
        assertFalse(
            client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = fifthMsg),
        )
        assertEquals(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS, createdPopups.size)
        verify(fifthMsg, never()).sendToTarget()

        // Firing the first popup's timeout frees a slot so a new popup is accepted again.
        val runnableCaptor = ArgumentCaptor.forClass(Runnable::class.java)
        verify(handler, times(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS))
            .postDelayed(runnableCaptor.capture(), anyLong())
        runnableCaptor.allValues.first().run()
        verify(createdPopups.first(), times(1)).destroy()

        val afterCleanupMsg = mock(Message::class.java).apply {
            obj = mock(WebView.WebViewTransport::class.java)
        }
        assertTrue(
            client.onCreateWindow(
                wv,
                isDialog = false,
                isUserGesture = true,
                resultMsg = afterCleanupMsg,
            ),
        )
        assertEquals(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS + 1, createdPopups.size)
        verify(afterCleanupMsg, times(1)).sendToTarget()
    }

    @Test
    fun webChromeClientCancelPendingPopupsTearsDownAllAndRemovesCallbacksWithoutCme() {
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

        val popups = mutableListOf<WebView>()
        val client = TunnBrowserWebChromeClient(host, dialogs, handler) {
            mock(WebView::class.java).also { popups.add(it) }
        }

        repeat(3) {
            val msg = mock(Message::class.java).apply {
                obj = mock(WebView.WebViewTransport::class.java)
            }
            assertTrue(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = msg))
        }

        val runnableCaptor = ArgumentCaptor.forClass(Runnable::class.java)
        verify(handler, times(3)).postDelayed(runnableCaptor.capture(), anyLong())
        val timeouts = runnableCaptor.allValues

        client.cancelPendingPopups()

        popups.forEach { popup ->
            verify(popup, times(1)).destroy()
        }
        timeouts.forEach { timeout ->
            verify(handler, times(1)).removeCallbacks(timeout)
        }

        // Idempotent: re-cancelling or late timeout execution must not destroy popups a second time.
        client.cancelPendingPopups()
        timeouts.forEach { it.run() }
        popups.forEach { popup ->
            verify(popup, times(1)).destroy()
        }
    }

    @Test
    fun webChromeClientCleansUpPopupAndReturnsFalseWhenSendToTargetThrows() {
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

        val failedPopup = mock(WebView::class.java)
        val client = TunnBrowserWebChromeClient(host, dialogs, handler) { failedPopup }

        val failingMsg = mock(Message::class.java).apply {
            obj = mock(WebView.WebViewTransport::class.java)
        }
        doThrow(RuntimeException("Target handler dead")).`when`(failingMsg).sendToTarget()

        assertFalse(
            client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = failingMsg),
        )
        val runnableCaptor = ArgumentCaptor.forClass(Runnable::class.java)
        verify(handler, times(1)).postDelayed(runnableCaptor.capture(), anyLong())
        verify(handler, times(1)).removeCallbacks(runnableCaptor.value)
        verify(failedPopup, times(1)).destroy()

        // Failed creation must not leak a pending popup slot.
        repeat(TunnBrowserWebChromeClient.MAX_PENDING_POPUPS) {
            val okMsg = mock(Message::class.java).apply {
                obj = mock(WebView.WebViewTransport::class.java)
            }
            assertTrue(client.onCreateWindow(wv, isDialog = false, isUserGesture = true, resultMsg = okMsg))
        }
    }

    @Test
    fun webChromeClientOnShowFileChooserDelegatesWhenActive() {
        val host = FakeChromeHost()
        val dialogs = mock(TunnBrowserDialogs::class.java)
        val client = TunnBrowserWebChromeClient(host, dialogs, mock(Handler::class.java))
        val wv = mock(WebView::class.java)
        @Suppress("UNCHECKED_CAST")
        val callback = mock(ValueCallback::class.java) as ValueCallback<Array<Uri>>
        val params = mock(WebChromeClient.FileChooserParams::class.java)

        host.fileChooserResult = true
        assertTrue(client.onShowFileChooser(wv, callback, params))
        assertEquals(1, host.fileChooserRequests.size)
        assertEquals(callback, host.fileChooserRequests[0].first)
        assertEquals(params, host.fileChooserRequests[0].second)

        host.fileChooserResult = false
        assertFalse(client.onShowFileChooser(wv, callback, null))
        assertEquals(2, host.fileChooserRequests.size)
        assertEquals(null, host.fileChooserRequests[1].second)
    }

    @Test
    fun webChromeClientOnShowFileChooserReturnsFalseWhenDisposedOrCallbackNull() {
        val host = FakeChromeHost()
        val dialogs = mock(TunnBrowserDialogs::class.java)
        val client = TunnBrowserWebChromeClient(host, dialogs, mock(Handler::class.java))
        val wv = mock(WebView::class.java)
        @Suppress("UNCHECKED_CAST")
        val callback = mock(ValueCallback::class.java) as ValueCallback<Array<Uri>>
        val params = mock(WebChromeClient.FileChooserParams::class.java)

        assertFalse(client.onShowFileChooser(wv, null, params))
        assertTrue(host.fileChooserRequests.isEmpty())

        host.isDisposed = true
        assertFalse(client.onShowFileChooser(wv, callback, params))
        assertTrue(host.fileChooserRequests.isEmpty())
    }

    @Test
    fun chromeHostDefaultOnShowFileChooserReturnsFalse() {
        val minimalHost = object : TunnBrowserChromeHost {
            override val isDisposed: Boolean = false
            override fun onProgressChanged(newProgress: Int) = Unit
            override fun onTitleReceived() = Unit
            override fun onFaviconReceived(iconDataUrl: String?) = Unit
            override fun onOpenNewTab(url: String) = Unit
            override fun openExternalUri(uri: Uri) = Unit
        }
        @Suppress("UNCHECKED_CAST")
        val callback = mock(ValueCallback::class.java) as ValueCallback<Array<Uri>>
        assertFalse(minimalHost.onShowFileChooser(callback, null))
    }
}

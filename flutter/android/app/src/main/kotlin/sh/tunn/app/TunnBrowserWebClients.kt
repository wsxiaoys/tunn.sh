package sh.tunn.app

import android.content.Context
import android.graphics.Bitmap
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.Message
import android.util.Base64
import android.webkit.JsPromptResult
import android.webkit.JsResult
import android.webkit.RenderProcessGoneDetail
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebResourceResponse
import android.webkit.WebView
import android.webkit.WebViewClient
import java.io.ByteArrayOutputStream
import java.util.concurrent.atomic.AtomicBoolean

internal interface TunnBrowserNavigationHost {
    val currentWebView: WebView
    val isDisposed: Boolean

    fun openExternalUri(uri: Uri)
    fun onMainFramePageStarted(url: String?)
    fun onMainFramePageFinished(url: String?)
    fun onVisitedHistoryUpdated(url: String?) {}
    fun onMainFrameLoadError(url: String, code: Long, message: String)
    fun onMainFrameHttpLoadError(url: String, code: Long, message: String) {
        onMainFrameLoadError(url, code, message)
    }
    fun onRenderProcessGone(): Boolean
}

internal interface TunnBrowserChromeHost {
    val isDisposed: Boolean

    fun onProgressChanged(newProgress: Int)
    fun onTitleReceived()
    fun onFaviconReceived(iconDataUrl: String?)
    fun onOpenNewTab(url: String)
    fun openExternalUri(uri: Uri)
    fun onShowFileChooser(
        filePathCallback: ValueCallback<Array<Uri>>?,
        params: WebChromeClient.FileChooserParams?,
    ): Boolean = false
}

internal class TunnBrowserWebViewClient(
    private val host: TunnBrowserNavigationHost,
) : WebViewClient() {

    override fun shouldOverrideUrlLoading(
        view: WebView?,
        request: WebResourceRequest?,
    ): Boolean {
        val uri = request?.url ?: return false
        return when (TunnBrowserPolicies.schemeDecision(uri.scheme)) {
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> false
            BrowserSchemeDecision.OPEN_EXTERNALLY -> {
                host.openExternalUri(uri)
                true
            }
            BrowserSchemeDecision.BLOCK -> true
        }
    }

    override fun onPageStarted(view: WebView?, url: String?, favicon: Bitmap?) {
        host.onMainFramePageStarted(url)
    }

    override fun onPageFinished(view: WebView?, url: String?) {
        host.onMainFramePageFinished(url)
    }

    override fun doUpdateVisitedHistory(view: WebView?, url: String?, isReload: Boolean) {
        host.onVisitedHistoryUpdated(url)
    }

    override fun onReceivedError(
        view: WebView?,
        request: WebResourceRequest?,
        error: WebResourceError?,
    ) {
        if (request?.isForMainFrame != true || error == null) return
        // Forward the raw WebViewClient error code (e.g. ERROR_CONNECT == -6)
        // so Dart's browserLoadErrorHint can match Android codes directly.
        host.onMainFrameLoadError(
            url = request.url?.toString() ?: "",
            code = error.errorCode.toLong(),
            message = error.description?.toString() ?: "Load failed",
        )
    }

    override fun onReceivedHttpError(
        view: WebView?,
        request: WebResourceRequest?,
        errorResponse: WebResourceResponse?,
    ) {
        if (request?.isForMainFrame != true || errorResponse == null) return
        val url = request.url?.toString() ?: ""
        if (!TunnBrowserPolicies.isProxyGatewayHttpError(
                url = url,
                statusCode = errorResponse.statusCode,
                responseHeaders = errorResponse.responseHeaders,
                mimeType = errorResponse.mimeType,
            )
        ) {
            return
        }
        host.onMainFrameHttpLoadError(
            url = url,
            code = ERROR_CONNECT.toLong(),
            message = errorResponse.reasonPhrase?.takeIf { it.isNotBlank() } ?: "Bad Gateway",
        )
    }

    override fun onRenderProcessGone(
        view: WebView?,
        detail: RenderProcessGoneDetail?,
    ): Boolean {
        if (view !== host.currentWebView) return false
        return host.onRenderProcessGone()
    }
}

internal class TunnBrowserWebChromeClient(
    private val host: TunnBrowserChromeHost,
    private val dialogs: TunnBrowserDialogs,
    private val mainHandler: Handler = Handler(Looper.getMainLooper()),
    private val createPopupWebView: (Context) -> WebView = { ctx -> WebView(ctx) },
) : WebChromeClient() {

    private val pendingPopupCleanups = LinkedHashSet<() -> Unit>()

    fun cancelPendingPopups() {
        val snapshot = pendingPopupCleanups.toList()
        pendingPopupCleanups.clear()
        snapshot.forEach { it() }
    }

    override fun onProgressChanged(view: WebView?, newProgress: Int) {
        host.onProgressChanged(newProgress)
    }

    override fun onReceivedTitle(view: WebView?, title: String?) {
        host.onTitleReceived()
    }

    override fun onReceivedIcon(view: WebView?, icon: Bitmap?) {
        if (host.isDisposed) return
        if (icon == null) {
            host.onFaviconReceived(null)
            return
        }
        val out = ByteArrayOutputStream()
        if (icon.compress(Bitmap.CompressFormat.PNG, 100, out)) {
            val b64 = Base64.encodeToString(out.toByteArray(), Base64.NO_WRAP)
            host.onFaviconReceived("data:image/png;base64,$b64")
        }
    }

    override fun onCreateWindow(
        view: WebView?,
        isDialog: Boolean,
        isUserGesture: Boolean,
        resultMsg: Message?,
    ): Boolean {
        if (host.isDisposed) return false
        if (pendingPopupCleanups.size >= MAX_PENDING_POPUPS) return false
        val transport = resultMsg?.obj as? WebView.WebViewTransport ?: return false
        val context = view?.context ?: return false

        val popup = createPopupWebView(context)
        popup.settings?.apply {
            allowFileAccess = false
            allowContentAccess = false
        }

        val cleanedUp = AtomicBoolean(false)
        var timeoutRunnable: Runnable? = null
        lateinit var cleanupPopup: () -> Unit
        cleanupPopup = {
            if (cleanedUp.compareAndSet(false, true)) {
                pendingPopupCleanups.remove(cleanupPopup)
                timeoutRunnable?.let { mainHandler.removeCallbacks(it) }
                timeoutRunnable = null
                TunnBrowserViewPool.teardownWebView(popup)
            }
        }
        pendingPopupCleanups.add(cleanupPopup)

        val timeout = Runnable { cleanupPopup() }
        timeoutRunnable = timeout
        mainHandler.postDelayed(timeout, POPUP_CLEANUP_TIMEOUT_MS)

        popup.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(
                view: WebView?,
                request: WebResourceRequest?,
            ): Boolean {
                if (cleanedUp.get()) return true
                val uri = request?.url
                val urlString = uri?.toString()?.takeIf { it.isNotEmpty() }
                try {
                    if (!host.isDisposed && uri != null && urlString != null) {
                        when (TunnBrowserPolicies.schemeDecision(uri.scheme)) {
                            BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> host.onOpenNewTab(urlString)
                            BrowserSchemeDecision.OPEN_EXTERNALLY -> host.openExternalUri(uri)
                            BrowserSchemeDecision.BLOCK -> Unit
                        }
                    }
                } finally {
                    cleanupPopup()
                }
                return true
            }

            override fun onRenderProcessGone(
                view: WebView?,
                detail: RenderProcessGoneDetail?,
            ): Boolean {
                cleanupPopup()
                return true
            }
        }

        return try {
            transport.webView = popup
            resultMsg.sendToTarget()
            true
        } catch (_: RuntimeException) {
            cleanupPopup()
            false
        }
    }

    companion object {
        private const val POPUP_CLEANUP_TIMEOUT_MS = 10_000L
        internal const val MAX_PENDING_POPUPS = 4
    }

    override fun onJsAlert(
        view: WebView?,
        url: String?,
        message: String?,
        result: JsResult?,
    ): Boolean = dialogs.showJsAlert(url = url, message = message, result = result)

    override fun onJsConfirm(
        view: WebView?,
        url: String?,
        message: String?,
        result: JsResult?,
    ): Boolean = dialogs.showJsConfirm(url = url, message = message, result = result)

    override fun onJsPrompt(
        view: WebView?,
        url: String?,
        message: String?,
        defaultValue: String?,
        result: JsPromptResult?,
    ): Boolean = dialogs.showJsPrompt(
        url = url,
        message = message,
        defaultValue = defaultValue,
        result = result,
    )

    override fun onShowFileChooser(
        webView: WebView?,
        filePathCallback: ValueCallback<Array<Uri>>?,
        fileChooserParams: FileChooserParams?,
    ): Boolean {
        if (host.isDisposed || filePathCallback == null) return false
        return host.onShowFileChooser(filePathCallback, fileChooserParams)
    }
}

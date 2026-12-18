package sh.tunn.app

import android.content.Context
import android.graphics.Bitmap
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.Message
import android.util.Base64
import android.webkit.HttpAuthHandler
import android.webkit.JsPromptResult
import android.webkit.JsResult
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebView
import android.webkit.WebViewClient
import java.io.ByteArrayOutputStream

internal interface TunnBrowserNavigationHost {
    val currentWebView: WebView
    val isDisposed: Boolean
    val proxyHost: String
    val proxyPort: Int
    val proxyUser: String
    val proxyPass: String
    var consecutiveProxyAuthFailures: Int

    fun openExternalUri(uri: Uri)
    fun onMainFramePageStarted(url: String?)
    fun onMainFramePageFinished(url: String?)
    fun onMainFrameLoadError(url: String, code: Long, message: String)
    fun onRenderProcessGone(): Boolean
}

internal interface TunnBrowserChromeHost {
    val isDisposed: Boolean

    fun onProgressChanged(newProgress: Int)
    fun onTitleReceived()
    fun onFaviconReceived(iconDataUrl: String?)
    fun onOpenNewTab(url: String)
    fun openExternalUri(uri: Uri)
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

    override fun onReceivedHttpAuthRequest(
        view: WebView?,
        handler: HttpAuthHandler?,
        hostName: String?,
        realm: String?,
    ) {
        if (handler == null) return
        val shouldProceed = TunnBrowserPolicies.shouldProceedProxyAuth(
            host = hostName,
            realm = realm,
            proxyHost = host.proxyHost,
            proxyPort = host.proxyPort,
            proxyUser = host.proxyUser,
            consecutiveFailures = host.consecutiveProxyAuthFailures,
        )
        if (shouldProceed) {
            host.consecutiveProxyAuthFailures += 1
            handler.proceed(host.proxyUser, host.proxyPass)
        } else {
            handler.cancel()
        }
    }

    override fun onPageStarted(view: WebView?, url: String?, favicon: Bitmap?) {
        host.onMainFramePageStarted(url)
    }

    override fun onPageFinished(view: WebView?, url: String?) {
        host.onMainFramePageFinished(url)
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
        val transport = resultMsg?.obj as? WebView.WebViewTransport ?: return false
        val context = view?.context ?: return false

        val popup = createPopupWebView(context)
        popup.settings?.apply {
            allowFileAccess = false
            allowContentAccess = false
        }

        var cleanedUp = false
        var timeoutRunnable: Runnable? = null
        fun cleanupPopup() {
            if (cleanedUp) return
            cleanedUp = true
            timeoutRunnable?.let { mainHandler.removeCallbacks(it) }
            timeoutRunnable = null
            TunnBrowserViewPool.teardownWebView(popup)
        }

        val timeout = Runnable { cleanupPopup() }
        timeoutRunnable = timeout
        mainHandler.postDelayed(timeout, POPUP_CLEANUP_TIMEOUT_MS)

        popup.webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(
                view: WebView?,
                request: WebResourceRequest?,
            ): Boolean {
                if (cleanedUp) return true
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

        transport.webView = popup
        resultMsg.sendToTarget()
        return true
    }

    private companion object {
        private const val POPUP_CLEANUP_TIMEOUT_MS = 10_000L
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
}

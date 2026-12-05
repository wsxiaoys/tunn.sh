package sh.tunn.conduit

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.Message
import android.util.Base64
import android.view.View
import android.webkit.CookieManager
import android.webkit.HttpAuthHandler
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebStorage
import android.webkit.WebView
import android.webkit.WebViewClient
import androidx.webkit.ProxyConfig
import androidx.webkit.ProxyController
import androidx.webkit.WebViewFeature
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import io.flutter.plugin.common.MethodCall
import io.flutter.plugin.common.MethodChannel
import io.flutter.plugin.common.StandardMessageCodec
import io.flutter.plugin.platform.PlatformView
import io.flutter.plugin.platform.PlatformViewFactory
import java.io.ByteArrayOutputStream
import java.util.concurrent.Executor

object TunnBrowserWebView {
    const val VIEW_TYPE = "sh.tunn/browser_webview"

    fun register(flutterEngine: FlutterEngine) {
        flutterEngine.platformViewsController.registry.registerViewFactory(
            VIEW_TYPE,
            TunnBrowserViewFactory(flutterEngine.dartExecutor.binaryMessenger)
        )
    }
}

private class TunnBrowserViewFactory(
    private val messenger: BinaryMessenger
) : PlatformViewFactory(StandardMessageCodec.INSTANCE) {
    override fun create(context: Context, viewId: Int, args: Any?): PlatformView {
        @Suppress("UNCHECKED_CAST")
        val params = args as? Map<String, Any?> ?: emptyMap()
        return TunnBrowserPlatformView(context, messenger, viewId, params)
    }
}

@SuppressLint("SetJavaScriptEnabled")
private class TunnBrowserPlatformView(
    private val context: Context,
    messenger: BinaryMessenger,
    viewId: Int,
    params: Map<String, Any?>
) : PlatformView, MethodChannel.MethodCallHandler {

    private val mainHandler = Handler(Looper.getMainLooper())
    private val mainExecutor = Executor { runnable -> mainHandler.post(runnable) }
    private val channel = MethodChannel(messenger, "sh.tunn/browser_webview_$viewId")

    private var proxyHost: String = (params["proxyHost"] as? String).orEmpty()
    private var proxyPort: Int = (params["proxyPort"] as? Number)?.toInt() ?: 0
    private var proxyUser: String = (params["proxyUser"] as? String).orEmpty()
    private var proxyPass: String = (params["proxyPass"] as? String).orEmpty()

    private var lastScrollY: Int = 0
    private var chromeCollapsed: Boolean = false
    private var isLoadingPage: Boolean = false
    private var currentProgress: Double = 0.0
    private var activeFindQuery: String? = null
    private var pendingFindResult: MethodChannel.Result? = null
    private var disposed: Boolean = false

    private val webView: WebView = WebView(context).apply {
        settings.javaScriptEnabled = true
        settings.domStorageEnabled = true
        settings.databaseEnabled = true
        settings.setSupportMultipleWindows(true)
        settings.javaScriptCanOpenWindowsAutomatically = true
        settings.builtInZoomControls = true
        settings.displayZoomControls = false
        settings.loadWithOverviewMode = true
        settings.useWideViewPort = true
        settings.mixedContentMode = WebSettings.MIXED_CONTENT_COMPATIBILITY_MODE

        webViewClient = object : WebViewClient() {
            override fun shouldOverrideUrlLoading(
                view: WebView?,
                request: WebResourceRequest?
            ): Boolean {
                val uri = request?.url ?: return false
                val scheme = uri.scheme?.lowercase() ?: return false
                if (scheme == "http" || scheme == "https" || scheme == "about" || scheme == "data") {
                    return false
                }
                // Hand mailto:, tel:, etc. to the system.
                try {
                    val intent = Intent(Intent.ACTION_VIEW, uri).apply {
                        addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                    }
                    context.startActivity(intent)
                } catch (_: Exception) {
                }
                return true
            }

            override fun onReceivedHttpAuthRequest(
                view: WebView?,
                handler: HttpAuthHandler?,
                host: String?,
                realm: String?
            ) {
                if (handler == null) return
                val isLocalProxy = host == proxyHost ||
                    host == "127.0.0.1" ||
                    (proxyHost.isNotEmpty() && host?.startsWith("$proxyHost:") == true) ||
                    host?.startsWith("127.0.0.1:") == true ||
                    realm == "tunn.sh"
                if (isLocalProxy && proxyUser.isNotEmpty()) {
                    handler.proceed(proxyUser, proxyPass)
                } else {
                    handler.cancel()
                }
            }

            override fun onPageStarted(view: WebView?, url: String?, favicon: Bitmap?) {
                isLoadingPage = true
                currentProgress = 0.1
                pushNavigationState()
            }

            override fun onPageFinished(view: WebView?, url: String?) {
                isLoadingPage = false
                currentProgress = 1.0
                pushNavigationState()
            }

            override fun onReceivedError(
                view: WebView?,
                request: WebResourceRequest?,
                error: WebResourceError?
            ) {
                if (request?.isForMainFrame != true || error == null) return
                isLoadingPage = false
                pushNavigationState()
                if (!disposed) {
                    channel.invokeMethod(
                        "onLoadError",
                        mapOf(
                            "url" to (request.url?.toString() ?: ""),
                            "code" to error.errorCode,
                            "message" to (error.description?.toString() ?: "Load failed")
                        )
                    )
                }
            }
        }

        webChromeClient = object : WebChromeClient() {
            override fun onProgressChanged(view: WebView?, newProgress: Int) {
                currentProgress = (newProgress.coerceIn(0, 100)) / 100.0
                isLoadingPage = newProgress < 100
                pushNavigationState()
            }

            override fun onReceivedTitle(view: WebView?, title: String?) {
                pushNavigationState()
            }

            override fun onReceivedIcon(view: WebView?, icon: Bitmap?) {
                if (disposed) return
                if (icon == null) {
                    channel.invokeMethod("onFavicon", mapOf("iconDataUrl" to null))
                    return
                }
                val out = ByteArrayOutputStream()
                if (icon.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                    val b64 = Base64.encodeToString(out.toByteArray(), Base64.NO_WRAP)
                    channel.invokeMethod(
                        "onFavicon",
                        mapOf("iconDataUrl" to "data:image/png;base64,$b64")
                    )
                }
            }

            override fun onCreateWindow(
                view: WebView?,
                isDialog: Boolean,
                isUserGesture: Boolean,
                resultMsg: Message?
            ): Boolean {
                val hit = view?.hitTestResult
                val url = hit?.extra
                if (!url.isNullOrEmpty() && !disposed) {
                    channel.invokeMethod("onOpenNewTab", mapOf("url" to url))
                    return true
                }
                return false
            }
        }

        setFindListener { activeMatchOrdinal, numberOfMatches, isDoneCounting ->
            if (!isDoneCounting) return@setFindListener
            val pending = pendingFindResult ?: return@setFindListener
            pendingFindResult = null
            val active = if (numberOfMatches > 0) activeMatchOrdinal + 1 else 0
            pending.success(
                mapOf(
                    "activeMatch" to active,
                    "totalMatches" to numberOfMatches
                )
            )
        }

        setOnScrollChangeListener { _, _, scrollY, _, _ ->
            val dy = scrollY - lastScrollY
            lastScrollY = scrollY
            val nextCollapsed = when {
                scrollY <= 16 -> false
                dy > 24 -> true
                dy < -16 -> false
                else -> chromeCollapsed
            }
            if (nextCollapsed != chromeCollapsed) {
                chromeCollapsed = nextCollapsed
                if (!disposed) {
                    channel.invokeMethod(
                        "onChromeCollapsed",
                        mapOf("collapsed" to chromeCollapsed)
                    )
                }
            }
        }
    }

    init {
        channel.setMethodCallHandler(this)
        val initialUrl = params["initialUrl"] as? String
        applyProxy {
            if (!disposed && !initialUrl.isNullOrEmpty()) {
                webView.loadUrl(initialUrl)
            }
        }
    }

    private fun applyProxy(onDone: (() -> Unit)? = null) {
        if (proxyHost.isEmpty() || proxyPort <= 0 ||
            !WebViewFeature.isFeatureSupported(WebViewFeature.PROXY_OVERRIDE)
        ) {
            onDone?.invoke()
            return
        }
        val config = ProxyConfig.Builder()
            .addProxyRule("http://$proxyHost:$proxyPort")
            .removeImplicitRules()
            .build()
        ProxyController.getInstance().setProxyOverride(
            config,
            mainExecutor,
            Runnable { onDone?.invoke() }
        )
    }

    private fun pushNavigationState() {
        if (disposed) return
        channel.invokeMethod(
            "onNavigationState",
            mapOf(
                "url" to (webView.url ?: ""),
                "title" to (webView.title ?: ""),
                "canGoBack" to webView.canGoBack(),
                "canGoForward" to webView.canGoForward(),
                "isLoading" to isLoadingPage,
                "progress" to currentProgress
            )
        )
    }

    override fun onMethodCall(call: MethodCall, result: MethodChannel.Result) {
        when (call.method) {
            "loadUrl" -> {
                val url = call.argument<String>("url")
                if (!url.isNullOrEmpty()) {
                    webView.loadUrl(url)
                }
                result.success(null)
            }
            "goBack" -> {
                if (webView.canGoBack()) webView.goBack()
                result.success(null)
            }
            "goForward" -> {
                if (webView.canGoForward()) webView.goForward()
                result.success(null)
            }
            "reload" -> {
                webView.reload()
                result.success(null)
            }
            "stopLoading" -> {
                webView.stopLoading()
                result.success(null)
            }
            "findInPage" -> {
                val query = call.argument<String>("query").orEmpty()
                val forward = call.argument<Boolean>("forward") ?: true
                if (query.isEmpty()) {
                    activeFindQuery = null
                    webView.clearMatches()
                    result.success(mapOf("activeMatch" to 0, "totalMatches" to 0))
                    return
                }
                pendingFindResult?.success(mapOf("activeMatch" to 0, "totalMatches" to 0))
                pendingFindResult = result
                if (query != activeFindQuery) {
                    activeFindQuery = query
                    webView.findAllAsync(query)
                } else {
                    webView.findNext(forward)
                }
            }
            "clearFindInPage" -> {
                activeFindQuery = null
                pendingFindResult = null
                webView.clearMatches()
                result.success(null)
            }
            "setPageZoom" -> {
                val zoom = (call.argument<Number>("zoom")?.toDouble() ?: 1.0).coerceIn(0.5, 3.0)
                webView.settings.textZoom = (zoom * 100.0).toInt()
                result.success(null)
            }
            "clearSiteData" -> {
                CookieManager.getInstance().removeAllCookies(null)
                CookieManager.getInstance().flush()
                WebStorage.getInstance().deleteAllData()
                webView.clearCache(true)
                result.success(null)
            }
            "updateProxy" -> {
                proxyHost = call.argument<String>("proxyHost").orEmpty()
                proxyPort = call.argument<Number>("proxyPort")?.toInt() ?: 0
                proxyUser = call.argument<String>("proxyUser").orEmpty()
                proxyPass = call.argument<String>("proxyPass").orEmpty()
                applyProxy { result.success(null) }
            }
            else -> result.notImplemented()
        }
    }

    override fun getView(): View = webView

    override fun dispose() {
        disposed = true
        pendingFindResult = null
        channel.setMethodCallHandler(null)
        webView.stopLoading()
        webView.destroy()
    }
}

package sh.tunn.app

import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.Canvas
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.Message
import android.os.SystemClock
import android.util.Base64
import android.view.View
import android.view.ViewGroup
import android.webkit.CookieManager
import android.webkit.HttpAuthHandler
import android.webkit.JsPromptResult
import android.webkit.JsResult
import android.webkit.RenderProcessGoneDetail
import android.webkit.WebChromeClient
import android.webkit.WebResourceError
import android.webkit.WebResourceRequest
import android.webkit.WebSettings
import android.webkit.WebStorage
import android.webkit.WebView
import android.webkit.WebViewClient
import android.widget.EditText
import android.widget.FrameLayout
import androidx.swiperefreshlayout.widget.SwipeRefreshLayout
import androidx.webkit.ProxyConfig
import androidx.webkit.ProxyController
import androidx.webkit.WebViewFeature
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import io.flutter.plugin.common.StandardMessageCodec
import io.flutter.plugin.platform.PlatformView
import io.flutter.plugin.platform.PlatformViewFactory
import java.io.ByteArrayOutputStream
import java.util.concurrent.Executor
import java.util.concurrent.atomic.AtomicBoolean
import kotlin.coroutines.resume
import kotlinx.coroutines.CancellableContinuation
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.cancel
import kotlinx.coroutines.launch
import kotlinx.coroutines.suspendCancellableCoroutine
import kotlinx.coroutines.withContext
import org.json.JSONTokener

internal enum class BrowserSchemeDecision {
    ALLOW_IN_WEBVIEW,
    OPEN_EXTERNALLY,
    BLOCK,
}

object TunnBrowserWebView {
    const val VIEW_TYPE = "sh.tunn/browser_webview"

    private val ALLOWED_IN_WEBVIEW_SCHEMES =
        setOf("http", "https", "about", "data", "blob", "javascript")
    private val ALLOWED_EXTERNAL_SCHEMES = setOf("mailto", "tel", "sms")

    internal fun schemeDecision(scheme: String?): BrowserSchemeDecision {
        val normalized = scheme?.lowercase(java.util.Locale.ROOT) ?: return BrowserSchemeDecision.ALLOW_IN_WEBVIEW
        return when (normalized) {
            in ALLOWED_IN_WEBVIEW_SCHEMES -> BrowserSchemeDecision.ALLOW_IN_WEBVIEW
            in ALLOWED_EXTERNAL_SCHEMES -> BrowserSchemeDecision.OPEN_EXTERNALLY
            else -> BrowserSchemeDecision.BLOCK
        }
    }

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
    private val messenger: BinaryMessenger,
    private val viewId: Int,
    params: Map<String, Any?>
) : PlatformView, TunnBrowserHostApi {

    private val mainHandler = Handler(Looper.getMainLooper())
    private val mainExecutor = Executor { runnable -> mainHandler.post(runnable) }
    private val bridgeScope = CoroutineScope(SupervisorJob() + Dispatchers.Main)
    private val flutterApi = TunnBrowserFlutterApi(
        binaryMessenger = messenger,
        messageChannelSuffix = "$viewId",
    )

    private var proxyHost: String = (params["proxyHost"] as? String).orEmpty()
    private var proxyPort: Int = (params["proxyPort"] as? Number)?.toInt() ?: 0
    private var proxyUser: String = (params["proxyUser"] as? String).orEmpty()
    private var proxyPass: String = (params["proxyPass"] as? String).orEmpty()

    private var lastScrollY: Int = 0
    private var chromeCollapsed: Boolean = false
    private var isLoadingPage: Boolean = false
    private var currentProgress: Double = 0.0
    private var mainFrameLoadFailed: Boolean = false
    private var activeFindQuery: String? = null
    private var pendingFindCallback: ((Result<BridgeBrowserFindResult>) -> Unit)? = null
    private val pendingEvalContinuations = mutableSetOf<CancellableContinuation<String?>>()
    private var pageZoom: Double = 1.0
    private var disposed: Boolean = false

    private var proxyReady: Boolean = false
    private var proxyGeneration: Int = 0
    private var pendingLoadUrl: String? =
        (params["initialUrl"] as? String)?.takeIf { it.isNotEmpty() }

    private var consecutiveProxyAuthFailures: Int = 0
    private var consecutiveRenderReloads: Int = 0
    private var lastRenderReloadElapsedMs: Long = 0L
    private var activeDialog: AlertDialog? = null

    private var webView: WebView = createWebView()

    private val swipeRefreshLayout: SwipeRefreshLayout = SwipeRefreshLayout(context).apply {
        addView(
            webView,
            ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            )
        )
        setOnChildScrollUpCallback { _, _ -> webView.canScrollVertically(-1) }
        setOnRefreshListener {
            // End the native spinner immediately so Flutter's top progress bar
            // remains the single loading indicator (matching iOS UIRefreshControl).
            isRefreshing = false
            if (!disposed) {
                webView.reload()
            }
        }
    }

    init {
        TunnBrowserHostApi.setUp(messenger, this, messageChannelSuffix = "$viewId")
        applyProxy()
    }

    private fun createWebView(): WebView {
        return WebView(context).apply {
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
            settings.textZoom = (pageZoom * 100.0).toInt()

            webViewClient = object : WebViewClient() {
                override fun shouldOverrideUrlLoading(
                    view: WebView?,
                    request: WebResourceRequest?
                ): Boolean {
                    val uri = request?.url ?: return false
                    return when (TunnBrowserWebView.schemeDecision(uri.scheme)) {
                        BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> false
                        BrowserSchemeDecision.OPEN_EXTERNALLY -> {
                            try {
                                val intent = Intent(Intent.ACTION_VIEW, uri).apply {
                                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                                }
                                context.startActivity(intent)
                            } catch (_: Exception) {
                            }
                            true
                        }
                        BrowserSchemeDecision.BLOCK -> true
                    }
                }

                override fun onReceivedHttpAuthRequest(
                    view: WebView?,
                    handler: HttpAuthHandler?,
                    host: String?,
                    realm: String?
                ) {
                    if (handler == null) return
                    val isLocalProxyHost = proxyHost.isNotEmpty() && (
                        host == proxyHost ||
                            (proxyPort > 0 && host == "$proxyHost:$proxyPort")
                        )
                    val isLocalProxy = isLocalProxyHost && realm == "tunn.sh"
                    if (isLocalProxy &&
                        proxyUser.isNotEmpty() &&
                        consecutiveProxyAuthFailures < MAX_CONSECUTIVE_PROXY_AUTH_FAILURES
                    ) {
                        consecutiveProxyAuthFailures += 1
                        handler.proceed(proxyUser, proxyPass)
                    } else {
                        handler.cancel()
                    }
                }

                override fun onPageStarted(view: WebView?, url: String?, favicon: Bitmap?) {
                    mainFrameLoadFailed = false
                    consecutiveProxyAuthFailures = 0
                    isLoadingPage = true
                    currentProgress = 0.1
                    emitFavicon(null)
                    pushNavigationState()
                }

                override fun onPageFinished(view: WebView?, url: String?) {
                    isLoadingPage = false
                    currentProgress = 1.0
                    swipeRefreshLayout.isRefreshing = false
                    consecutiveProxyAuthFailures = 0
                    if (!mainFrameLoadFailed) {
                        consecutiveRenderReloads = 0
                        pushNavigationState()
                    }
                }

                override fun onReceivedError(
                    view: WebView?,
                    request: WebResourceRequest?,
                    error: WebResourceError?
                ) {
                    if (request?.isForMainFrame != true || error == null) return
                    mainFrameLoadFailed = true
                    isLoadingPage = false
                    swipeRefreshLayout.isRefreshing = false
                    pushNavigationState()
                    if (!disposed) {
                        val payload = BridgeBrowserLoadError(
                            url = request.url?.toString() ?: "",
                            code = error.errorCode.toLong(),
                            message = error.description?.toString() ?: "Load failed",
                        )
                        bridgeScope.launch {
                            runCatching { flutterApi.onLoadError(payload) }
                        }
                    }
                }

                override fun onRenderProcessGone(
                    view: WebView?,
                    detail: RenderProcessGoneDetail?
                ): Boolean {
                    if (view !== webView) return false
                    return recoverFromRenderProcessGone()
                }
            }

            webChromeClient = object : WebChromeClient() {
                override fun onProgressChanged(view: WebView?, newProgress: Int) {
                    currentProgress = (newProgress.coerceIn(0, 100)) / 100.0
                    isLoadingPage = newProgress < 100
                    if (!mainFrameLoadFailed) {
                        pushNavigationState()
                    }
                }

                override fun onReceivedTitle(view: WebView?, title: String?) {
                    if (!mainFrameLoadFailed) {
                        pushNavigationState()
                    }
                }

                override fun onReceivedIcon(view: WebView?, icon: Bitmap?) {
                    if (disposed) return
                    if (icon == null) {
                        emitFavicon(null)
                        return
                    }
                    val out = ByteArrayOutputStream()
                    if (icon.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                        val b64 = Base64.encodeToString(out.toByteArray(), Base64.NO_WRAP)
                        emitFavicon("data:image/png;base64,$b64")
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
                        emitOpenNewTab(url)
                        return true
                    }
                    return false
                }

                override fun onJsAlert(
                    view: WebView?,
                    url: String?,
                    message: String?,
                    result: JsResult?
                ): Boolean {
                    if (result == null) return false
                    return showJsDialog(
                        url = url,
                        message = message,
                        defaultValue = Unit,
                        onResolve = { result.confirm() },
                    ) { _, builder, resolveOnce ->
                        builder.setPositiveButton("OK") { _, _ -> resolveOnce(Unit) }
                    }
                }

                override fun onJsConfirm(
                    view: WebView?,
                    url: String?,
                    message: String?,
                    result: JsResult?
                ): Boolean {
                    if (result == null) return false
                    return showJsDialog(
                        url = url,
                        message = message,
                        defaultValue = false,
                        onResolve = { confirmed ->
                            if (confirmed) result.confirm() else result.cancel()
                        },
                    ) { _, builder, resolveOnce ->
                        builder
                            .setNegativeButton("Cancel") { _, _ -> resolveOnce(false) }
                            .setPositiveButton("OK") { _, _ -> resolveOnce(true) }
                    }
                }

                override fun onJsPrompt(
                    view: WebView?,
                    url: String?,
                    message: String?,
                    defaultValue: String?,
                    result: JsPromptResult?
                ): Boolean {
                    if (result == null) return false
                    return showJsDialog<String?>(
                        url = url,
                        message = message,
                        defaultValue = null,
                        onResolve = { value ->
                            if (value != null) result.confirm(value) else result.cancel()
                        },
                    ) { activity, builder, resolveOnce ->
                        val input = EditText(activity).apply {
                            setText(defaultValue.orEmpty())
                            setSelection(text.length)
                        }
                        val horizontalPad = (20 * activity.resources.displayMetrics.density).toInt()
                        val container = FrameLayout(activity).apply {
                            setPadding(horizontalPad, 0, horizontalPad, 0)
                            addView(
                                input,
                                FrameLayout.LayoutParams(
                                    ViewGroup.LayoutParams.MATCH_PARENT,
                                    ViewGroup.LayoutParams.WRAP_CONTENT,
                                )
                            )
                        }
                        builder
                            .setView(container)
                            .setNegativeButton("Cancel") { _, _ -> resolveOnce(null) }
                            .setPositiveButton("OK") { _, _ -> resolveOnce(input.text.toString()) }
                    }
                }
            }

            setOnLongClickListener { view ->
                val wv = view as? WebView ?: return@setOnLongClickListener false
                val hit = wv.hitTestResult
                when (hit.type) {
                    WebView.HitTestResult.SRC_ANCHOR_TYPE -> {
                        val url = hit.extra?.takeIf { it.isNotEmpty() }
                            ?: return@setOnLongClickListener false
                        showLinkContextMenu(url)
                    }
                    WebView.HitTestResult.SRC_IMAGE_ANCHOR_TYPE -> {
                        val fallbackUrl = hit.extra?.takeIf { it.isNotEmpty() }
                        val hrefHandler = Handler(Looper.getMainLooper()) { msg ->
                            val url = msg.data?.getString("url")?.takeIf { it.isNotEmpty() }
                                ?: fallbackUrl
                            if (!url.isNullOrEmpty() && !disposed) {
                                showLinkContextMenu(url)
                            }
                            true
                        }
                        wv.requestFocusNodeHref(hrefHandler.obtainMessage())
                        true
                    }
                    else -> false
                }
            }

            setFindListener { activeMatchOrdinal, numberOfMatches, isDoneCounting ->
                if (!isDoneCounting) return@setFindListener
                val active = if (numberOfMatches > 0) activeMatchOrdinal + 1 else 0
                completePendingFind(active, numberOfMatches)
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
                        val collapsed = chromeCollapsed
                        bridgeScope.launch {
                            runCatching { flutterApi.onChromeCollapsed(collapsed) }
                        }
                    }
                }
            }
        }
    }

    private fun completePendingFind(active: Int = 0, total: Int = 0) {
        val pending = pendingFindCallback ?: return
        pendingFindCallback = null
        pending(
            Result.success(
                BridgeBrowserFindResult(
                    activeMatch = active.toLong(),
                    totalMatches = total.toLong(),
                )
            )
        )
    }

    private fun completePendingEvals() {
        val pending = synchronized(pendingEvalContinuations) {
            val copy = pendingEvalContinuations.toList()
            pendingEvalContinuations.clear()
            copy
        }
        for (continuation in pending) {
            if (continuation.isActive) {
                continuation.resume(null)
            }
        }
    }

    /**
     * Rebuilds the crashed WebView inside [swipeRefreshLayout] so Android does
     * not kill the host process on WebView renderer termination (API 26+), and
     * reloads the previous URL up to [MAX_CONSECUTIVE_RENDER_RELOADS] times
     * within [RENDER_RELOAD_WINDOW_MS] (matching iOS `webViewWebContentProcessDidTerminate`).
     */
    private fun recoverFromRenderProcessGone(): Boolean {
        val crashed = webView
        val lastUrl = crashed.url
        swipeRefreshLayout.removeView(crashed)
        runCatching { crashed.destroy() }
        swipeRefreshLayout.isRefreshing = false
        isLoadingPage = false
        activeDialog?.dismiss()
        activeDialog = null
        activeFindQuery = null
        completePendingFind()
        completePendingEvals()
        lastScrollY = 0
        chromeCollapsed = false
        mainFrameLoadFailed = false
        consecutiveProxyAuthFailures = 0

        if (disposed) return true

        val fresh = createWebView()
        webView = fresh
        swipeRefreshLayout.addView(
            fresh,
            ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            )
        )

        if (!lastUrl.isNullOrEmpty()) {
            val now = SystemClock.elapsedRealtime()
            val cooledDown =
                lastRenderReloadElapsedMs == 0L ||
                    (now - lastRenderReloadElapsedMs) > RENDER_RELOAD_WINDOW_MS
            if (cooledDown) {
                consecutiveRenderReloads = 0
            }
            if (consecutiveRenderReloads < MAX_CONSECUTIVE_RENDER_RELOADS) {
                consecutiveRenderReloads += 1
                lastRenderReloadElapsedMs = now
                proxyReady = false
                pendingLoadUrl = lastUrl
                applyProxy()
            }
        }
        pushNavigationState()
        return true
    }

    private fun showLinkContextMenu(url: String): Boolean {
        val activity = resolveActivity() ?: return false
        val items = arrayOf("Open in New Tab", "Copy Link")
        val dialog = AlertDialog.Builder(activity)
            .setTitle(url)
            .setItems(items) { _, which ->
                if (disposed) return@setItems
                when (which) {
                    0 -> emitOpenNewTab(url)
                    1 -> {
                        val cm = context.getSystemService(Context.CLIPBOARD_SERVICE) as? ClipboardManager
                        cm?.setPrimaryClip(ClipData.newPlainText("URL", url))
                    }
                }
            }
            .create()
        dialog.setOnDismissListener {
            if (activeDialog === dialog) activeDialog = null
        }
        showDialog(dialog)
        return true
    }

    private fun <T> showJsDialog(
        url: String?,
        message: String?,
        defaultValue: T,
        onResolve: (T) -> Unit,
        configure: (
            activity: Activity,
            builder: AlertDialog.Builder,
            resolveOnce: (T) -> Unit,
        ) -> Unit,
    ): Boolean {
        val resolved = AtomicBoolean(false)
        val resolveOnce: (T) -> Unit = { value ->
            if (resolved.compareAndSet(false, true)) {
                onResolve(value)
            }
        }
        if (disposed) {
            resolveOnce(defaultValue)
            return true
        }
        val activity = resolveActivity() ?: run {
            resolveOnce(defaultValue)
            return true
        }
        val builder = AlertDialog.Builder(activity)
            .setTitle(dialogTitleForUrl(url))
            .setMessage(message.orEmpty())
            .setOnCancelListener { resolveOnce(defaultValue) }
        configure(activity, builder, resolveOnce)
        val dialog = builder.create()
        dialog.setOnDismissListener {
            if (activeDialog === dialog) activeDialog = null
            resolveOnce(defaultValue)
        }
        showDialog(dialog)
        return true
    }

    private fun showDialog(dialog: AlertDialog) {
        if (disposed) return
        activeDialog?.dismiss()
        activeDialog = dialog
        dialog.show()
    }

    private fun resolveActivity(): Activity? {
        var cur: Context? = context
        while (cur is ContextWrapper) {
            if (cur is Activity) {
                if (cur.isFinishing) return null
                if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.JELLY_BEAN_MR1 && cur.isDestroyed) {
                    return null
                }
                return cur
            }
            cur = cur.baseContext
        }
        return null
    }

    private fun dialogTitleForUrl(url: String?): String {
        val host = url?.let { runCatching { Uri.parse(it).host }.getOrNull() }
        return if (!host.isNullOrEmpty()) host else "Page"
    }

    private fun applyProxy(onDone: (() -> Unit)? = null) {
        val generation = ++proxyGeneration
        val complete = {
            if (generation == proxyGeneration) {
                proxyReady = true
                val queuedUrl = pendingLoadUrl
                if (!disposed && !queuedUrl.isNullOrEmpty()) {
                    pendingLoadUrl = null
                    webView.loadUrl(queuedUrl)
                }
            }
            onDone?.invoke()
        }
        if (proxyHost.isEmpty() || proxyPort <= 0 ||
            !WebViewFeature.isFeatureSupported(WebViewFeature.PROXY_OVERRIDE)
        ) {
            complete()
            return
        }
        val config = ProxyConfig.Builder()
            .addProxyRule("http://$proxyHost:$proxyPort")
            .removeImplicitRules()
            .build()
        ProxyController.getInstance().setProxyOverride(
            config,
            mainExecutor,
            Runnable { complete() }
        )
    }

    private fun emitFavicon(iconDataUrl: String?) {
        if (disposed) return
        bridgeScope.launch {
            runCatching { flutterApi.onFavicon(iconDataUrl) }
        }
    }

    private fun emitOpenNewTab(url: String) {
        if (disposed) return
        bridgeScope.launch {
            runCatching { flutterApi.onOpenNewTab(url) }
        }
    }

    private fun pushNavigationState() {
        if (disposed) return
        val state = BridgeBrowserNavigationState(
            url = webView.url ?: "",
            title = webView.title ?: "",
            canGoBack = webView.canGoBack(),
            canGoForward = webView.canGoForward(),
            isLoading = isLoadingPage,
            progress = currentProgress,
        )
        bridgeScope.launch {
            runCatching { flutterApi.onNavigationState(state) }
        }
    }

    // MARK: - TunnBrowserHostApi

    override fun loadUrl(url: String) {
        if (disposed || url.isEmpty()) return
        if (!proxyReady) {
            pendingLoadUrl = url
        } else {
            webView.loadUrl(url)
        }
    }

    override fun goBack() {
        if (disposed) return
        if (webView.canGoBack()) webView.goBack()
    }

    override fun goForward() {
        if (disposed) return
        if (webView.canGoForward()) webView.goForward()
    }

    override fun reload() {
        if (disposed) return
        webView.reload()
    }

    override fun stopLoading() {
        if (disposed) return
        webView.stopLoading()
        swipeRefreshLayout.isRefreshing = false
    }

    override suspend fun findInPage(query: String, forward: Boolean): BridgeBrowserFindResult {
        if (disposed) {
            return BridgeBrowserFindResult(activeMatch = 0L, totalMatches = 0L)
        }
        if (query.isEmpty()) {
            activeFindQuery = null
            completePendingFind()
            webView.clearMatches()
            return BridgeBrowserFindResult(activeMatch = 0L, totalMatches = 0L)
        }
        completePendingFind()
        return suspendCancellableCoroutine { continuation ->
            val callback: (Result<BridgeBrowserFindResult>) -> Unit = { res ->
                if (continuation.isActive) {
                    continuation.resumeWith(res)
                }
            }
            pendingFindCallback = callback
            continuation.invokeOnCancellation {
                if (pendingFindCallback === callback) {
                    pendingFindCallback = null
                }
            }
            if (query != activeFindQuery) {
                activeFindQuery = query
                webView.findAllAsync(query)
            } else {
                webView.findNext(forward)
            }
        }
    }

    override suspend fun clearFindInPage() {
        if (disposed) return
        activeFindQuery = null
        completePendingFind()
        webView.clearMatches()
    }

    override fun setPageZoom(zoom: Double) {
        if (disposed) return
        pageZoom = zoom.coerceIn(0.5, 3.0)
        webView.settings.textZoom = (pageZoom * 100.0).toInt()
    }

    override suspend fun clearSiteData() {
        if (disposed) return
        CookieManager.getInstance().removeAllCookies(null)
        CookieManager.getInstance().flush()
        WebStorage.getInstance().deleteAllData()
        webView.clearCache(true)
    }

    override suspend fun updateProxy(proxy: BridgeBrowserProxyConfig) {
        if (disposed) return
        proxyHost = proxy.host
        proxyPort = proxy.port.toInt()
        proxyUser = proxy.user
        proxyPass = proxy.password
        consecutiveProxyAuthFailures = 0
        proxyReady = false
        suspendCancellableCoroutine { continuation ->
            applyProxy {
                if (continuation.isActive) {
                    continuation.resume(Unit)
                }
            }
        }
    }

    override suspend fun evaluateJavaScript(script: String): String? {
        if (disposed) return null
        return suspendCancellableCoroutine { continuation ->
            synchronized(pendingEvalContinuations) {
                if (disposed) {
                    if (continuation.isActive) {
                        continuation.resume(null)
                    }
                    return@suspendCancellableCoroutine
                }
                pendingEvalContinuations.add(continuation)
            }
            continuation.invokeOnCancellation {
                synchronized(pendingEvalContinuations) {
                    pendingEvalContinuations.remove(continuation)
                }
            }
            val resumeOnce: (String?) -> Unit = { value ->
                synchronized(pendingEvalContinuations) {
                    pendingEvalContinuations.remove(continuation)
                }
                if (continuation.isActive) {
                    continuation.resume(value)
                }
            }
            val runEval = {
                if (disposed) {
                    resumeOnce(null)
                } else {
                    try {
                        webView.evaluateJavascript(script) { raw ->
                            val decoded = when {
                                raw == null || raw == "null" -> null
                                raw.startsWith("\"") && raw.endsWith("\"") ->
                                    runCatching { JSONTokener(raw).nextValue()?.toString() }
                                        .getOrDefault(raw)
                                else -> raw
                            }
                            resumeOnce(decoded)
                        }
                    } catch (_: Throwable) {
                        resumeOnce(null)
                    }
                }
            }
            if (Looper.myLooper() == Looper.getMainLooper()) {
                runEval()
            } else {
                mainHandler.post(runEval)
            }
        }
    }

    override suspend fun takeSnapshot(): ByteArray? {
        if (disposed) return null
        val width = webView.width
        val height = webView.height
        if (width <= 0 || height <= 0) return null
        val captured = try {
            Bitmap.createBitmap(width, height, Bitmap.Config.ARGB_8888).also { bmp ->
                val canvas = Canvas(bmp)
                canvas.translate(-webView.scrollX.toFloat(), -webView.scrollY.toFloat())
                webView.draw(canvas)
            }
        } catch (_: Throwable) {
            return null
        }
        return try {
            withContext(Dispatchers.Default) {
                val out = ByteArrayOutputStream()
                if (captured.compress(Bitmap.CompressFormat.PNG, 100, out)) {
                    out.toByteArray()
                } else {
                    null
                }
            }
        } catch (_: Throwable) {
            null
        } finally {
            captured.recycle()
        }
    }

    override fun getView(): View = swipeRefreshLayout

    override fun dispose() {
        disposed = true
        pendingLoadUrl = null
        completePendingFind()
        completePendingEvals()
        activeDialog?.dismiss()
        activeDialog = null
        bridgeScope.cancel()
        TunnBrowserHostApi.setUp(messenger, null, messageChannelSuffix = "$viewId")
        swipeRefreshLayout.removeAllViews()
        webView.stopLoading()
        webView.destroy()
    }

    companion object {
        private const val MAX_CONSECUTIVE_PROXY_AUTH_FAILURES = 2
        private const val MAX_CONSECUTIVE_RENDER_RELOADS = 2
        private const val RENDER_RELOAD_WINDOW_MS = 30_000L
    }
}

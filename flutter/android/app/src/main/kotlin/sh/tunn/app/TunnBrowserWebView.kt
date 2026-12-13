package sh.tunn.app

import android.annotation.SuppressLint
import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.ContextWrapper
import android.content.Intent
import android.content.MutableContextWrapper
import android.graphics.Bitmap
import android.graphics.Canvas
import android.net.Uri
import android.os.Build
import android.os.Handler
import android.os.Looper
import android.os.Message
import android.os.SystemClock
import android.util.Base64
import android.util.Log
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

internal enum class PooledReuse {
    REUSE_AS_IS,
    REUSE_AND_LOAD,
    RECREATE,
}

internal fun pooledReuseDecision(
    hasLoadedOnce: Boolean,
    hasCommittedUrl: Boolean,
    targetUrl: String?,
): PooledReuse = when {
    hasLoadedOnce && hasCommittedUrl -> PooledReuse.REUSE_AS_IS
    !targetUrl.isNullOrEmpty() -> PooledReuse.REUSE_AND_LOAD
    else -> PooledReuse.RECREATE
}

/**
 * One greppable line per pool transition so the pool's contract is observable
 * from logcat (`adb logcat -s TunnPool`). Transition narration only — the
 * tabId, the transition and the URL — no page content and no credentials.
 */
private const val POOL_LOG_TAG = "TunnPool"

private fun poolLog(message: String) = Log.i(POOL_LOG_TAG, message)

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
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        TunnBrowserViewPool.attach(messenger)
        TunnBrowserViewPoolHostApi.setUp(messenger, TunnBrowserViewPool)
        flutterEngine.platformViewsController.registry.registerViewFactory(
            VIEW_TYPE,
            TunnBrowserViewFactory(messenger)
        )
    }
}

/** One pooled Dev Preview [WebView], keyed by the tab's stable `tabId`. */
private class PooledEntry(
    val tabId: String,
    var webView: WebView,
    var lastUrl: String? = null,
    var hasLoadedOnce: Boolean = false,
    var dead: Boolean = false,
    var released: Boolean = false,
    var owner: TunnBrowserPlatformView? = null,
)

/** What the pool hands a newly created platform view: a reused or fresh view. */
private class PooledAcquire(
    val entry: PooledEntry,
    val reused: Boolean,
    val loadUrl: String?,
)

/**
 * Process-wide keep-alive pool of parked [WebView] instances for Dev Preview
 * tabs, keyed by the stable `tabId` forwarded in `creationParams["tabId"]`.
 *
 * The pool enforces no cap and keeps no LRU order of its own: Dart owns the
 * 15-view cap and eviction policy and calls [releaseView] / [releaseAllViews]
 * over the default (unsuffixed) [TunnBrowserViewPoolHostApi] channel to
 * execute destroys.
 */
private object TunnBrowserViewPool : TunnBrowserViewPoolHostApi {
    private val entries = LinkedHashMap<String, PooledEntry>()
    private var flutterApi: TunnBrowserViewPoolFlutterApi? = null
    private val poolScope = CoroutineScope(SupervisorJob() + Dispatchers.Main)

    fun attach(messenger: BinaryMessenger) {
        flutterApi = TunnBrowserViewPoolFlutterApi(binaryMessenger = messenger)
    }

    /**
     * Hands [owner] the web view for [tabId]: the parked one when a live entry
     * exists (zero-reload re-attach), a freshly created one when the parked
     * entry's renderer died, or a brand-new entry when [tabId] is unknown.
     */
    fun acquire(
        tabId: String,
        context: Context,
        owner: TunnBrowserPlatformView,
        initialUrl: String?,
        createWebView: () -> WebView,
    ): PooledAcquire {
        val existing = entries[tabId]
        if (existing != null) {
            val previousOwner = existing.owner
            if (previousOwner != null && previousOwner !== owner) {
                previousOwner.detachForHandoff()
            }
            if (existing.dead) {
                teardownWebView(existing.webView)
                val fresh = createWebView()
                existing.webView = fresh
                existing.dead = false
                existing.hasLoadedOnce = false
                existing.released = false
                existing.owner = owner
                val targetUrl = initialUrl?.takeIf { it.isNotEmpty() }
                    ?: existing.lastUrl?.takeIf { it.isNotEmpty() }
                if (!targetUrl.isNullOrEmpty()) {
                    existing.lastUrl = targetUrl
                }
                poolLog("recreate tabId=$tabId reason=parked-renderer-dead")
                return PooledAcquire(entry = existing, reused = false, loadUrl = targetUrl)
            }
            val targetUrl = initialUrl?.takeIf { it.isNotEmpty() }
                ?: existing.lastUrl?.takeIf { it.isNotEmpty() }
            // Guard against the async ProxyController.setProxyOverride window:
            // if the previous view was parked or handed off before applyProxy()
            // issued the initial load (or before a page committed), never hand
            // back a blank WebView as-is.
            when (
                pooledReuseDecision(
                    hasLoadedOnce = existing.hasLoadedOnce,
                    hasCommittedUrl = existing.webView.url?.isNotEmpty() == true,
                    targetUrl = targetUrl,
                )
            ) {
                PooledReuse.REUSE_AS_IS -> {
                    (existing.webView.parent as? ViewGroup)?.removeView(existing.webView)
                    (existing.webView.context as? MutableContextWrapper)?.baseContext = context
                    existing.owner = owner
                    poolLog("reuseAsIs tabId=$tabId (zero reload)")
                    return PooledAcquire(entry = existing, reused = true, loadUrl = null)
                }
                PooledReuse.REUSE_AND_LOAD -> {
                    (existing.webView.parent as? ViewGroup)?.removeView(existing.webView)
                    (existing.webView.context as? MutableContextWrapper)?.baseContext = context
                    existing.owner = owner
                    existing.hasLoadedOnce = false
                    existing.lastUrl = targetUrl
                    poolLog("reuseAndLoad tabId=$tabId url=$targetUrl")
                    return PooledAcquire(entry = existing, reused = false, loadUrl = targetUrl)
                }
                PooledReuse.RECREATE -> {
                    teardownWebView(existing.webView)
                    val fresh = createWebView()
                    existing.webView = fresh
                    existing.dead = false
                    existing.released = false
                    existing.hasLoadedOnce = false
                    existing.owner = owner
                    poolLog("recreate tabId=$tabId reason=no-committed-page")
                    return PooledAcquire(entry = existing, reused = false, loadUrl = null)
                }
            }
        }

        val fresh = createWebView()
        val entry = PooledEntry(
            tabId = tabId,
            webView = fresh,
            lastUrl = initialUrl,
            owner = owner,
        )
        entries[tabId] = entry
        poolLog("acquire tabId=$tabId fresh=true loadUrl=$initialUrl")
        return PooledAcquire(entry = entry, reused = false, loadUrl = initialUrl)
    }

    fun park(entry: PooledEntry, owner: TunnBrowserPlatformView) {
        (entry.webView.parent as? ViewGroup)?.removeView(entry.webView)
        val currentUrl = entry.webView.url?.takeIf { it.isNotEmpty() }
        if (currentUrl != null) {
            entry.lastUrl = currentUrl
        }
        if (entry.owner === owner) {
            entry.owner = null
        }
        clearListeners(entry.webView)
        entry.webView.webViewClient = parkedLivenessClient(entry)
        poolLog("park tabId=${entry.tabId} lastUrl=${entry.lastUrl}")
    }

    fun clearListeners(webView: WebView) {
        webView.webChromeClient = null
        webView.setOnLongClickListener(null)
        webView.setFindListener(null)
        webView.setOnScrollChangeListener(null)
    }

    fun teardownWebView(webView: WebView) {
        clearListeners(webView)
        webView.webViewClient = WebViewClient()
        (webView.parent as? ViewGroup)?.removeView(webView)
        runCatching { webView.stopLoading() }
        runCatching { webView.destroy() }
    }

    private fun parkedLivenessClient(entry: PooledEntry): WebViewClient = object : WebViewClient() {
        override fun onRenderProcessGone(
            view: WebView?,
            detail: RenderProcessGoneDetail?
        ): Boolean {
            if (view === entry.webView &&
                !entry.released &&
                entry.owner == null &&
                entries[entry.tabId] === entry
            ) {
                if (!entry.dead) {
                    entry.dead = true
                    poolLog("dead tabId=${entry.tabId} parkedRendererGone=true")
                    val api = flutterApi
                    if (api != null) {
                        poolScope.launch {
                            runCatching { api.onViewDead(entry.tabId) }
                        }
                    }
                    return@onRenderProcessGone true
                }
                poolLog("dead tabId=${entry.tabId} alreadyFlagged=true")
            }
            return true
        }
    }

    override suspend fun releaseView(tabId: String) {
        val entry = entries.remove(tabId) ?: return
        entry.released = true
        poolLog("release tabId=$tabId ownerless=${entry.owner == null}")
        if (entry.owner == null) {
            teardownWebView(entry.webView)
        }
    }

    /** Drops [entry] from the pool if it is still the entry registered for its tab. */
    fun forget(entry: PooledEntry) {
        if (entries[entry.tabId] === entry) {
            entries.remove(entry.tabId)
        }
    }

    override suspend fun releaseAllViews() {
        val snapshot = entries.values.toList()
        entries.clear()
        poolLog("releaseAll count=${snapshot.size}")
        for (entry in snapshot) {
            entry.released = true
            if (entry.owner == null) {
                teardownWebView(entry.webView)
            }
        }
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

    private val tabId: String? = (params["tabId"] as? String)?.takeIf { it.isNotEmpty() }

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
    private var pendingLoadUrl: String? = null

    private var consecutiveProxyAuthFailures: Int = 0
    private var consecutiveRenderReloads: Int = 0
    private var lastRenderReloadElapsedMs: Long = 0L
    private var activeDialog: AlertDialog? = null

    private var poolEntry: PooledEntry? = null
    private lateinit var webView: WebView

    private val swipeRefreshLayout: SwipeRefreshLayout = SwipeRefreshLayout(context)

    init {
        val initialUrl = (params["initialUrl"] as? String)?.takeIf { it.isNotEmpty() }
        val reused: Boolean
        if (tabId == null) {
            webView = createWebView()
            installClients(webView)
            pendingLoadUrl = initialUrl
            reused = false
        } else {
            val acquired = TunnBrowserViewPool.acquire(
                tabId = tabId,
                context = context,
                owner = this,
                initialUrl = initialUrl,
                createWebView = ::createWebView,
            )
            poolEntry = acquired.entry
            webView = acquired.entry.webView
            installClients(webView)
            reused = acquired.reused
            if (reused) {
                pendingLoadUrl = null
                lastScrollY = webView.scrollY
                pageZoom = (webView.settings.textZoom / 100.0).coerceIn(0.5, 3.0)
                val progress = webView.progress.coerceIn(0, 100)
                currentProgress = progress / 100.0
                isLoadingPage = progress in 1..99
            } else {
                pendingLoadUrl = acquired.loadUrl
            }
        }

        swipeRefreshLayout.apply {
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

        TunnBrowserHostApi.setUp(messenger, this, messageChannelSuffix = "$viewId")
        applyProxy()
        if (reused) {
            // A reused web view fires no page callback, so Dart's navigation
            // state (url/title/back-forward/progress) has to be pushed up
            // explicitly. Defer it to the next frame: this call stack returns
            // the platform-view id to Dart, and `onPlatformViewCreated` binds
            // the suffixed `TunnBrowserFlutterApi` channel on this same thread,
            // so a same-thread queue turn is not enough but a frame is.
            swipeRefreshLayout.postOnAnimation {
                if (!disposed) {
                    pushNavigationState()
                }
            }
        }
    }

    /**
     * Detaches this platform view from the pooled [WebView] so a replacement
     * [TunnBrowserPlatformView] for the same `tabId` — Flutter can create one
     * before this view is disposed — adopts it without a reload. Idempotent: it
     * latches `disposed`, so the [dispose] that follows leaves the adopted web
     * view completely alone.
     */
    fun detachForHandoff() {
        if (disposed) return
        disposed = true
        poolLog("detachForHandoff tabId=${poolEntry?.tabId}")
        pendingLoadUrl = null
        completePendingFind()
        completePendingEvals()
        activeDialog?.dismiss()
        activeDialog = null
        bridgeScope.cancel()
        TunnBrowserHostApi.setUp(messenger, null, messageChannelSuffix = "$viewId")
        TunnBrowserViewPool.clearListeners(webView)
        swipeRefreshLayout.removeView(webView)
        val entry = poolEntry
        if (entry != null && entry.owner === this) {
            val currentUrl = webView.url?.takeIf { it.isNotEmpty() }
            if (currentUrl != null) {
                entry.lastUrl = currentUrl
            }
            entry.owner = null
        }
    }

    private fun createWebView(): WebView {
        val wrappedContext = MutableContextWrapper(context)
        return WebView(wrappedContext).apply {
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
        }
    }

    private fun installClients(target: WebView) {
        target.apply {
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
                                this@TunnBrowserPlatformView.context.startActivity(intent)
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
                    if (!url.isNullOrEmpty()) {
                        poolEntry?.let { entry ->
                            if (!entry.released && entry.owner === this@TunnBrowserPlatformView) {
                                entry.lastUrl = url
                            }
                        }
                    }
                    emitFavicon(null)
                    pushNavigationState()
                }

                override fun onPageFinished(view: WebView?, url: String?) {
                    isLoadingPage = false
                    currentProgress = 1.0
                    swipeRefreshLayout.isRefreshing = false
                    consecutiveProxyAuthFailures = 0
                    if (!url.isNullOrEmpty()) {
                        poolEntry?.let { entry ->
                            if (!entry.released && entry.owner === this@TunnBrowserPlatformView) {
                                entry.lastUrl = url
                            }
                        }
                    }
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
        // A handed-off (or torn down) view no longer owns the web view: its
        // replacement already installed its own client on it.
        if (disposed) return true
        poolLog("attachedRendererGone tabId=${poolEntry?.tabId} -> recreate")
        val crashed = webView
        val lastUrl = crashed.url?.takeIf { it.isNotEmpty() } ?: poolEntry?.lastUrl
        swipeRefreshLayout.removeView(crashed)
        TunnBrowserViewPool.teardownWebView(crashed)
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

        val fresh = createWebView()
        installClients(fresh)
        webView = fresh
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.webView = fresh
                entry.dead = false
                entry.hasLoadedOnce = false
                if (!lastUrl.isNullOrEmpty()) {
                    entry.lastUrl = lastUrl
                }
            }
        }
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

    private fun issueLoad(url: String) {
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.hasLoadedOnce = true
            }
        }
        poolLog("issueLoad tabId=${poolEntry?.tabId} url=$url")
        webView.loadUrl(url)
    }

    private fun applyProxy(onDone: (() -> Unit)? = null) {
        val generation = ++proxyGeneration
        val complete = {
            if (generation == proxyGeneration) {
                proxyReady = true
                val queuedUrl = pendingLoadUrl
                if (!disposed && !queuedUrl.isNullOrEmpty()) {
                    pendingLoadUrl = null
                    issueLoad(queuedUrl)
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
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.lastUrl = url
            }
        }
        if (!proxyReady) {
            pendingLoadUrl = url
        } else {
            issueLoad(url)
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
        // A view that handed its web view to a replacement has already been
        // unbound, and Flutter calls this at most once per view id.
        if (disposed) return
        disposed = true
        pendingLoadUrl = null
        completePendingFind()
        completePendingEvals()
        activeDialog?.dismiss()
        activeDialog = null
        bridgeScope.cancel()
        TunnBrowserHostApi.setUp(messenger, null, messageChannelSuffix = "$viewId")

        val entry = poolEntry
        if (entry != null && !entry.released && entry.owner === this) {
            TunnBrowserViewPool.park(entry, this)
        } else {
            if (entry != null) {
                // Explicitly released (or, defensively, no longer the owner):
                // this view's teardown also retires the pooled entry, so a later
                // open recreates a live web view instead of re-attaching a
                // destroyed one.
                entry.owner = null
                TunnBrowserViewPool.forget(entry)
            }
            swipeRefreshLayout.removeAllViews()
            TunnBrowserViewPool.teardownWebView(webView)
        }
    }

    companion object {
        private const val MAX_CONSECUTIVE_PROXY_AUTH_FAILURES = 2
        private const val MAX_CONSECUTIVE_RENDER_RELOADS = 2
        private const val RENDER_RELOAD_WINDOW_MS = 30_000L
    }
}

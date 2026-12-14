package sh.tunn.app

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.content.MutableContextWrapper
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.view.View
import android.view.ViewGroup
import android.webkit.WebSettings
import android.webkit.WebView
import androidx.swiperefreshlayout.widget.SwipeRefreshLayout
import androidx.webkit.ProxyConfig
import androidx.webkit.ProxyController
import androidx.webkit.WebViewFeature
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.BinaryMessenger
import io.flutter.plugin.common.StandardMessageCodec
import io.flutter.plugin.platform.PlatformView
import io.flutter.plugin.platform.PlatformViewFactory
import java.util.concurrent.Executor

object TunnBrowserWebView {
    const val VIEW_TYPE = "sh.tunn/browser_webview"

    internal fun schemeDecision(scheme: String?): BrowserSchemeDecision =
        TunnBrowserPolicies.schemeDecision(scheme)

    fun register(flutterEngine: FlutterEngine) {
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        TunnBrowserViewPool.attach(messenger)
        TunnBrowserViewPoolHostApi.setUp(messenger, TunnBrowserViewPool)
        flutterEngine.platformViewsController.registry.registerViewFactory(
            VIEW_TYPE,
            TunnBrowserViewFactory(messenger),
        )
    }
}

private class TunnBrowserViewFactory(
    private val messenger: BinaryMessenger,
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
    params: Map<String, Any?>,
) : PlatformView,
    PooledViewOwner,
    TunnBrowserNavigationHost,
    TunnBrowserChromeHost,
    TunnBrowserBridgeTarget {

    private val mainHandler = Handler(Looper.getMainLooper())
    private val mainExecutor = Executor { runnable -> mainHandler.post(runnable) }

    private val tabId: String? = (params["tabId"] as? String)?.takeIf { it.isNotEmpty() }

    override var proxyHost: String = (params["proxyHost"] as? String).orEmpty()
        private set
    override var proxyPort: Int = (params["proxyPort"] as? Number)?.toInt() ?: 0
        private set
    override var proxyUser: String = (params["proxyUser"] as? String).orEmpty()
        private set
    override var proxyPass: String = (params["proxyPass"] as? String).orEmpty()
        private set

    private var lastScrollY: Int = 0
    private var chromeCollapsed: Boolean = false
    override var isLoadingPage: Boolean = false
        private set
    override var currentProgress: Double = 0.0
        private set
    private var mainFrameLoadFailed: Boolean = false
    private var pageZoom: Double = 1.0
    private var disposed: Boolean = false

    private var proxyReady: Boolean = false
    private var proxyGeneration: Int = 0
    private var pendingLoadUrl: String? = null

    override var consecutiveProxyAuthFailures: Int = 0
    private var consecutiveRenderReloads: Int = 0
    private var lastRenderReloadElapsedMs: Long = 0L

    private var poolEntry: PooledEntry? = null
    private lateinit var webView: WebView

    private val swipeRefreshLayout: SwipeRefreshLayout = SwipeRefreshLayout(context)
    private val bridge = TunnBrowserHostBridge(
        messenger = messenger,
        viewId = viewId,
        mainHandler = mainHandler,
        target = this,
    )
    private val dialogs = TunnBrowserDialogs(
        context = context,
        isDisposed = { disposed },
        onOpenNewTab = bridge::emitOpenNewTab,
    )

    override val currentWebView: WebView
        get() = webView

    override val isDisposed: Boolean
        get() = disposed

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
                pageZoom = TunnBrowserPolicies.textZoomToPageZoom(webView.settings.textZoom)
                val progress = webView.progress.coerceIn(0, 100)
                currentProgress = TunnBrowserPolicies.normalizeProgress(progress)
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
                ),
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

        bridge.bind()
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
                    bridge.pushNavigationState()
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
    override fun detachForHandoff() {
        if (disposed) return
        disposed = true
        poolLog("detachForHandoff tabId=${poolEntry?.tabId}")
        pendingLoadUrl = null
        dialogs.dismissActive()
        bridge.shutdown()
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
            settings.textZoom = TunnBrowserPolicies.pageZoomToTextZoom(pageZoom)
        }
    }

    private fun installClients(target: WebView) {
        target.apply {
            webViewClient = TunnBrowserWebViewClient(this@TunnBrowserPlatformView)
            webChromeClient = TunnBrowserWebChromeClient(this@TunnBrowserPlatformView, dialogs)

            setOnLongClickListener { view ->
                val wv = view as? WebView ?: return@setOnLongClickListener false
                val hit = wv.hitTestResult
                when (hit.type) {
                    WebView.HitTestResult.SRC_ANCHOR_TYPE -> {
                        val url = hit.extra?.takeIf { it.isNotEmpty() }
                            ?: return@setOnLongClickListener false
                        dialogs.showLinkContextMenu(url)
                    }
                    WebView.HitTestResult.SRC_IMAGE_ANCHOR_TYPE -> {
                        val fallbackUrl = hit.extra?.takeIf { it.isNotEmpty() }
                        val hrefHandler = Handler(Looper.getMainLooper()) { msg ->
                            val url = msg.data?.getString("url")?.takeIf { it.isNotEmpty() }
                                ?: fallbackUrl
                            if (!url.isNullOrEmpty() && !disposed) {
                                dialogs.showLinkContextMenu(url)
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
                bridge.onFindResult(activeMatchOrdinal, numberOfMatches, isDoneCounting)
            }

            setOnScrollChangeListener { _, _, scrollY, _, _ ->
                val nextCollapsed = TunnBrowserPolicies.nextChromeCollapsed(
                    scrollY = scrollY,
                    lastScrollY = lastScrollY,
                    currentlyCollapsed = chromeCollapsed,
                )
                lastScrollY = scrollY
                if (nextCollapsed != chromeCollapsed) {
                    chromeCollapsed = nextCollapsed
                    bridge.emitChromeCollapsed(chromeCollapsed)
                }
            }
        }
    }

    // MARK: - TunnBrowserNavigationHost

    override fun openExternalUri(uri: Uri) {
        try {
            val intent = Intent(Intent.ACTION_VIEW, uri).apply {
                addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
            }
            context.startActivity(intent)
        } catch (_: Exception) {
        }
    }

    override fun onMainFramePageStarted(url: String?) {
        mainFrameLoadFailed = false
        consecutiveProxyAuthFailures = 0
        isLoadingPage = true
        currentProgress = 0.1
        recordPoolLastUrl(url)
        bridge.emitFavicon(null)
        bridge.pushNavigationState()
    }

    override fun onMainFramePageFinished(url: String?) {
        isLoadingPage = false
        currentProgress = 1.0
        swipeRefreshLayout.isRefreshing = false
        consecutiveProxyAuthFailures = 0
        recordPoolLastUrl(url)
        if (!mainFrameLoadFailed) {
            consecutiveRenderReloads = 0
            bridge.pushNavigationState()
        }
    }

    override fun onMainFrameLoadError(url: String, code: Long, message: String) {
        mainFrameLoadFailed = true
        isLoadingPage = false
        swipeRefreshLayout.isRefreshing = false
        bridge.pushNavigationState()
        bridge.emitLoadError(url = url, code = code, message = message)
    }

    override fun onRenderProcessGone(): Boolean = recoverFromRenderProcessGone()

    // MARK: - TunnBrowserChromeHost

    override fun onProgressChanged(newProgress: Int) {
        currentProgress = TunnBrowserPolicies.normalizeProgress(newProgress)
        isLoadingPage = newProgress < 100
        if (!mainFrameLoadFailed) {
            bridge.pushNavigationState()
        }
    }

    override fun onTitleReceived() {
        if (!mainFrameLoadFailed) {
            bridge.pushNavigationState()
        }
    }

    override fun onFaviconReceived(iconDataUrl: String?) {
        bridge.emitFavicon(iconDataUrl)
    }

    override fun onOpenNewTab(url: String) {
        bridge.emitOpenNewTab(url)
    }

    // MARK: - TunnBrowserBridgeTarget

    override fun requestLoadUrl(url: String) {
        recordPoolLastUrl(url)
        if (!proxyReady) {
            pendingLoadUrl = url
        } else {
            issueLoad(url)
        }
    }

    override fun stopRefreshing() {
        swipeRefreshLayout.isRefreshing = false
    }

    override fun applyPageZoom(zoom: Double) {
        pageZoom = TunnBrowserPolicies.clampPageZoom(zoom)
        webView.settings.textZoom = TunnBrowserPolicies.pageZoomToTextZoom(pageZoom)
    }

    override fun updateProxyConfig(proxy: BridgeBrowserProxyConfig, onDone: () -> Unit) {
        proxyHost = proxy.host
        proxyPort = proxy.port.toInt()
        proxyUser = proxy.user
        proxyPass = proxy.password
        consecutiveProxyAuthFailures = 0
        proxyReady = false
        applyProxy(onDone)
    }

    // MARK: - Recovery & proxy

    /**
     * Rebuilds the crashed WebView inside [swipeRefreshLayout] so Android does
     * not kill the host process on WebView renderer termination (API 26+), and
     * reloads the previous URL up to [TunnBrowserPolicies.MAX_CONSECUTIVE_RENDER_RELOADS]
     * times within [TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS] (matching iOS
     * `webViewWebContentProcessDidTerminate`).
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
        dialogs.dismissActive()
        bridge.resetInteractiveState()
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
            ),
        )

        if (!lastUrl.isNullOrEmpty()) {
            val decision = TunnBrowserPolicies.evaluateRenderProcessReload(
                nowElapsedMs = SystemClock.elapsedRealtime(),
                lastReloadElapsedMs = lastRenderReloadElapsedMs,
                consecutiveReloads = consecutiveRenderReloads,
            )
            consecutiveRenderReloads = decision.nextConsecutiveReloads
            lastRenderReloadElapsedMs = decision.nextLastReloadElapsedMs
            if (decision.shouldReload) {
                proxyReady = false
                pendingLoadUrl = lastUrl
                applyProxy()
            }
        }
        bridge.pushNavigationState()
        return true
    }

    private fun recordPoolLastUrl(url: String?) {
        if (url.isNullOrEmpty()) return
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.lastUrl = url
            }
        }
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
            Runnable { complete() },
        )
    }

    override fun getView(): View = swipeRefreshLayout

    override fun dispose() {
        // A view that handed its web view to a replacement has already been
        // unbound, and Flutter calls this at most once per view id.
        if (disposed) return
        disposed = true
        pendingLoadUrl = null
        dialogs.dismissActive()
        bridge.shutdown()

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
}

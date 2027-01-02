package sh.tunn.app

import android.annotation.SuppressLint
import android.content.Context
import android.content.Intent
import android.content.MutableContextWrapper
import android.net.Uri
import android.os.Handler
import android.os.Looper
import android.os.SystemClock
import android.util.Log
import android.view.MotionEvent
import android.view.View
import android.view.ViewConfiguration
import android.view.ViewGroup
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import android.webkit.WebSettings
import android.webkit.WebView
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
import java.util.concurrent.Executor
import org.json.JSONObject

object TunnBrowserWebView {
    const val VIEW_TYPE = "sh.tunn/browser_webview"

    internal fun schemeDecision(scheme: String?): BrowserSchemeDecision =
        TunnBrowserPolicies.schemeDecision(scheme)

    @SuppressLint("SetJavaScriptEnabled")
    internal fun configureWebSettings(settings: WebSettings, pageZoom: Double) {
        settings.javaScriptEnabled = true
        settings.domStorageEnabled = true
        settings.databaseEnabled = true
        settings.allowFileAccess = false
        settings.allowContentAccess = false
        settings.setSupportMultipleWindows(true)
        settings.javaScriptCanOpenWindowsAutomatically = true
        settings.builtInZoomControls = true
        settings.displayZoomControls = false
        settings.loadWithOverviewMode = true
        settings.useWideViewPort = true
        settings.mixedContentMode = WebSettings.MIXED_CONTENT_COMPATIBILITY_MODE
        settings.textZoom = TunnBrowserPolicies.pageZoomToTextZoom(pageZoom)
    }

    internal fun configureSwipeRefreshLayout(
        swipeRefreshLayout: SwipeRefreshLayout,
        pullToRefreshEnabled: Boolean,
        canChildScrollUp: () -> Boolean,
        onRefresh: () -> Unit,
    ) {
        swipeRefreshLayout.isEnabled = pullToRefreshEnabled
        if (pullToRefreshEnabled) {
            swipeRefreshLayout.setOnChildScrollUpCallback { _, _ -> canChildScrollUp() }
            swipeRefreshLayout.setOnRefreshListener {
                // End the native spinner immediately so Flutter's top progress bar
                // remains the single loading indicator (matching iOS UIRefreshControl).
                swipeRefreshLayout.isRefreshing = false
                onRefresh()
            }
        } else {
            swipeRefreshLayout.isRefreshing = false
            swipeRefreshLayout.setOnChildScrollUpCallback(null)
            swipeRefreshLayout.setOnRefreshListener(null)
        }
    }

    internal fun dispatchLoadUrl(
        url: String,
        parseUri: (String) -> Uri? = { runCatching { Uri.parse(it) }.getOrNull() },
        loadInWebView: (String) -> Unit,
        openExternal: (Uri) -> Unit,
    ): BrowserSchemeDecision {
        val uri = parseUri(url) ?: return BrowserSchemeDecision.BLOCK
        val decision = TunnBrowserPolicies.schemeDecision(uri.scheme)
        when (decision) {
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> loadInWebView(url)
            BrowserSchemeDecision.OPEN_EXTERNALLY -> openExternal(uri)
            BrowserSchemeDecision.BLOCK -> Unit
        }
        return decision
    }

    internal fun handleRequestLoadUrl(
        url: String,
        parseUri: (String) -> Uri? = { runCatching { Uri.parse(it) }.getOrNull() },
        onAllowInWebView: (String) -> Unit,
        requestLoadOrQueue: (String) -> Unit,
        openExternal: (Uri) -> Unit,
    ): BrowserSchemeDecision {
        val uri = parseUri(url) ?: return BrowserSchemeDecision.BLOCK
        val decision = TunnBrowserPolicies.schemeDecision(uri.scheme)
        when (decision) {
            BrowserSchemeDecision.ALLOW_IN_WEBVIEW -> {
                onAllowInWebView(url)
                requestLoadOrQueue(url)
            }
            BrowserSchemeDecision.OPEN_EXTERNALLY -> openExternal(uri)
            BrowserSchemeDecision.BLOCK -> Unit
        }
        return decision
    }

    internal fun allowedInWebViewInitialUrl(
        url: String?,
        parseUri: (String) -> Uri? = { runCatching { Uri.parse(it) }.getOrNull() },
    ): String? {
        val candidate = url?.takeIf { it.isNotEmpty() } ?: return null
        if (!TunnBrowserPolicies.isValidLoadUrl(candidate)) return null
        val uri = parseUri(candidate) ?: return null
        return if (TunnBrowserPolicies.schemeDecision(uri.scheme) == BrowserSchemeDecision.ALLOW_IN_WEBVIEW) {
            candidate
        } else {
            null
        }
    }

    internal fun handleReusedInitialUrl(
        currentUrl: String?,
        allowedInitialUrl: String?,
        onSameDocumentFragmentChange: (String) -> Unit,
    ): Boolean {
        if (allowedInitialUrl != null &&
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = currentUrl,
                targetUrl = allowedInitialUrl,
            )
        ) {
            onSameDocumentFragmentChange(allowedInitialUrl)
            return true
        }
        return false
    }

    internal fun buildReplaceFragmentScript(targetUrl: String, hash: String): String {
        val quotedTarget = JSONObject.quote(targetUrl)
        val quotedHash = JSONObject.quote(hash)
        return """
            (function(targetUrl, hash) {
              try {
                var target = new URL(targetUrl);
                if (
                  window.location.origin !== target.origin ||
                  window.location.pathname !== target.pathname ||
                  window.location.search !== target.search
                ) {
                  return false;
                }
                if (typeof hash !== "string" || hash.length === 0) {
                  return false;
                }
                var normalizedHash = hash.charAt(0) === "#" ? hash : "#" + hash;
                if (normalizedHash.length < 2) {
                  return false;
                }
                var oldURL = window.location.href;
                var nextUrl =
                  window.location.origin +
                  window.location.pathname +
                  window.location.search +
                  normalizedHash;
                window.history.replaceState(window.history.state, "", nextUrl);
                var newURL = window.location.href;
                if (oldURL !== newURL) {
                  var event =
                    typeof HashChangeEvent === "function"
                      ? new HashChangeEvent("hashchange", { oldURL: oldURL, newURL: newURL })
                      : new Event("hashchange");
                  window.dispatchEvent(event);
                }
                return true;
              } catch (e) {
                return false;
              }
            })($quotedTarget, $quotedHash)
        """.trimIndent()
    }

    internal fun executeInWebViewLoad(
        targetUrl: String,
        committedUrl: String?,
        pendingFragmentTargetUrl: String?,
        hasInFlightNavigation: Boolean,
        hasLoadError: Boolean,
        onNoop: () -> Unit,
        onReplaceFragment: (hash: String) -> Unit,
        onLoadRequest: (url: String) -> Unit,
    ): BrowserLoadUrlAction {
        val action = TunnBrowserPolicies.classifyLoadUrl(
            targetUrl = targetUrl,
            committedUrl = committedUrl,
            pendingFragmentTargetUrl = pendingFragmentTargetUrl,
            hasInFlightNavigation = hasInFlightNavigation,
            hasLoadError = hasLoadError,
        )
        when (action) {
            BrowserLoadUrlAction.Noop -> onNoop()
            is BrowserLoadUrlAction.ReplaceFragment -> onReplaceFragment(action.hash)
            BrowserLoadUrlAction.LoadRequest -> onLoadRequest(targetUrl)
        }
        return action
    }

    internal fun replaceFragmentInWebView(
        targetUrl: String,
        hash: String,
        isCurrentGeneration: () -> Boolean,
        clearPendingIfMatching: (String) -> Unit,
        evaluateJavascript: (script: String, onResult: (String?) -> Unit) -> Unit,
        liveUrlProvider: () -> String?,
        loadUrlFallback: (String) -> Unit,
        reusedInitCoordinator: TunnBrowserReusedInitCoordinator,
        pushNavigationState: () -> Unit,
    ) {
        val script = buildReplaceFragmentScript(
            targetUrl = targetUrl,
            hash = hash,
        )
        try {
            evaluateJavascript(script) { raw ->
                if (!isCurrentGeneration()) {
                    return@evaluateJavascript
                }
                clearPendingIfMatching(targetUrl)
                if (raw?.trim() == "true") {
                    val wasAwaitingReusedPush = reusedInitCoordinator.awaitingFragmentNavPush
                    reusedInitCoordinator.onLoadIssued(targetUrl)
                    val liveUrl = liveUrlProvider()
                    if (TunnBrowserPolicies.isSameNormalizedUrl(liveUrl, targetUrl)) {
                        if (reusedInitCoordinator.awaitingFragmentNavPush) {
                            reusedInitCoordinator.onVisitedHistoryUpdated(liveUrl)
                        } else if (!wasAwaitingReusedPush) {
                            pushNavigationState()
                        }
                    }
                } else {
                    loadUrlFallback(targetUrl)
                    reusedInitCoordinator.onLoadIssued(targetUrl)
                }
            }
        } catch (_: Throwable) {
            clearPendingIfMatching(targetUrl)
            loadUrlFallback(targetUrl)
            reusedInitCoordinator.onLoadIssued(targetUrl)
        }
    }

    internal fun buildReplaceUrlAndReloadScript(targetUrl: String): String {
        val quotedTarget = JSONObject.quote(targetUrl)
        return """
            (function(targetUrl) {
              try {
                var target = new URL(targetUrl);
                if (
                  window.location.origin !== target.origin ||
                  window.location.pathname !== target.pathname ||
                  window.location.search !== target.search
                ) {
                  return false;
                }
                var nextUrl =
                  window.location.origin +
                  window.location.pathname +
                  window.location.search +
                  target.hash;
                window.history.replaceState(null, "", nextUrl);
                window.location.reload();
                return true;
              } catch (e) {
                return false;
              }
            })($quotedTarget)
        """.trimIndent()
    }

    internal fun executeLoadRequestInWebView(
        requestUrl: String,
        committedUrl: String?,
        hadLoadError: Boolean,
        isCurrentGeneration: () -> Boolean,
        reload: () -> Unit,
        evaluateJavascript: (script: String, onResult: (String?) -> Unit) -> Unit,
        loadUrl: (String) -> Unit,
        onLoadDispatched: (String) -> Unit = {},
    ) {
        if (hadLoadError && !committedUrl.isNullOrEmpty()) {
            if (TunnBrowserPolicies.isSameNormalizedUrl(committedUrl, requestUrl)) {
                reload()
                onLoadDispatched(requestUrl)
                return
            }
            if (TunnBrowserPolicies.isSameDocumentBase(committedUrl, requestUrl)) {
                val script = buildReplaceUrlAndReloadScript(requestUrl)
                try {
                    evaluateJavascript(script) { raw ->
                        if (!isCurrentGeneration()) {
                            return@evaluateJavascript
                        }
                        if (raw?.trim() != "true") {
                            loadUrl(requestUrl)
                        }
                        onLoadDispatched(requestUrl)
                    }
                } catch (_: Throwable) {
                    loadUrl(requestUrl)
                    onLoadDispatched(requestUrl)
                }
                return
            }
        }
        loadUrl(requestUrl)
        onLoadDispatched(requestUrl)
    }

    internal fun handleInitialUrl(
        url: String?,
        parseUri: (String) -> Uri? = { runCatching { Uri.parse(it) }.getOrNull() },
        onAllowInWebView: (String) -> Unit,
        openExternal: (Uri) -> Unit,
    ): BrowserSchemeDecision? {
        val candidate = url?.takeIf { it.isNotEmpty() } ?: return null
        if (!TunnBrowserPolicies.isValidLoadUrl(candidate)) {
            return BrowserSchemeDecision.BLOCK
        }
        return handleRequestLoadUrl(
            url = candidate,
            parseUri = parseUri,
            onAllowInWebView = onAllowInWebView,
            requestLoadOrQueue = {},
            openExternal = openExternal,
        )
    }

    internal fun dispatchOpenNewTab(
        url: String,
        parseUri: (String) -> Uri? = { runCatching { Uri.parse(it) }.getOrNull() },
        openNewTab: (String) -> Unit,
        openExternal: (Uri) -> Unit,
    ): BrowserSchemeDecision = dispatchLoadUrl(
        url = url,
        parseUri = parseUri,
        loadInWebView = openNewTab,
        openExternal = openExternal,
    )

    internal fun parseInitialProxyParams(params: Map<String, Any?>): BridgeBrowserProxyConfig? {
        val host = when (val rawHost = params["proxyHost"]) {
            null -> ""
            is String -> rawHost
            else -> return null
        }
        val port = when (val rawPort = params["proxyPort"]) {
            null -> 0L
            is Int -> rawPort.toLong()
            is Long -> rawPort
            is Short -> rawPort.toLong()
            is Byte -> rawPort.toLong()
            else -> return null
        }
        val validated = TunnBrowserPolicies.validateProxyConfig(
            BridgeBrowserProxyConfig(host = host, port = port),
        ) ?: return null
        if (
            validated.host.isNotEmpty() &&
            TunnBrowserPolicies.formatProxyRuleUrl(validated.host, validated.port.toInt()) == null
        ) {
            return null
        }
        return validated
    }

    fun register(
        flutterEngine: FlutterEngine,
        fileChooser: TunnBrowserFileChooser? = null,
    ) {
        val messenger = flutterEngine.dartExecutor.binaryMessenger
        TunnBrowserViewPool.attach(messenger)
        TunnBrowserViewPoolHostApi.setUp(messenger, TunnBrowserViewPool)
        flutterEngine.platformViewsController.registry.registerViewFactory(
            VIEW_TYPE,
            TunnBrowserViewFactory(messenger, fileChooser),
        )
    }
}

private const val PROXY_LOG_TAG = "TunnBrowserProxy"
internal const val FRAGMENT_TRANSITION_FALLBACK_TIMEOUT_MS = 220L

/**
 * Coordinates reused same-document `#` fragment transitions on Android:
 *
 * 1. Activates an opaque sibling transition cover immediately on `.reused`
 *    same-document `#` fragment switches when a valid proxy and visible
 *    `backgroundColor` were provided.
 * 2. Suppresses the immediate `postOnAnimation { pushNavigationState() }`
 *    emission while the fragment load is queued behind async
 *    `ProxyController.setProxyOverride(...)` so Dart never receives stale
 *    Tab A URLs and never fires a duplicate Pigeon `loadUrl(urlB)`.
 * 3. Triggers visual reveal and navigation-state push once `issueLoad(urlB)`
 *    runs and commits, and tears down cleanly on proxy failure, handoff, or
 *    dispose.
 */
internal class TunnBrowserReusedInitCoordinator(
    private val onShowCover: (colorArgb: Int) -> Unit,
    private val onDismissCover: () -> Unit,
    private val onScheduleReveal: () -> Unit,
    private val onScheduleImmediateNavPush: () -> Unit,
    private val onPushNavigationState: () -> Unit,
) {
    var pendingFragmentTargetUrl: String? = null
        private set

    var awaitingFragmentNavPush: Boolean = false
        private set

    var isCoverVisible: Boolean = false
        private set

    private var hadQueuedReusedFragmentLoad: Boolean = false

    fun onReusedInit(
        currentUrl: String?,
        allowedInitialUrl: String?,
        hasValidProxy: Boolean,
        backgroundColorArgb: Int?,
        onQueueFragmentLoad: (String) -> Unit,
    ): Boolean {
        val routed = TunnBrowserWebView.handleReusedInitialUrl(
            currentUrl = currentUrl,
            allowedInitialUrl = allowedInitialUrl,
            onSameDocumentFragmentChange = { targetUrl ->
                hadQueuedReusedFragmentLoad = true
                pendingFragmentTargetUrl = targetUrl
                awaitingFragmentNavPush = true
                onQueueFragmentLoad(targetUrl)
            },
        )
        if (routed &&
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = hasValidProxy,
                currentUrl = currentUrl,
                targetUrl = allowedInitialUrl,
                backgroundColorArgb = backgroundColorArgb,
            ) &&
            backgroundColorArgb != null
        ) {
            isCoverVisible = true
            onShowCover(backgroundColorArgb)
        }
        return routed
    }

    fun scheduleInitialNavigationPushIfIdle() {
        if (!hadQueuedReusedFragmentLoad) {
            onScheduleImmediateNavPush()
        }
    }

    fun onLoadIssued(targetUrl: String) {
        val pending = pendingFragmentTargetUrl ?: return
        if (targetUrl != pending) return
        pendingFragmentTargetUrl = null
        if (isCoverVisible) {
            onScheduleReveal()
        } else if (awaitingFragmentNavPush) {
            awaitingFragmentNavPush = false
            onPushNavigationState()
        }
    }

    fun onVisitedHistoryUpdated(url: String?) {
        if (!awaitingFragmentNavPush || pendingFragmentTargetUrl != null) return
        if (!url.isNullOrEmpty()) {
            awaitingFragmentNavPush = false
            onPushNavigationState()
        }
    }

    fun onRevealComplete() {
        if (isCoverVisible) {
            isCoverVisible = false
            onDismissCover()
        }
        if (awaitingFragmentNavPush) {
            awaitingFragmentNavPush = false
            onPushNavigationState()
        }
    }

    fun onApplyProxyFailed() {
        pendingFragmentTargetUrl = null
        awaitingFragmentNavPush = false
        if (isCoverVisible) {
            isCoverVisible = false
            onDismissCover()
        }
    }

    fun reset() {
        pendingFragmentTargetUrl = null
        awaitingFragmentNavPush = false
        if (isCoverVisible) {
            isCoverVisible = false
            onDismissCover()
        }
    }
}

/**
 * Coordinates fail-closed WebView proxy application and queued URL loads.
 *
 * When a non-empty or invalid proxy configuration cannot be applied (invalid
 * initial params, unsupported `PROXY_OVERRIDE`, or a `ProxyController` error),
 * [isProxyReady] stays `false` and [pendingLoadUrl] is never flushed unproxied.
 * Clearing the proxy (`host = ""`, `port = 0`, used in System VPN mode) succeeds
 * cleanly even when `PROXY_OVERRIDE` is unsupported.
 */
internal class TunnBrowserProxyController(
    initialProxy: BridgeBrowserProxyConfig?,
    private val isDisposed: () -> Boolean,
    private val onIssueLoad: (String) -> Unit,
    private val isProxyOverrideSupported: () -> Boolean = {
        WebViewFeature.isFeatureSupported(WebViewFeature.PROXY_OVERRIDE)
    },
    private val setProxyOverride: (ruleUrl: String, onApplied: () -> Unit) -> Unit,
    private val clearProxyOverride: (onApplied: () -> Unit) -> Unit,
    private val logWarning: (String, Throwable?) -> Unit = { message, error ->
        if (error != null) Log.w(PROXY_LOG_TAG, message, error) else Log.w(PROXY_LOG_TAG, message)
    },
) {
    private var proxyConfig: BridgeBrowserProxyConfig? = initialProxy
    private var proxyGeneration: Int = 0

    var isProxyReady: Boolean = false
        private set

    var pendingLoadUrl: String? = null

    fun requestLoadOrQueue(url: String) {
        if (!isProxyReady) {
            pendingLoadUrl = url
        } else {
            onIssueLoad(url)
        }
    }

    fun clearPendingLoad() {
        pendingLoadUrl = null
    }

    fun updateProxy(proxy: BridgeBrowserProxyConfig, onComplete: (Throwable?) -> Unit) {
        proxyConfig = TunnBrowserPolicies.validateProxyConfig(proxy)
        isProxyReady = false
        applyProxy(onComplete)
    }

    fun reapplyForRecovery(lastUrl: String) {
        isProxyReady = false
        pendingLoadUrl = lastUrl
        applyProxy()
    }

    fun applyProxy(onComplete: ((Throwable?) -> Unit)? = null) {
        val generation = ++proxyGeneration
        val complete = {
            if (generation == proxyGeneration) {
                isProxyReady = true
                val queuedUrl = pendingLoadUrl
                if (!isDisposed() && !queuedUrl.isNullOrEmpty()) {
                    pendingLoadUrl = null
                    onIssueLoad(queuedUrl)
                }
            }
            onComplete?.invoke(null)
        }

        val current = proxyConfig
        val isClear = current != null && current.host.isEmpty() && current.port == 0L
        val ruleUrl = if (current != null && !isClear) {
            TunnBrowserPolicies.formatProxyRuleUrl(current.host, current.port.toInt())
        } else {
            null
        }

        if (!isClear && ruleUrl == null) {
            isProxyReady = false
            logWarning("Invalid WebView proxy config; keeping WebView fail-closed.", null)
            onComplete?.invoke(IllegalArgumentException("Invalid proxy config"))
            return
        }

        val proxyOverrideSupported = try {
            isProxyOverrideSupported()
        } catch (t: Throwable) {
            isProxyReady = false
            logWarning("Failed to check WebView PROXY_OVERRIDE support; keeping WebView fail-closed.", t)
            onComplete?.invoke(t)
            return
        }

        if (!proxyOverrideSupported) {
            if (isClear) {
                complete()
            } else {
                isProxyReady = false
                logWarning("WebView PROXY_OVERRIDE unsupported; keeping WebView fail-closed.", null)
                onComplete?.invoke(IllegalStateException("WebView PROXY_OVERRIDE unsupported"))
            }
            return
        }

        if (isClear) {
            try {
                clearProxyOverride { complete() }
            } catch (t: Throwable) {
                isProxyReady = false
                logWarning("Failed to clear WebView proxy override.", t)
                onComplete?.invoke(t)
            }
            return
        }

        try {
            setProxyOverride(ruleUrl!!) { complete() }
        } catch (t: Throwable) {
            isProxyReady = false
            logWarning("Failed to apply WebView proxy override; keeping WebView fail-closed.", t)
            onComplete?.invoke(t)
        }
    }
}

/**
 * Tracks main-frame load failure state across Android WebView callbacks.
 *
 * Chromium dispatches `onReceivedHttpError` when HTTP error response headers
 * arrive — which can precede `onPageStarted` for the committed error body —
 * followed by `onPageFinished`. Tracking the pending HTTP-error URL ensures
 * the error body's own `onPageStarted` does not clear [mainFrameLoadFailed]
 * before `onPageFinished`, while any subsequent explicit load, reload, history
 * navigation, or navigation to a different URL resets failure state cleanly.
 */
internal class TunnBrowserMainFrameLoadTracker {
    var mainFrameLoadFailed: Boolean = false
        private set

    private var pendingHttpErrorPageStartUrl: String? = null

    fun onExplicitNavigationStart() {
        mainFrameLoadFailed = false
        pendingHttpErrorPageStartUrl = null
    }

    fun onMainFrameLoadError(url: String, fromHttpError: Boolean = false) {
        mainFrameLoadFailed = true
        pendingHttpErrorPageStartUrl = if (fromHttpError && url.isNotEmpty()) url else null
    }

    /**
     * Handles `WebViewClient.onPageStarted`. Returns `true` for a fresh
     * navigation, or `false` when [url] is the error-body commit for a
     * just-reported HTTP error.
     */
    fun onMainFramePageStarted(url: String?): Boolean {
        val pending = pendingHttpErrorPageStartUrl
        pendingHttpErrorPageStartUrl = null
        if (pending != null && mainFrameLoadFailed && matchesErrorUrl(pending, url)) {
            return false
        }
        mainFrameLoadFailed = false
        return true
    }

    /**
     * Handles `WebViewClient.onPageFinished`. Returns `true` when the load
     * succeeded (`!mainFrameLoadFailed`) and callers should push navigation
     * state, or `false` when the load-error overlay must remain visible.
     */
    fun onMainFramePageFinished(): Boolean {
        pendingHttpErrorPageStartUrl = null
        return !mainFrameLoadFailed
    }

    private fun matchesErrorUrl(expectedUrl: String, actualUrl: String?): Boolean {
        if (actualUrl.isNullOrEmpty()) return false
        return expectedUrl == actualUrl ||
            TunnBrowserPolicies.isSameDocumentBase(expectedUrl, actualUrl)
    }
}

private class TunnBrowserViewFactory(
    private val messenger: BinaryMessenger,
    private val fileChooser: TunnBrowserFileChooser?,
) : PlatformViewFactory(StandardMessageCodec.INSTANCE) {
    override fun create(context: Context, viewId: Int, args: Any?): PlatformView {
        @Suppress("UNCHECKED_CAST")
        val params = args as? Map<String, Any?> ?: emptyMap()
        return TunnBrowserPlatformView(context, messenger, viewId, params, fileChooser)
    }
}

@SuppressLint("SetJavaScriptEnabled")
private class TunnBrowserPlatformView(
    private val context: Context,
    messenger: BinaryMessenger,
    viewId: Int,
    params: Map<String, Any?>,
    private val fileChooser: TunnBrowserFileChooser? = null,
) : PlatformView,
    PooledViewOwner,
    TunnBrowserNavigationHost,
    TunnBrowserChromeHost,
    TunnBrowserBridgeTarget {

    private val mainHandler = Handler(Looper.getMainLooper())
    private val mainExecutor = Executor { runnable -> mainHandler.post(runnable) }

    private val tabId: String? = (params["tabId"] as? String)?.takeIf { it.isNotEmpty() }
    private val initialProxyConfig: BridgeBrowserProxyConfig? =
        TunnBrowserWebView.parseInitialProxyParams(params)
    private val parsedBackgroundColorArgb: Int? =
        TunnBrowserPolicies.parseBackgroundColorArgb(params["backgroundColor"])
    private val pullToRefreshEnabled: Boolean =
        TunnBrowserPolicies.parsePullToRefreshEnabled(params["pullToRefreshEnabled"])

    private val proxyController = TunnBrowserProxyController(
        initialProxy = initialProxyConfig,
        isDisposed = { disposed },
        onIssueLoad = ::issueLoad,
        setProxyOverride = { ruleUrl, onApplied ->
            val config = ProxyConfig.Builder()
                .addProxyRule(ruleUrl)
                .removeImplicitRules()
                .build()
            ProxyController.getInstance().setProxyOverride(
                config,
                mainExecutor,
                Runnable { onApplied() },
            )
        },
        clearProxyOverride = { onApplied ->
            ProxyController.getInstance().clearProxyOverride(
                mainExecutor,
                Runnable { onApplied() },
            )
        },
    )

    private val scrollChromeTracker = BrowserScrollChromeTracker(
        density = context.resources?.displayMetrics?.density ?: 1f,
        touchSlopPx = runCatching { ViewConfiguration.get(context).scaledTouchSlop.toFloat() }.getOrDefault(0f),
    )
    override var isLoadingPage: Boolean = false
        private set
    override var currentProgress: Double = 0.0
        private set
    private val loadTracker = TunnBrowserMainFrameLoadTracker()
    private var pageZoom: Double = 1.0
    private var disposed: Boolean = false

    private var lastRequestedUrl: String? = null
    private var pendingFragmentTargetUrl: String? = null
    private var fragmentNavigationGeneration: Int = 0

    private var consecutiveRenderReloads: Int = 0
    private var lastRenderReloadElapsedMs: Long = 0L

    private var poolEntry: PooledEntry? = null
    private lateinit var webView: WebView
    private var webChromeClient: TunnBrowserWebChromeClient? = null

    private val rootContainer: FrameLayout = FrameLayout(context)
    private val swipeRefreshLayout: SwipeRefreshLayout = SwipeRefreshLayout(context)
    private var fragmentTransitionCoverView: View? = null
    private var fragmentTransitionFallbackRunnable: Runnable? = null
    private var fragmentTransitionGeneration: Int = 0
    private var visualStateCallbackRequestId: Long = 0L

    private val reusedInitCoordinator = TunnBrowserReusedInitCoordinator(
        onShowCover = ::installFragmentTransitionCover,
        onDismissCover = ::dismissFragmentTransitionCover,
        onScheduleReveal = ::scheduleFragmentTransitionReveal,
        onScheduleImmediateNavPush = {
            swipeRefreshLayout.postOnAnimation {
                if (!disposed) {
                    bridge.pushNavigationState()
                }
            }
        },
        onPushNavigationState = {
            if (!disposed) {
                bridge.pushNavigationState()
            }
        },
    )

    private val bridge = TunnBrowserHostBridge(
        messenger = messenger,
        viewId = viewId,
        mainHandler = mainHandler,
        target = this,
    )
    private val dialogs = TunnBrowserDialogs(
        context = context,
        isDisposed = { disposed },
        onOpenNewTab = ::handleOpenNewTabRequest,
    )

    override val currentWebView: WebView
        get() = webView

    override val isDisposed: Boolean
        get() = disposed

    init {
        val initialUrl = (params["initialUrl"] as? String)?.takeIf { it.isNotEmpty() }
        val allowedInitialUrl = TunnBrowserWebView.allowedInWebViewInitialUrl(initialUrl)
        val reused: Boolean
        if (tabId == null) {
            webView = createWebView()
            installClients(webView)
            reused = false
            TunnBrowserWebView.handleInitialUrl(
                url = initialUrl,
                onAllowInWebView = { allowedUrl ->
                    proxyController.pendingLoadUrl = allowedUrl
                    lastRequestedUrl = allowedUrl
                },
                openExternal = ::openExternalUri,
            )
        } else {
            val acquired = TunnBrowserViewPool.acquire(
                tabId = tabId,
                context = context,
                owner = this,
                initialUrl = allowedInitialUrl,
                createWebView = ::createWebView,
            )
            poolEntry = acquired.entry
            webView = acquired.entry.webView
            installClients(webView)
            reused = acquired.reused
            if (reused) {
                proxyController.clearPendingLoad()
                val currentUrl = webView.url?.takeIf { it.isNotEmpty() } ?: poolEntry?.lastUrl
                lastRequestedUrl = currentUrl
                // Zero-reload re-attach for ordinary Browser tabs, while
                // routing same-document `#` fragment changes (e.g. Chat pane
                // switches on a warm node-scoped WebView) immediately before
                // `proxyController.applyProxy()` (staying fail-closed if proxy
                // setup fails).
                reusedInitCoordinator.onReusedInit(
                    currentUrl = currentUrl,
                    allowedInitialUrl = allowedInitialUrl,
                    hasValidProxy = initialProxyConfig != null,
                    backgroundColorArgb = parsedBackgroundColorArgb,
                    onQueueFragmentLoad = { targetUrl ->
                        proxyController.pendingLoadUrl = targetUrl
                        recordLastUrl(targetUrl)
                    },
                )
                scrollChromeTracker.reset(scrollY = webView.scrollY, collapsed = false)
                pageZoom = TunnBrowserPolicies.textZoomToPageZoom(webView.settings.textZoom)
                val progress = webView.progress.coerceIn(0, 100)
                currentProgress = TunnBrowserPolicies.normalizeProgress(progress)
                isLoadingPage = progress in 1..99
            } else {
                TunnBrowserWebView.handleInitialUrl(
                    url = acquired.loadUrl ?: initialUrl,
                    onAllowInWebView = { allowedUrl ->
                        proxyController.pendingLoadUrl = allowedUrl
                        recordLastUrl(allowedUrl)
                    },
                    openExternal = ::openExternalUri,
                )
            }
        }

        swipeRefreshLayout.addView(
            webView,
            ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            ),
        )
        TunnBrowserWebView.configureSwipeRefreshLayout(
            swipeRefreshLayout = swipeRefreshLayout,
            pullToRefreshEnabled = pullToRefreshEnabled,
            canChildScrollUp = { webView.canScrollVertically(-1) },
            onRefresh = ::requestReload,
        )

        // Add swipeRefreshLayout at index 0 so any sibling transition cover
        // added during reusedInitCoordinator.onReusedInit stays on top.
        rootContainer.addView(
            swipeRefreshLayout,
            0,
            FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            ),
        )

        bridge.bind()
        proxyController.applyProxy { error ->
            if (error != null) {
                reusedInitCoordinator.onApplyProxyFailed()
            }
        }
        if (reused) {
            // A reused web view fires no page callback, so Dart's navigation
            // state (url/title/back-forward/progress) has to be pushed up
            // explicitly — unless a same-document `#` fragment load is queued
            // behind async `applyProxy()`, in which case pushing now would emit
            // the stale previous URL to Dart.
            reusedInitCoordinator.scheduleInitialNavigationPushIfIdle()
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
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        reusedInitCoordinator.reset()
        proxyController.clearPendingLoad()
        dialogs.dismissActive()
        webChromeClient?.cancelPendingPopups()
        webChromeClient = null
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
            TunnBrowserWebView.configureWebSettings(settings, pageZoom)
        }
    }

    private fun installClients(target: WebView) {
        this@TunnBrowserPlatformView.webChromeClient?.cancelPendingPopups()
        val chromeClient = TunnBrowserWebChromeClient(
            host = this@TunnBrowserPlatformView,
            dialogs = dialogs,
            mainHandler = mainHandler,
        )
        this@TunnBrowserPlatformView.webChromeClient = chromeClient
        target.webChromeClient = chromeClient
        target.apply {
            webViewClient = TunnBrowserWebViewClient(this@TunnBrowserPlatformView)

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

            setOnTouchListener { _, event ->
                when (event.actionMasked) {
                    MotionEvent.ACTION_DOWN -> scrollChromeTracker.onTouchDown(event.y)
                    MotionEvent.ACTION_MOVE -> scrollChromeTracker.onTouchMove(
                        y = event.y,
                        nowElapsedMs = SystemClock.elapsedRealtime(),
                    )
                    MotionEvent.ACTION_UP -> scrollChromeTracker.onTouchUp(
                        nowElapsedMs = SystemClock.elapsedRealtime(),
                    )
                    MotionEvent.ACTION_CANCEL -> scrollChromeTracker.onTouchCancel()
                }
                false
            }

            setOnScrollChangeListener { _, _, scrollY, _, _ ->
                val nextCollapsed = scrollChromeTracker.onScrollChanged(
                    scrollY = scrollY,
                    nowElapsedMs = SystemClock.elapsedRealtime(),
                )
                if (nextCollapsed != null) {
                    bridge.emitChromeCollapsed(nextCollapsed)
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
        if (!loadTracker.onMainFramePageStarted(url)) {
            recordLastUrl(url)
            return
        }
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        isLoadingPage = true
        currentProgress = 0.1
        scrollChromeTracker.onProgrammaticNavigation()
        recordLastUrl(url)
        bridge.resetFindState()
        bridge.emitFavicon(null)
        bridge.pushNavigationState()
    }

    override fun onMainFramePageFinished(url: String?) {
        isLoadingPage = false
        currentProgress = 1.0
        swipeRefreshLayout.isRefreshing = false
        recordLastUrl(url)
        if (loadTracker.onMainFramePageFinished()) {
            poolEntry?.let { entry ->
                if (!entry.released && entry.owner === this) {
                    entry.lastLoadFailed = false
                }
            }
            consecutiveRenderReloads = 0
            bridge.pushNavigationState()
        }
    }

    override fun onVisitedHistoryUpdated(url: String?) {
        recordLastUrl(url)
        val matchedPendingFragment =
            pendingFragmentTargetUrl != null &&
                TunnBrowserPolicies.isSameNormalizedUrl(url, pendingFragmentTargetUrl)
        if (matchedPendingFragment) {
            pendingFragmentTargetUrl = null
        }
        if (!loadTracker.mainFrameLoadFailed) {
            if (reusedInitCoordinator.awaitingFragmentNavPush) {
                reusedInitCoordinator.onVisitedHistoryUpdated(url)
            } else if (matchedPendingFragment) {
                bridge.pushNavigationState()
            }
        }
    }

    override fun onMainFrameLoadError(url: String, code: Long, message: String) {
        handleMainFrameLoadError(url = url, code = code, message = message, fromHttpError = false)
    }

    override fun onMainFrameHttpLoadError(url: String, code: Long, message: String) {
        handleMainFrameLoadError(url = url, code = code, message = message, fromHttpError = true)
    }

    private fun handleMainFrameLoadError(
        url: String,
        code: Long,
        message: String,
        fromHttpError: Boolean,
    ) {
        loadTracker.onMainFrameLoadError(url = url, fromHttpError = fromHttpError)
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.lastLoadFailed = true
            }
        }
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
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
        if (!loadTracker.mainFrameLoadFailed) {
            bridge.pushNavigationState()
        }
    }

    override fun onTitleReceived() {
        if (!loadTracker.mainFrameLoadFailed) {
            bridge.pushNavigationState()
        }
    }

    override fun onFaviconReceived(iconDataUrl: String?) {
        bridge.emitFavicon(iconDataUrl)
    }

    override fun onOpenNewTab(url: String) {
        bridge.emitOpenNewTab(url)
    }

    override fun onShowFileChooser(
        filePathCallback: ValueCallback<Array<Uri>>?,
        params: WebChromeClient.FileChooserParams?,
    ): Boolean {
        if (disposed || filePathCallback == null) return false
        return fileChooser?.openFileChooser(
            filePathCallback = filePathCallback,
            params = params,
            owner = webView,
        ) ?: false
    }

    private fun handleOpenNewTabRequest(url: String) {
        TunnBrowserWebView.dispatchOpenNewTab(
            url = url,
            openNewTab = bridge::emitOpenNewTab,
            openExternal = ::openExternalUri,
        )
    }

    // MARK: - TunnBrowserBridgeTarget

    override fun requestLoadUrl(url: String) {
        TunnBrowserWebView.handleRequestLoadUrl(
            url = url,
            onAllowInWebView = { allowedUrl ->
                // An explicit navigation to an allowed in-WebView URL starts with a
                // fresh render-process reload budget so an earlier crash loop on
                // another page does not suppress automatic recovery here.
                consecutiveRenderReloads = 0
                lastRenderReloadElapsedMs = 0L
                recordLastUrl(allowedUrl)
            },
            requestLoadOrQueue = proxyController::requestLoadOrQueue,
            openExternal = ::openExternalUri,
        )
    }

    override fun onHistoryNavigation() {
        loadTracker.onExplicitNavigationStart()
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        reusedInitCoordinator.reset()
    }

    override fun requestReload() {
        if (disposed) return
        loadTracker.onExplicitNavigationStart()
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        consecutiveRenderReloads = 0
        lastRenderReloadElapsedMs = 0L
        val currentUrl = webView.url?.takeIf { it.isNotEmpty() }
        if (currentUrl != null) {
            webView.reload()
        } else {
            val fallbackUrl = lastRequestedUrl?.takeIf { it.isNotEmpty() }
                ?: poolEntry?.lastUrl?.takeIf { it.isNotEmpty() }
            if (fallbackUrl != null) {
                requestLoadUrl(fallbackUrl)
            } else {
                webView.reload()
            }
        }
    }

    override fun stopRefreshing() {
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        swipeRefreshLayout.isRefreshing = false
    }

    override fun applyPageZoom(zoom: Double) {
        pageZoom = TunnBrowserPolicies.clampPageZoom(zoom)
        webView.settings.textZoom = TunnBrowserPolicies.pageZoomToTextZoom(pageZoom)
    }

    override fun updateProxyConfig(
        proxy: BridgeBrowserProxyConfig,
        onComplete: (Throwable?) -> Unit,
    ) {
        proxyController.updateProxy(proxy, onComplete)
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
        val lastUrl = crashed.url?.takeIf { it.isNotEmpty() }
            ?: lastRequestedUrl?.takeIf { it.isNotEmpty() }
            ?: poolEntry?.lastUrl?.takeIf { it.isNotEmpty() }
        if (!lastUrl.isNullOrEmpty()) {
            lastRequestedUrl = lastUrl
        }
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        reusedInitCoordinator.reset()
        swipeRefreshLayout.removeView(crashed)
        TunnBrowserViewPool.teardownWebView(crashed)
        swipeRefreshLayout.isRefreshing = false
        isLoadingPage = false
        dialogs.dismissActive()
        fileChooser?.cancelPending(owner = crashed)
        webChromeClient?.cancelPendingPopups()
        webChromeClient = null
        bridge.resetInteractiveState()
        scrollChromeTracker.reset(scrollY = 0, collapsed = false)
        loadTracker.onExplicitNavigationStart()

        val fresh = createWebView()
        installClients(fresh)
        webView = fresh
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.webView = fresh
                entry.dead = false
                entry.hasLoadedOnce = false
                entry.lastLoadFailed = false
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
                proxyController.reapplyForRecovery(lastUrl)
            }
        }
        bridge.pushNavigationState()
        return true
    }

    private fun recordLastUrl(url: String?) {
        if (url.isNullOrEmpty()) return
        lastRequestedUrl = url
        poolEntry?.let { entry ->
            if (!entry.released && entry.owner === this) {
                entry.lastUrl = url
            }
        }
    }

    private fun issueLoad(url: String) {
        TunnBrowserWebView.dispatchLoadUrl(
            url = url,
            loadInWebView = { targetUrl ->
                recordLastUrl(targetUrl)
                poolEntry?.let { entry ->
                    if (!entry.released && entry.owner === this) {
                        entry.hasLoadedOnce = true
                    }
                }
                poolLog("issueLoad tabId=${poolEntry?.tabId} url=$targetUrl")
                val hadLoadError = loadTracker.mainFrameLoadFailed
                val committedUrl = webView.url?.takeIf { it.isNotEmpty() }
                TunnBrowserWebView.executeInWebViewLoad(
                    targetUrl = targetUrl,
                    committedUrl = committedUrl,
                    pendingFragmentTargetUrl = pendingFragmentTargetUrl,
                    hasInFlightNavigation = isLoadingPage,
                    hasLoadError = hadLoadError,
                    onNoop = {
                        reusedInitCoordinator.onLoadIssued(targetUrl)
                        if (pendingFragmentTargetUrl == null &&
                            !reusedInitCoordinator.awaitingFragmentNavPush
                        ) {
                            bridge.pushNavigationState()
                        }
                    },
                    onReplaceFragment = { hash ->
                        loadTracker.onExplicitNavigationStart()
                        pendingFragmentTargetUrl = targetUrl
                        val generation = ++fragmentNavigationGeneration
                        TunnBrowserWebView.replaceFragmentInWebView(
                            targetUrl = targetUrl,
                            hash = hash,
                            isCurrentGeneration = {
                                !disposed && fragmentNavigationGeneration == generation
                            },
                            clearPendingIfMatching = { urlToClear ->
                                if (pendingFragmentTargetUrl == urlToClear) {
                                    pendingFragmentTargetUrl = null
                                }
                            },
                            evaluateJavascript = { script, onResult ->
                                webView.evaluateJavascript(script, onResult)
                            },
                            liveUrlProvider = { webView.url },
                            loadUrlFallback = { fallbackUrl ->
                                webView.loadUrl(fallbackUrl)
                            },
                            reusedInitCoordinator = reusedInitCoordinator,
                            pushNavigationState = bridge::pushNavigationState,
                        )
                    },
                    onLoadRequest = { requestUrl ->
                        loadTracker.onExplicitNavigationStart()
                        pendingFragmentTargetUrl = null
                        val generation = ++fragmentNavigationGeneration
                        TunnBrowserWebView.executeLoadRequestInWebView(
                            requestUrl = requestUrl,
                            committedUrl = committedUrl,
                            hadLoadError = hadLoadError,
                            isCurrentGeneration = {
                                !disposed && fragmentNavigationGeneration == generation
                            },
                            reload = { webView.reload() },
                            evaluateJavascript = { script, onResult ->
                                webView.evaluateJavascript(script, onResult)
                            },
                            loadUrl = { fallbackUrl ->
                                webView.loadUrl(fallbackUrl)
                            },
                            onLoadDispatched = { dispatchedUrl ->
                                reusedInitCoordinator.onLoadIssued(dispatchedUrl)
                            },
                        )
                    },
                )
            },
            openExternal = ::openExternalUri,
        )
    }

    private fun installFragmentTransitionCover(colorArgb: Int) {
        dismissFragmentTransitionCover()
        val generation = ++fragmentTransitionGeneration
        val cover = View(context).apply {
            setBackgroundColor(colorArgb)
            isClickable = true
            isFocusable = false
        }
        rootContainer.addView(
            cover,
            FrameLayout.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            ),
        )
        fragmentTransitionCoverView = cover
        val fallback = Runnable {
            if (!disposed && fragmentTransitionGeneration == generation) {
                reusedInitCoordinator.onRevealComplete()
            }
        }
        fragmentTransitionFallbackRunnable = fallback
        mainHandler.postDelayed(fallback, FRAGMENT_TRANSITION_FALLBACK_TIMEOUT_MS)
    }

    private fun scheduleFragmentTransitionReveal() {
        val generation = fragmentTransitionGeneration
        val requestId = ++visualStateCallbackRequestId
        val commitReveal = {
            if (!disposed && fragmentTransitionGeneration == generation) {
                try {
                    webView.postVisualStateCallback(
                        requestId,
                        object : WebView.VisualStateCallback() {
                            override fun onComplete(completedRequestId: Long) {
                                if (!disposed && fragmentTransitionGeneration == generation) {
                                    reusedInitCoordinator.onRevealComplete()
                                }
                            }
                        },
                    )
                } catch (_: Throwable) {
                    if (!disposed && fragmentTransitionGeneration == generation) {
                        reusedInitCoordinator.onRevealComplete()
                    }
                }
            }
        }
        try {
            webView.evaluateJavascript(
                "requestAnimationFrame(() => requestAnimationFrame(() => true))",
            ) {
                if (!disposed && fragmentTransitionGeneration == generation) {
                    rootContainer.postOnAnimation {
                        if (!disposed && fragmentTransitionGeneration == generation) {
                            rootContainer.postOnAnimation {
                                commitReveal()
                            }
                        }
                    }
                }
            }
        } catch (_: Throwable) {
            commitReveal()
        }
    }

    private fun dismissFragmentTransitionCover() {
        fragmentTransitionGeneration += 1
        fragmentTransitionFallbackRunnable?.let { mainHandler.removeCallbacks(it) }
        fragmentTransitionFallbackRunnable = null
        fragmentTransitionCoverView?.let { cover ->
            rootContainer.removeView(cover)
        }
        fragmentTransitionCoverView = null
    }

    override fun getView(): View = rootContainer

    override fun dispose() {
        // A view that handed its web view to a replacement has already been
        // unbound, and Flutter calls this at most once per view id.
        if (disposed) return
        disposed = true
        pendingFragmentTargetUrl = null
        fragmentNavigationGeneration += 1
        reusedInitCoordinator.reset()
        proxyController.clearPendingLoad()
        dialogs.dismissActive()
        fileChooser?.cancelPending(owner = webView)
        webChromeClient?.cancelPendingPopups()
        webChromeClient = null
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

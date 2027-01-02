package sh.tunn.app

import java.net.URI
import java.util.Locale
import kotlin.math.abs
import org.json.JSONTokener

internal enum class BrowserSchemeDecision {
    ALLOW_IN_WEBVIEW,
    OPEN_EXTERNALLY,
    BLOCK,
}

internal sealed class BrowserLoadUrlAction {
    object Noop : BrowserLoadUrlAction()
    data class ReplaceFragment(val hash: String) : BrowserLoadUrlAction()
    object LoadRequest : BrowserLoadUrlAction()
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

internal data class RenderReloadDecision(
    val shouldReload: Boolean,
    val nextConsecutiveReloads: Int,
    val nextLastReloadElapsedMs: Long,
)

/**
 * Tracks directional scroll distance (scaled to density-independent pixels) and
 * emits `chromeCollapsed` transitions matching iOS `BrowserScrollChromeTracker`:
 * collapses once downward user scrolling exceeds [COLLAPSE_THRESHOLD_DP] (28dp),
 * expands once upward user scrolling exceeds [EXPAND_THRESHOLD_DP] (16dp) or
 * reaches the top (`scrollY <= 0`), resets accumulation on direction reversal,
 * and ignores programmatic scrolls (page load, find-in-page, JS `scrollTo`).
 */
internal class BrowserScrollChromeTracker(
    private val density: Float = 1f,
    private val touchSlopPx: Float = 0f,
    private val flingContinuationWindowMs: Long = DEFAULT_FLING_CONTINUATION_WINDOW_MS,
    chromeCollapsed: Boolean = false,
    var lastScrollY: Int = 0,
) {
    companion object {
        const val COLLAPSE_THRESHOLD_DP = 28f
        const val EXPAND_THRESHOLD_DP = 16f
        const val DEFAULT_FLING_CONTINUATION_WINDOW_MS = 250L
    }

    var chromeCollapsed: Boolean = chromeCollapsed
        private set

    var scrollAccumulatorPx: Float = 0f
        private set

    private var isTouching: Boolean = false
    private var touchDownY: Float = 0f
    private var hasDragged: Boolean = false
    private var inUserScrollGesture: Boolean = false
    private var lastUserScrollEventMs: Long = Long.MIN_VALUE

    private val effectiveDensity: Float
        get() = if (density.isFinite() && density > 0f) density else 1f

    private val collapseThresholdPx: Float
        get() = COLLAPSE_THRESHOLD_DP * effectiveDensity

    private val expandThresholdPx: Float
        get() = EXPAND_THRESHOLD_DP * effectiveDensity

    fun reset(scrollY: Int = 0, collapsed: Boolean = false) {
        lastScrollY = scrollY
        chromeCollapsed = collapsed
        scrollAccumulatorPx = 0f
        isTouching = false
        hasDragged = false
        inUserScrollGesture = false
        lastUserScrollEventMs = Long.MIN_VALUE
    }

    fun onTouchDown(y: Float) {
        isTouching = true
        touchDownY = y
        hasDragged = false
        inUserScrollGesture = false
    }

    fun onTouchMove(y: Float, nowElapsedMs: Long) {
        isTouching = true
        if (!hasDragged && abs(y - touchDownY) >= touchSlopPx) {
            hasDragged = true
            inUserScrollGesture = true
            lastUserScrollEventMs = nowElapsedMs
        }
    }

    fun onTouchUp(nowElapsedMs: Long) {
        isTouching = false
        if (hasDragged) {
            inUserScrollGesture = true
            lastUserScrollEventMs = nowElapsedMs
        } else {
            inUserScrollGesture = false
        }
        hasDragged = false
    }

    fun onTouchCancel() {
        isTouching = false
        hasDragged = false
        inUserScrollGesture = false
    }

    fun onProgrammaticNavigation() {
        scrollAccumulatorPx = 0f
        isTouching = false
        hasDragged = false
        inUserScrollGesture = false
        lastUserScrollEventMs = Long.MIN_VALUE
    }

    /**
     * Handles a WebView `onScrollChange` callback using tracked touch/fling
     * state to distinguish user scrolls from programmatic scrolls.
     */
    fun onScrollChanged(scrollY: Int, nowElapsedMs: Long): Boolean? {
        val isUserScroll = when {
            isTouching -> {
                hasDragged = true
                inUserScrollGesture = true
                lastUserScrollEventMs = nowElapsedMs
                true
            }
            inUserScrollGesture &&
                lastUserScrollEventMs != Long.MIN_VALUE &&
                (nowElapsedMs - lastUserScrollEventMs) in 0L..flingContinuationWindowMs -> {
                lastUserScrollEventMs = nowElapsedMs
                true
            }
            else -> {
                inUserScrollGesture = false
                false
            }
        }
        return handleScroll(scrollY = scrollY, isUserScroll = isUserScroll)
    }

    /**
     * Pure scroll step mirroring iOS `BrowserScrollChromeTracker.handleScroll`.
     * Returns the new `chromeCollapsed` state only when a transition occurred.
     */
    fun handleScroll(scrollY: Int, isUserScroll: Boolean): Boolean? {
        if (!isUserScroll) {
            lastScrollY = scrollY
            scrollAccumulatorPx = 0f
            return null
        }
        val delta = (scrollY - lastScrollY).toFloat()
        lastScrollY = scrollY

        if (scrollY <= 0) {
            scrollAccumulatorPx = 0f
            return transition(false)
        }

        if ((delta > 0f && scrollAccumulatorPx < 0f) ||
            (delta < 0f && scrollAccumulatorPx > 0f)
        ) {
            scrollAccumulatorPx = 0f
        }
        scrollAccumulatorPx += delta

        return when {
            scrollAccumulatorPx > collapseThresholdPx -> {
                scrollAccumulatorPx = 0f
                transition(true)
            }
            scrollAccumulatorPx < -expandThresholdPx -> {
                scrollAccumulatorPx = 0f
                transition(false)
            }
            else -> null
        }
    }

    private fun transition(collapsed: Boolean): Boolean? {
        if (chromeCollapsed == collapsed) return null
        chromeCollapsed = collapsed
        return collapsed
    }
}

/**
 * Pure, JVM-testable policies and data transformations for the Android
 * in-app browser.
 */
internal object TunnBrowserPolicies {
    const val MAX_CONSECUTIVE_RENDER_RELOADS = 2
    const val PROXY_ERROR_HEADER = "X-Tunn-Proxy-Error"
    const val HTTP_BAD_GATEWAY = 502
    const val RENDER_RELOAD_WINDOW_MS = 30_000L

    const val MIN_PAGE_ZOOM = 0.5
    const val MAX_PAGE_ZOOM = 3.0

    private val ALLOWED_IN_WEBVIEW_SCHEMES =
        setOf("http", "https", "about", "data", "blob", "javascript")
    private val ALLOWED_EXTERNAL_SCHEMES = setOf("mailto", "tel", "sms")

    fun schemeDecision(scheme: String?): BrowserSchemeDecision {
        val normalized = scheme?.lowercase(Locale.ROOT) ?: return BrowserSchemeDecision.ALLOW_IN_WEBVIEW
        return when (normalized) {
            in ALLOWED_IN_WEBVIEW_SCHEMES -> BrowserSchemeDecision.ALLOW_IN_WEBVIEW
            in ALLOWED_EXTERNAL_SCHEMES -> BrowserSchemeDecision.OPEN_EXTERNALLY
            else -> BrowserSchemeDecision.BLOCK
        }
    }

    /**
     * Validates a URL passed to `TunnBrowserHostApi.loadUrl`, rejecting empty,
     * whitespace-containing, or malformed URIs (and `http`/`https` URIs with no
     * authority) so Android rejects bad URLs with `bad-url` just like iOS.
     */
    fun isValidLoadUrl(url: String): Boolean {
        if (url.isBlank() || url.any { it.isWhitespace() }) return false
        val parsed = runCatching { URI(url) }.getOrNull() ?: return false
        val scheme = parsed.scheme ?: return false
        if (scheme.isEmpty()) return false
        if ((scheme.equals("http", ignoreCase = true) || scheme.equals("https", ignoreCase = true)) &&
            parsed.host.isNullOrBlank() &&
            parsed.rawAuthority.isNullOrBlank()
        ) {
            return false
        }
        return true
    }

    /**
     * Returns `true` iff both URLs are valid `http`/`https` URLs with identical
     * origin (scheme, host, effective port, userInfo), normalized path, and
     * query (ignoring `#` fragments).
     */
    fun isSameDocumentBase(lhs: String?, rhs: String?): Boolean =
        sameDocumentUris(lhs, rhs) != null

    /**
     * Returns `true` iff both URLs are valid `http`/`https` URLs with identical
     * origin, normalized path, query, and `#` fragment.
     */
    fun isSameNormalizedUrl(lhs: String?, rhs: String?): Boolean {
        val (current, target) = sameDocumentUris(lhs, rhs) ?: return false
        return current.rawFragment == target.rawFragment
    }

    /**
     * Returns `true` iff both URLs are valid `http`/`https` URLs with identical
     * origin (scheme, host, effective port, userInfo), path, and query, AND
     * [targetUrl] has a non-empty `#` fragment that differs from [currentUrl]'s
     * fragment.
     *
     * Matches iOS `BrowserNavigationPolicy.isSameDocumentFragmentChange`.
     */
    fun isSameDocumentFragmentChange(currentUrl: String?, targetUrl: String?): Boolean {
        val (current, target) = sameDocumentUris(currentUrl, targetUrl) ?: return false
        val targetFragment = target.rawFragment
        if (targetFragment.isNullOrEmpty()) return false
        return current.rawFragment != targetFragment
    }

    /**
     * Classifies an allowed in-WebView `loadUrl` request against the live
     * WebView's committed/in-flight URL state, mirroring iOS
     * `BrowserNavigationPolicy.classifyLoadUrl`:
     * - [BrowserLoadUrlAction.Noop]: [targetUrl] is already committed (or
     *   already in flight as a same-document fragment switch) with no error or
     *   in-flight full navigation.
     * - [BrowserLoadUrlAction.ReplaceFragment]: [targetUrl] differs only in a
     *   non-empty `#` fragment from the live committed `http`/`https` document.
     * - [BrowserLoadUrlAction.LoadRequest]: full navigation required.
     */
    fun classifyLoadUrl(
        targetUrl: String,
        committedUrl: String?,
        pendingFragmentTargetUrl: String? = null,
        hasInFlightNavigation: Boolean = false,
        hasLoadError: Boolean = false,
    ): BrowserLoadUrlAction {
        if (hasLoadError || hasInFlightNavigation) {
            return BrowserLoadUrlAction.LoadRequest
        }
        if (committedUrl.isNullOrEmpty()) {
            return BrowserLoadUrlAction.LoadRequest
        }
        val effectiveCurrentUrl =
            pendingFragmentTargetUrl?.takeIf { it.isNotEmpty() } ?: committedUrl
        if (isSameNormalizedUrl(effectiveCurrentUrl, targetUrl)) {
            return BrowserLoadUrlAction.Noop
        }
        if (isSameDocumentBase(committedUrl, targetUrl) &&
            (isSameDocumentFragmentChange(committedUrl, targetUrl) ||
                isSameDocumentFragmentChange(effectiveCurrentUrl, targetUrl))
        ) {
            val hash = hashFragment(targetUrl)
            if (hash.isNotEmpty()) {
                return BrowserLoadUrlAction.ReplaceFragment(hash)
            }
        }
        return BrowserLoadUrlAction.LoadRequest
    }

    private fun sameDocumentUris(currentUrl: String?, targetUrl: String?): Pair<URI, URI>? {
        if (currentUrl.isNullOrEmpty() || targetUrl.isNullOrEmpty()) return null
        if (!isValidLoadUrl(currentUrl) || !isValidLoadUrl(targetUrl)) return null
        val current = runCatching { URI(currentUrl) }.getOrNull() ?: return null
        val target = runCatching { URI(targetUrl) }.getOrNull() ?: return null
        if (current.isOpaque || target.isOpaque) return null
        val currentScheme = current.scheme?.lowercase(Locale.ROOT) ?: return null
        val targetScheme = target.scheme?.lowercase(Locale.ROOT) ?: return null
        if (currentScheme != targetScheme) return null
        if (currentScheme != "http" && currentScheme != "https") return null
        val currentHost = current.host?.lowercase(Locale.ROOT)?.takeIf { it.isNotEmpty() } ?: return null
        val targetHost = target.host?.lowercase(Locale.ROOT)?.takeIf { it.isNotEmpty() } ?: return null
        if (currentHost != targetHost) return null
        if (effectivePort(current.port, currentScheme) != effectivePort(target.port, targetScheme)) {
            return null
        }
        if (current.rawUserInfo != target.rawUserInfo) return null
        val currentPath = current.rawPath.orEmpty().ifEmpty { "/" }
        val targetPath = target.rawPath.orEmpty().ifEmpty { "/" }
        if (currentPath != targetPath) return null
        if (current.rawQuery != target.rawQuery) return null
        return current to target
    }

    /**
     * Extracts the `#`-prefixed raw fragment from [url], or `""` when absent or invalid.
     */
    fun hashFragment(url: String?): String {
        if (url.isNullOrEmpty() || !isValidLoadUrl(url)) return ""
        val parsed = runCatching { URI(url) }.getOrNull() ?: return ""
        val fragment = parsed.rawFragment
        return if (fragment.isNullOrEmpty()) "" else "#$fragment"
    }

    /**
     * Parses Flutter's `Color.toARGB32()` (`0xAARRGGBB`, unsigned 32-bit int
     * delivered via `StandardMessageCodec` as `Int` or `Long`) into an Android
     * `@ColorInt` `Int`, or returns `null` when absent or malformed.
     */
    fun parseBackgroundColorArgb(raw: Any?): Int? {
        val value: Long = when (raw) {
            is Int -> raw.toLong()
            is Long -> raw
            is Short -> raw.toLong()
            is Byte -> raw.toLong()
            else -> return null
        }
        if (value !in 0L..0xFFFFFFFFL) return null
        return value.toInt()
    }

    /**
     * Returns `true` iff a transient sibling transition cover should mask stale
     * pixels on a reused WebView: ONLY when the view is reused, has a valid
     * proxy config, a visible `backgroundColor` was provided (`alpha > 0`), and
     * [targetUrl] is a same-document `#` fragment change from [currentUrl].
     */
    fun shouldShowFragmentTransitionCover(
        reused: Boolean,
        hasValidProxy: Boolean,
        currentUrl: String?,
        targetUrl: String?,
        backgroundColorArgb: Int?,
    ): Boolean {
        if (!reused || !hasValidProxy || backgroundColorArgb == null) return false
        if ((backgroundColorArgb ushr 24) == 0) return false
        return isSameDocumentFragmentChange(currentUrl = currentUrl, targetUrl = targetUrl)
    }

    private fun effectivePort(port: Int, scheme: String): Int = when {
        port >= 0 -> port
        scheme == "http" -> 80
        scheme == "https" -> 443
        else -> -1
    }

    /**
     * Trims and validates [proxy] for `TunnBrowserHostApi.updateProxy`.
     *
     * - An empty (or whitespace-only) host paired with port `0` is the explicit
     *   clear-proxy sentinel used when System VPN mode takes over routing.
     * - Any non-empty host without interior whitespace paired with a port in
     *   `1..65535` returns the normalized config with trimmed host.
     * - All other inputs return `null` so callers reject them with `bad-proxy`.
     */
    fun validateProxyConfig(proxy: BridgeBrowserProxyConfig): BridgeBrowserProxyConfig? {
        val trimmedHost = proxy.host.trim()
        if (trimmedHost.isEmpty() && proxy.port == 0L) {
            return BridgeBrowserProxyConfig(host = "", port = 0L)
        }
        if (trimmedHost.isEmpty() || trimmedHost.any { it.isWhitespace() }) {
            return null
        }
        if (proxy.port !in 1L..65535L) {
            return null
        }
        return BridgeBrowserProxyConfig(host = trimmedHost, port = proxy.port)
    }

    /**
     * Formats a validated proxy host/port pair into a Chromium `ProxyConfig`
     * HTTP proxy rule URL (e.g. `"http://127.0.0.1:8080"` or `"http://[::1]:8080"`).
     *
     * Returns `null` for the explicit clear-proxy sentinel `("", 0)` and for any
     * invalid host/port configuration. Unbracketed IPv6 literals (hosts containing
     * `:` not already wrapped in `[...]`) are bracketed once so Chromium's
     * `ProxyController.setProxyOverride` accepts them without double-bracketing.
     */
    fun formatProxyRuleUrl(host: String, port: Int): String? {
        val validated = validateProxyConfig(
            BridgeBrowserProxyConfig(host = host, port = port.toLong()),
        ) ?: return null
        if (validated.host.isEmpty() && validated.port == 0L) {
            return null
        }
        val rawHost = validated.host
        val formattedHost = when {
            rawHost.contains('[') || rawHost.contains(']') -> {
                if (!rawHost.startsWith('[') || !rawHost.endsWith(']') || rawHost.length <= 2) {
                    return null
                }
                val inner = rawHost.substring(1, rawHost.length - 1)
                if (inner.contains('[') || inner.contains(']') || !inner.contains(':')) {
                    return null
                }
                rawHost
            }
            rawHost.contains(':') -> "[$rawHost]"
            else -> rawHost
        }
        return "http://$formattedHost:${validated.port}"
    }

    fun evaluateRenderProcessReload(
        nowElapsedMs: Long,
        lastReloadElapsedMs: Long,
        consecutiveReloads: Int,
    ): RenderReloadDecision {
        val cooledDown =
            lastReloadElapsedMs == 0L ||
                (nowElapsedMs - lastReloadElapsedMs) > RENDER_RELOAD_WINDOW_MS
        val baseline = if (cooledDown) 0 else consecutiveReloads
        return if (baseline < MAX_CONSECUTIVE_RENDER_RELOADS) {
            RenderReloadDecision(
                shouldReload = true,
                nextConsecutiveReloads = baseline + 1,
                nextLastReloadElapsedMs = nowElapsedMs,
            )
        } else {
            RenderReloadDecision(
                shouldReload = false,
                nextConsecutiveReloads = baseline,
                nextLastReloadElapsedMs = lastReloadElapsedMs,
            )
        }
    }

    fun clampPageZoom(zoom: Double): Double = zoom.coerceIn(MIN_PAGE_ZOOM, MAX_PAGE_ZOOM)

    fun pageZoomToTextZoom(zoom: Double): Int = (clampPageZoom(zoom) * 100.0).toInt()

    fun textZoomToPageZoom(textZoom: Int): Double = clampPageZoom(textZoom / 100.0)

    fun normalizeProgress(progressPercent: Int): Double = progressPercent.coerceIn(0, 100) / 100.0

    fun activeFindMatch(activeMatchOrdinal: Int, numberOfMatches: Int): Int =
        if (numberOfMatches > 0) activeMatchOrdinal + 1 else 0

    fun decodeEvaluateJavascriptResult(raw: String?): String? = when {
        raw == null || raw == "null" -> null
        raw.startsWith("\"") && raw.endsWith("\"") ->
            runCatching { JSONTokener(raw).nextValue()?.toString() }
                .getOrDefault(raw)
        else -> raw
    }

    /**
     * Parses the optional `pullToRefreshEnabled` creation param from Flutter's
     * `StandardMessageCodec`, defaulting to `true` when omitted or non-boolean.
     */
    fun parsePullToRefreshEnabled(raw: Any?): Boolean = (raw as? Boolean) ?: true

    fun dialogTitleForHost(host: String?): String =
        if (!host.isNullOrEmpty()) host else "Page"

    /**
     * Returns `true` when an HTTP error response received by Android WebView is a
     * local tunn proxy-generated 502 Bad Gateway (e.g. upstream service down or
     * restarting) rather than a reachable upstream app's own error page.
     */
    fun isProxyGatewayHttpError(
        url: String?,
        statusCode: Int,
        responseHeaders: Map<String, String>?,
        mimeType: String?,
    ): Boolean {
        if (statusCode != HTTP_BAD_GATEWAY) return false
        if (hasProxyErrorHeader(responseHeaders)) return true
        return isTunnHostUrl(url) && isPlainTextResponse(mimeType, responseHeaders)
    }

    private fun hasProxyErrorHeader(responseHeaders: Map<String, String>?): Boolean {
        if (responseHeaders.isNullOrEmpty()) return false
        return responseHeaders.entries.any { (key, value) ->
            key.equals(PROXY_ERROR_HEADER, ignoreCase = true) && value.trim() == "1"
        }
    }

    private fun isTunnHostUrl(url: String?): Boolean {
        if (url.isNullOrBlank()) return false
        val parsed = runCatching { URI(url.trim()) }.getOrNull() ?: return false
        val host = parsed.host?.lowercase(Locale.ROOT)?.trimEnd('.') ?: return false
        return host.endsWith(".tunn") && host.length > ".tunn".length
    }

    private fun isPlainTextMediaType(value: String?): Boolean {
        val mediaType = value?.substringBefore(';')?.trim() ?: return false
        return mediaType.equals("text/plain", ignoreCase = true)
    }

    private fun isPlainTextResponse(
        mimeType: String?,
        responseHeaders: Map<String, String>?,
    ): Boolean {
        if (isPlainTextMediaType(mimeType)) return true
        val contentType = responseHeaders?.entries?.firstOrNull { (key, _) ->
            key.equals("Content-Type", ignoreCase = true)
        }?.value
        return isPlainTextMediaType(contentType)
    }
}

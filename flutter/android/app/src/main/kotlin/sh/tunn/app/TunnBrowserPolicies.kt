package sh.tunn.app

import java.net.URI
import java.util.Locale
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

internal data class RenderReloadDecision(
    val shouldReload: Boolean,
    val nextConsecutiveReloads: Int,
    val nextLastReloadElapsedMs: Long,
)

/**
 * Pure, JVM-testable policies and data transformations for the Android
 * in-app Dev Preview browser.
 */
internal object TunnBrowserPolicies {
    const val MAX_CONSECUTIVE_PROXY_AUTH_FAILURES = 2
    const val MAX_CONSECUTIVE_RENDER_RELOADS = 2
    const val RENDER_RELOAD_WINDOW_MS = 30_000L
    const val LOCAL_PROXY_REALM = "tunn.sh"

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

    fun isLocalProxyHost(host: String?, proxyHost: String, proxyPort: Int): Boolean {
        if (proxyHost.isEmpty() || host.isNullOrEmpty()) return false
        return host == proxyHost || (proxyPort > 0 && host == "$proxyHost:$proxyPort")
    }

    fun shouldProceedProxyAuth(
        host: String?,
        realm: String?,
        proxyHost: String,
        proxyPort: Int,
        proxyUser: String,
        consecutiveFailures: Int,
    ): Boolean {
        val isLocalProxy = isLocalProxyHost(host, proxyHost, proxyPort) && realm == LOCAL_PROXY_REALM
        return isLocalProxy &&
            proxyUser.isNotEmpty() &&
            consecutiveFailures < MAX_CONSECUTIVE_PROXY_AUTH_FAILURES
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

    fun nextChromeCollapsed(
        scrollY: Int,
        lastScrollY: Int,
        currentlyCollapsed: Boolean,
    ): Boolean {
        val dy = scrollY - lastScrollY
        return when {
            scrollY <= 16 -> false
            dy > 24 -> true
            dy < -16 -> false
            else -> currentlyCollapsed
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

    fun dialogTitleForHost(host: String?): String =
        if (!host.isNullOrEmpty()) host else "Page"
}

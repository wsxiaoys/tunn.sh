package sh.tunn.app

import org.junit.Assert.assertEquals
import org.junit.Assert.assertFalse
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Test

class TunnBrowserPoliciesTest {

    @Test
    fun isValidLoadUrlMatchesIosBadUrlValidation() {
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("http://laptop.tunn:8080"))
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("https://example.com/path?a=1#frag"))
        assertTrue(TunnBrowserPolicies.isValidLoadUrl("about:blank"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl(""))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("   "))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("http://"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("https://example.com/a b"))
        assertFalse(TunnBrowserPolicies.isValidLoadUrl("no-scheme"))
    }

    @Test
    fun isSameDocumentFragmentChangeDetectsOnlySameDocumentNonEmptyFragmentChanges() {
        // Same origin + path + query with different non-empty `#` fragment -> true.
        assertTrue(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark",
            ),
        )
        // Missing fragment on current -> non-empty fragment on target -> true.
        assertTrue(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark",
            ),
        )
        // Case-insensitive scheme/host and default port normalization -> true.
        assertTrue(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "HTTP://Workstation-A.tunn:80/?embed=1#pane-a",
                targetUrl = "http://workstation-a.tunn/?embed=1#pane-b",
            ),
        )
        assertTrue(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "https://example.test:443/app?x=1#a",
                targetUrl = "https://example.test/app?x=1#b",
            ),
        )
        // IPv6 literal host -> true.
        assertTrue(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://[::1]:7318/?embed=1#/pane/a",
                targetUrl = "http://[::1]:7318/?embed=1#/pane/b",
            ),
        )

        // Identical URL (including identical `#` fragment) -> false.
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark",
            ),
        )

        // Empty or missing target fragment -> false.
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1#",
            ),
        )

        // Differing path, query, host, port, scheme, or userinfo -> false.
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/a?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/b?embed=1#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/?embed=2#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-b.tunn:7318/?embed=1#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7319/?embed=1#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn/?embed=1#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://workstation-a.tunn/?embed=1#/pane/a",
                targetUrl = "https://workstation-a.tunn/?embed=1#/pane/b",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                currentUrl = "http://user@workstation-a.tunn:7318/?embed=1#/pane/a",
                targetUrl = "http://workstation-a.tunn:7318/?embed=1#/pane/b",
            ),
        )

        // Null, empty, invalid, or non-http(s) URLs -> false.
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange(null, "http://a.test/#b"))
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange("http://a.test/#a", null))
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange("", "http://a.test/#b"))
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange("http://", "http://a.test/#b"))
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange("about:blank#a", "about:blank#b"))
        assertFalse(
            TunnBrowserPolicies.isSameDocumentFragmentChange(
                "data:text/html,one#a",
                "data:text/html,two#b",
            ),
        )
        assertFalse(TunnBrowserPolicies.isSameDocumentFragmentChange("file:///a#1", "file:///a#2"))
    }

    @Test
    fun evaluateRenderProcessReloadCapsConsecutiveReloadsAndResetsAfterCooldown() {
        val first = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 1_000L,
            lastReloadElapsedMs = 0L,
            consecutiveReloads = 0,
        )
        assertTrue(first.shouldReload)
        assertEquals(1, first.nextConsecutiveReloads)
        assertEquals(1_000L, first.nextLastReloadElapsedMs)

        val second = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L,
            lastReloadElapsedMs = first.nextLastReloadElapsedMs,
            consecutiveReloads = first.nextConsecutiveReloads,
        )
        assertTrue(second.shouldReload)
        assertEquals(2, second.nextConsecutiveReloads)
        assertEquals(5_000L, second.nextLastReloadElapsedMs)

        // Third crash within the 30s window must not reload (breaks crash loop).
        val third = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS,
            lastReloadElapsedMs = second.nextLastReloadElapsedMs,
            consecutiveReloads = second.nextConsecutiveReloads,
        )
        assertFalse(third.shouldReload)
        assertEquals(2, third.nextConsecutiveReloads)
        assertEquals(5_000L, third.nextLastReloadElapsedMs)

        // Strictly past the cooldown window resets the budget.
        val afterCooldown = TunnBrowserPolicies.evaluateRenderProcessReload(
            nowElapsedMs = 5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS + 1L,
            lastReloadElapsedMs = third.nextLastReloadElapsedMs,
            consecutiveReloads = third.nextConsecutiveReloads,
        )
        assertTrue(afterCooldown.shouldReload)
        assertEquals(1, afterCooldown.nextConsecutiveReloads)
        assertEquals(5_000L + TunnBrowserPolicies.RENDER_RELOAD_WINDOW_MS + 1L, afterCooldown.nextLastReloadElapsedMs)
    }

    @Test
    fun scrollChromeTrackerScalesThresholdsByDensityAndAccumulatesAcrossEvents() {
        // At 3x density: collapse > 84px (28dp), expand < -48px (-16dp).
        val tracker = BrowserScrollChromeTracker(density = 3f)

        // Programmatic scroll is ignored and updates lastScrollY without collapsing.
        assertNull(tracker.handleScroll(scrollY = 400, isUserScroll = false))
        assertFalse(tracker.chromeCollapsed)
        assertEquals(400, tracker.lastScrollY)

        // Gradual small user scroll events accumulate (30 + 30 + 24 = 84px, not strictly > 84).
        assertNull(tracker.handleScroll(scrollY = 430, isUserScroll = true))
        assertNull(tracker.handleScroll(scrollY = 460, isUserScroll = true))
        assertNull(tracker.handleScroll(scrollY = 484, isUserScroll = true))
        assertFalse(tracker.chromeCollapsed)

        // 1px more (total 85px > 84px) collapses chrome.
        assertEquals(true, tracker.handleScroll(scrollY = 485, isUserScroll = true))
        assertTrue(tracker.chromeCollapsed)
        // Further downward scroll does not re-emit true.
        assertNull(tracker.handleScroll(scrollY = 600, isUserScroll = true))

        // Upward scroll of exactly 48px (-16dp) does not expand yet.
        assertNull(tracker.handleScroll(scrollY = 576, isUserScroll = true))
        assertNull(tracker.handleScroll(scrollY = 552, isUserScroll = true))
        assertTrue(tracker.chromeCollapsed)

        // 1px more up (-49px < -48px) expands chrome.
        assertEquals(false, tracker.handleScroll(scrollY = 551, isUserScroll = true))
        assertFalse(tracker.chromeCollapsed)
    }

    @Test
    fun scrollChromeTrackerResetsOnDirectionReversalAndExpandsAtTop() {
        val tracker = BrowserScrollChromeTracker(density = 2f)
        // Collapse threshold = 56px.
        assertNull(tracker.handleScroll(scrollY = 40, isUserScroll = true))
        // Reverse upward by 10px -> resets accumulator to -10.
        assertNull(tracker.handleScroll(scrollY = 30, isUserScroll = true))
        // Scroll down by 40px -> resets accumulator to +40 (<= 56, stays expanded).
        assertNull(tracker.handleScroll(scrollY = 70, isUserScroll = true))
        assertFalse(tracker.chromeCollapsed)
        // 20px more (+60 > 56) -> collapses.
        assertEquals(true, tracker.handleScroll(scrollY = 90, isUserScroll = true))

        // Reaching top (scrollY <= 0) expands immediately regardless of small delta.
        val nearTop = BrowserScrollChromeTracker(density = 2f, chromeCollapsed = true, lastScrollY = 10)
        assertEquals(false, nearTop.handleScroll(scrollY = 0, isUserScroll = true))
        assertFalse(nearTop.chromeCollapsed)
    }

    @Test
    fun scrollChromeTrackerDistinguishesTouchFlingFromProgrammaticScrolls() {
        val tracker = BrowserScrollChromeTracker(density = 1f, touchSlopPx = 8f, flingContinuationWindowMs = 200L)

        // Programmatic scroll before any touch is ignored.
        assertNull(tracker.onScrollChanged(scrollY = 200, nowElapsedMs = 100L))
        assertFalse(tracker.chromeCollapsed)

        // Plain tap (no drag >= touchSlop) followed by JS window.scrollTo is ignored.
        tracker.onTouchDown(y = 100f)
        tracker.onTouchUp(nowElapsedMs = 150L)
        assertNull(tracker.onScrollChanged(scrollY = 500, nowElapsedMs = 180L))
        assertFalse(tracker.chromeCollapsed)

        // Touch drag + fling deceleration after finger lift collapses chrome.
        tracker.onTouchDown(y = 400f)
        tracker.onTouchMove(y = 380f, nowElapsedMs = 1000L)
        assertNull(tracker.onScrollChanged(scrollY = 520, nowElapsedMs = 1016L))
        tracker.onTouchUp(nowElapsedMs = 1030L)
        // Fling frame within continuation window (1046 - 1030 = 16ms <= 200ms) pushes total past 28dp.
        assertEquals(true, tracker.onScrollChanged(scrollY = 535, nowElapsedMs = 1046L))
        assertTrue(tracker.chromeCollapsed)

        // After fling window expires (>200ms gap), programmatic scroll back up does NOT expand chrome.
        assertNull(tracker.onScrollChanged(scrollY = 400, nowElapsedMs = 1400L))
        assertTrue(tracker.chromeCollapsed)
    }

    @Test
    fun validateProxyConfigTrimsAllowsClearSentinelAndRejectsInvalidInputs() {
        // Explicit clear-proxy sentinel ("", 0) and ("   ", 0).
        assertEquals(
            BridgeBrowserProxyConfig(host = "", port = 0L),
            TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "", port = 0L)),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "", port = 0L),
            TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "   ", port = 0L)),
        )

        // Valid host & port are trimmed.
        assertEquals(
            BridgeBrowserProxyConfig(host = "127.0.0.1", port = 1080L),
            TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "  127.0.0.1  ", port = 1080L)),
        )
        assertEquals(
            BridgeBrowserProxyConfig(host = "::1", port = 65535L),
            TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "::1", port = 65535L)),
        )

        // Invalid combinations return null.
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "", port = 1080L)))
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "   ", port = 80L)))
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 0L)))
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "127.0.0.1", port = -1L)))
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "127.0.0.1", port = 65536L)))
        assertNull(TunnBrowserPolicies.validateProxyConfig(BridgeBrowserProxyConfig(host = "bad host", port = 1080L)))
    }

    @Test
    fun formatProxyRuleUrlFormatsIpv4HostnamesAndIpv6WithoutDoubleBracketing() {
        // IPv4 and hostnames (including surrounding whitespace trimming).
        assertEquals("http://127.0.0.1:8080", TunnBrowserPolicies.formatProxyRuleUrl("127.0.0.1", 8080))
        assertEquals("http://127.0.0.1:1080", TunnBrowserPolicies.formatProxyRuleUrl("  127.0.0.1  ", 1080))
        assertEquals("http://proxy.local:3128", TunnBrowserPolicies.formatProxyRuleUrl("proxy.local", 3128))

        // Unbracketed IPv6 literals are wrapped in brackets once.
        assertEquals("http://[::1]:65535", TunnBrowserPolicies.formatProxyRuleUrl("::1", 65535))
        assertEquals("http://[fe80::1]:8080", TunnBrowserPolicies.formatProxyRuleUrl("fe80::1", 8080))
        assertEquals("http://[2001:db8::1]:443", TunnBrowserPolicies.formatProxyRuleUrl("  2001:db8::1  ", 443))

        // Already-bracketed IPv6 literals must NOT be double-bracketed.
        assertEquals("http://[::1]:65535", TunnBrowserPolicies.formatProxyRuleUrl("[::1]", 65535))
        assertEquals("http://[fe80::1]:8080", TunnBrowserPolicies.formatProxyRuleUrl("  [fe80::1]  ", 8080))

        // Clear sentinel returns null.
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("", 0))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("   ", 0))

        // Invalid host/port and malformed brackets return null.
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("127.0.0.1", 0))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("127.0.0.1", -1))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("127.0.0.1", 65536))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("bad host", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("[::1", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("::1]", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("[]", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("[[::1]]", 8080))
        assertNull(TunnBrowserPolicies.formatProxyRuleUrl("[127.0.0.1]", 8080))
    }

    @Test
    fun pageZoomClampingAndTextZoomConversion() {
        assertEquals(0.5, TunnBrowserPolicies.clampPageZoom(0.1), 0.0)
        assertEquals(3.0, TunnBrowserPolicies.clampPageZoom(5.0), 0.0)
        assertEquals(1.25, TunnBrowserPolicies.clampPageZoom(1.25), 0.0)

        assertEquals(50, TunnBrowserPolicies.pageZoomToTextZoom(0.2))
        assertEquals(150, TunnBrowserPolicies.pageZoomToTextZoom(1.5))
        assertEquals(300, TunnBrowserPolicies.pageZoomToTextZoom(4.0))

        assertEquals(0.5, TunnBrowserPolicies.textZoomToPageZoom(25), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.textZoomToPageZoom(100), 0.0)
        assertEquals(3.0, TunnBrowserPolicies.textZoomToPageZoom(500), 0.0)
    }

    @Test
    fun normalizeProgressClampsToUnitInterval() {
        assertEquals(0.0, TunnBrowserPolicies.normalizeProgress(-10), 0.0)
        assertEquals(0.0, TunnBrowserPolicies.normalizeProgress(0), 0.0)
        assertEquals(0.42, TunnBrowserPolicies.normalizeProgress(42), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.normalizeProgress(100), 0.0)
        assertEquals(1.0, TunnBrowserPolicies.normalizeProgress(150), 0.0)
    }

    @Test
    fun activeFindMatchIsOneBasedWhenMatchesExist() {
        assertEquals(0, TunnBrowserPolicies.activeFindMatch(0, 0))
        assertEquals(0, TunnBrowserPolicies.activeFindMatch(3, 0))
        assertEquals(1, TunnBrowserPolicies.activeFindMatch(0, 5))
        assertEquals(5, TunnBrowserPolicies.activeFindMatch(4, 5))
    }

    @Test
    fun decodeEvaluateJavascriptResultHandlesNullQuotedStringsAndPrimitives() {
        assertNull(TunnBrowserPolicies.decodeEvaluateJavascriptResult(null))
        assertNull(TunnBrowserPolicies.decodeEvaluateJavascriptResult("null"))
        assertEquals("hello", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"hello\""))
        assertEquals("line1\n\"quoted\"", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"line1\\n\\\"quoted\\\"\""))
        assertEquals("", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"\""))
        assertEquals("42", TunnBrowserPolicies.decodeEvaluateJavascriptResult("42"))
        assertEquals("true", TunnBrowserPolicies.decodeEvaluateJavascriptResult("true"))
        assertEquals("{\"a\":1}", TunnBrowserPolicies.decodeEvaluateJavascriptResult("{\"a\":1}"))
        // Malformed JSON string falls back to raw text without throwing.
        assertEquals("\"unterminated\\\"", TunnBrowserPolicies.decodeEvaluateJavascriptResult("\"unterminated\\\""))
    }

    @Test
    fun parseBackgroundColorArgbAcceptsValid32BitValuesAndRejectsMalformed() {
        // Flutter StandardMessageCodec delivers opaque Color.toARGB32() (> Int.MAX_VALUE) as Long.
        assertEquals(0xFF11111B.toInt(), TunnBrowserPolicies.parseBackgroundColorArgb(0xFF11111BL))
        assertEquals(0xFFFFFFFF.toInt(), TunnBrowserPolicies.parseBackgroundColorArgb(0xFFFFFFFFL))
        // Semi-transparent colors (<= Int.MAX_VALUE) arrive as Int.
        assertEquals(0x7F112233, TunnBrowserPolicies.parseBackgroundColorArgb(0x7F112233))
        assertEquals(0x00000000, TunnBrowserPolicies.parseBackgroundColorArgb(0))

        // Reject null, booleans, floats, strings, negative values, and > 32-bit values.
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(null))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(true))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(false))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(1.0))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(12.5f))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb("#11111b"))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(-1))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(-1L))
        assertNull(TunnBrowserPolicies.parseBackgroundColorArgb(0x1_0000_0000L))
    }

    @Test
    fun hashFragmentExtractsRawFragmentWithLeadingHash() {
        assertEquals(
            "#/pane/pane-a?theme=dark",
            TunnBrowserPolicies.hashFragment("http://workstation-a.tunn:7318/?embed=1#/pane/pane-a?theme=dark"),
        )
        assertEquals("", TunnBrowserPolicies.hashFragment("http://workstation-a.tunn:7318/?embed=1"))
        assertEquals("", TunnBrowserPolicies.hashFragment("http://workstation-a.tunn:7318/?embed=1#"))
        assertEquals("", TunnBrowserPolicies.hashFragment(null))
        assertEquals("", TunnBrowserPolicies.hashFragment("http://"))
    }

    @Test
    fun shouldShowFragmentTransitionCoverActivatesOnlyOnReusedValidProxyFragmentChangeWithVisibleColor() {
        val paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark"
        val paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark"
        val opaqueColor = 0xFF11111B.toInt()
        val clearColor = 0x0011111B

        assertTrue(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = true,
                currentUrl = paneA,
                targetUrl = paneB,
                backgroundColorArgb = opaqueColor,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = false,
                hasValidProxy = true,
                currentUrl = paneA,
                targetUrl = paneB,
                backgroundColorArgb = opaqueColor,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = false,
                currentUrl = paneA,
                targetUrl = paneB,
                backgroundColorArgb = opaqueColor,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = true,
                currentUrl = paneA,
                targetUrl = paneB,
                backgroundColorArgb = null,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = true,
                currentUrl = paneA,
                targetUrl = paneB,
                backgroundColorArgb = clearColor,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = true,
                currentUrl = paneA,
                targetUrl = paneA,
                backgroundColorArgb = opaqueColor,
            ),
        )
        assertFalse(
            TunnBrowserPolicies.shouldShowFragmentTransitionCover(
                reused = true,
                hasValidProxy = true,
                currentUrl = "http://workstation-a.tunn:3000/dashboard?tab=1",
                targetUrl = "http://workstation-a.tunn:3000/settings?tab=2#top",
                backgroundColorArgb = opaqueColor,
            ),
        )
    }

    @Test
    fun classifyLoadUrlMatchesIosNoopReplaceFragmentAndFullLoadRules() {
        val paneA = "http://workstation-a.tunn:7318/?embed=1#/pane/a?theme=dark&tabs=1"
        val paneB = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark&tabs=1"
        val paneBTabs2 = "http://workstation-a.tunn:7318/?embed=1#/pane/b?theme=dark&tabs=2"
        val paneC = "http://workstation-a.tunn:7318/?embed=1#/pane/c?theme=dark&tabs=1"

        // Same URL & normalized-same URL -> Noop.
        assertEquals(
            BrowserLoadUrlAction.Noop,
            TunnBrowserPolicies.classifyLoadUrl(targetUrl = paneA, committedUrl = paneA),
        )
        assertEquals(
            BrowserLoadUrlAction.Noop,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = "HTTP://Workstation-A.tunn:80#pane-a",
                committedUrl = "http://workstation-a.tunn/#pane-a",
            ),
        )
        // Duplicate matching pending fragment target -> Noop.
        assertEquals(
            BrowserLoadUrlAction.Noop,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = paneB,
                committedUrl = paneA,
                pendingFragmentTargetUrl = paneB,
            ),
        )
        // Same-document `#` fragment changes (pane switch + `&tabs=N`) -> ReplaceFragment.
        assertEquals(
            BrowserLoadUrlAction.ReplaceFragment("#/pane/b?theme=dark&tabs=1"),
            TunnBrowserPolicies.classifyLoadUrl(targetUrl = paneB, committedUrl = paneA),
        )
        assertEquals(
            BrowserLoadUrlAction.ReplaceFragment("#/pane/b?theme=dark&tabs=2"),
            TunnBrowserPolicies.classifyLoadUrl(targetUrl = paneBTabs2, committedUrl = paneB),
        )
        // Rapid A -> B -> C and A -> B -> A while B is pending -> ReplaceFragment.
        assertEquals(
            BrowserLoadUrlAction.ReplaceFragment("#/pane/c?theme=dark&tabs=1"),
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = paneC,
                committedUrl = paneA,
                pendingFragmentTargetUrl = paneB,
            ),
        )
        assertEquals(
            BrowserLoadUrlAction.ReplaceFragment("#/pane/a?theme=dark&tabs=1"),
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = paneA,
                committedUrl = paneA,
                pendingFragmentTargetUrl = paneB,
            ),
        )
        // Uncommitted, load error (Retry), in-flight nav, stripping fragment, or different base -> LoadRequest.
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(targetUrl = paneB, committedUrl = null),
        )
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = paneA,
                committedUrl = paneA,
                hasLoadError = true,
            ),
        )
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = paneA,
                committedUrl = paneA,
                hasInFlightNavigation = true,
            ),
        )
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = "http://workstation-a.tunn:7318/?embed=1",
                committedUrl = paneA,
            ),
        )
        assertEquals(
            BrowserLoadUrlAction.LoadRequest,
            TunnBrowserPolicies.classifyLoadUrl(
                targetUrl = "http://workstation-a.tunn:7318/other?embed=1#/pane/b",
                committedUrl = paneA,
            ),
        )
    }

    @Test
    fun parsePullToRefreshEnabledDefaultsTrueAndRejectsNonBooleans() {
        assertTrue(TunnBrowserPolicies.parsePullToRefreshEnabled(null))
        assertTrue(TunnBrowserPolicies.parsePullToRefreshEnabled(true))
        assertFalse(TunnBrowserPolicies.parsePullToRefreshEnabled(false))
        assertTrue(TunnBrowserPolicies.parsePullToRefreshEnabled(0))
        assertTrue(TunnBrowserPolicies.parsePullToRefreshEnabled(1))
        assertTrue(TunnBrowserPolicies.parsePullToRefreshEnabled("false"))
    }

    @Test
    fun dialogTitleForHostFallsBackToPage() {
        assertEquals("localhost", TunnBrowserPolicies.dialogTitleForHost("localhost"))
        assertEquals("Page", TunnBrowserPolicies.dialogTitleForHost(""))
        assertEquals("Page", TunnBrowserPolicies.dialogTitleForHost(null))
    }

    @Test
    fun isProxyGatewayHttpErrorMatchesTaggedAndPlainTextTunn502Only() {
        // Explicit proxy header (case-insensitive key, trimmed value "1") matches 502.
        assertTrue(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = mapOf("X-Tunn-Proxy-Error" to "1"),
                mimeType = "text/plain",
            ),
        )
        assertTrue(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://example.com/",
                statusCode = 502,
                responseHeaders = mapOf("x-tunn-proxy-error" to " 1 "),
                mimeType = "text/html",
            ),
        )
        assertTrue(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = mapOf("X-TUNN-PROXY-ERROR" to "1"),
                mimeType = null,
            ),
        )

        // Defensive fallback: untagged plain-text 502 on .tunn host matches.
        assertTrue(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = emptyMap(),
                mimeType = "text/plain",
            ),
        )
        assertTrue(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://WORKSTATION-A.TUNN:17318/chat",
                statusCode = 502,
                responseHeaders = mapOf("content-type" to "text/plain; charset=utf-8"),
                mimeType = null,
            ),
        )

        // Reachable upstream HTML 502 without proxy error header must NOT be hijacked.
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = mapOf("Content-Type" to "text/html; charset=utf-8"),
                mimeType = "text/html",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = mapOf("X-Tunn-Proxy-Error" to "0"),
                mimeType = "text/html",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://workstation-a.tunn:17318/",
                statusCode = 502,
                responseHeaders = mapOf("Content-Type" to "text/plain-custom"),
                mimeType = "text/plain-custom",
            ),
        )

        // Untagged plain-text 502 on non-.tunn host must NOT be hijacked.
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://example.com/",
                statusCode = 502,
                responseHeaders = mapOf("Content-Type" to "text/plain"),
                mimeType = "text/plain",
            ),
        )

        // Non-502 statuses must NOT be hijacked even with proxy header or text/plain.
        for (status in listOf(400, 404, 500, 503)) {
            assertFalse(
                "status $status must not match",
                TunnBrowserPolicies.isProxyGatewayHttpError(
                    url = "http://workstation-a.tunn:17318/",
                    statusCode = status,
                    responseHeaders = mapOf("X-Tunn-Proxy-Error" to "1"),
                    mimeType = "text/plain",
                ),
            )
        }

        // Malformed or empty URL without header returns false.
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = null,
                statusCode = 502,
                responseHeaders = null,
                mimeType = "text/plain",
            ),
        )
        assertFalse(
            TunnBrowserPolicies.isProxyGatewayHttpError(
                url = "http://.tunn/",
                statusCode = 502,
                responseHeaders = null,
                mimeType = "text/plain",
            ),
        )
    }
}

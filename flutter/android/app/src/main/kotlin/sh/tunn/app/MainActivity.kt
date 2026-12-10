package sh.tunn.app

import android.content.Intent
import android.graphics.Color
import android.graphics.Typeface
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.util.TypedValue
import android.view.Gravity
import android.view.View
import android.view.ViewGroup
import android.widget.FrameLayout
import android.widget.TextView
import io.flutter.embedding.android.FlutterFragmentActivity
import io.flutter.embedding.engine.FlutterEngine
import io.flutter.plugin.common.MethodChannel

class MainActivity : FlutterFragmentActivity() {
    private val pushBridge: TunnPushBridge by lazy { TunnPushBridge(this) }
    private val networkPathMonitor: TunnNetworkPathMonitor by lazy { TunnNetworkPathMonitor(this) }
    private val feedbackBridge: TunnFeedbackBridge by lazy { TunnFeedbackBridge(this) }
    private var privacyOverlay: View? = null

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            // Hide terminal contents in the system Recents switcher without
            // blocking user screenshots or screen capture.
            setRecentsScreenshotEnabled(false)
        }
        pushBridge.handleIntent(intent)
    }

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        TunnBrowserWebView.register(flutterEngine)
        registerExternalUrlChannel(flutterEngine)
        pushBridge.handleIntent(intent)
        pushBridge.register(flutterEngine)
        networkPathMonitor.register(flutterEngine)
        feedbackBridge.register(flutterEngine)
    }

    override fun cleanUpFlutterEngine(flutterEngine: FlutterEngine) {
        feedbackBridge.detach()
        networkPathMonitor.detach()
        pushBridge.detach()
        super.cleanUpFlutterEngine(flutterEngine)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        pushBridge.handleIntent(intent)
    }

    override fun onRequestPermissionsResult(
        requestCode: Int,
        permissions: Array<out String>,
        grantResults: IntArray,
    ) {
        if (pushBridge.onRequestPermissionsResult(requestCode, grantResults)) {
            return
        }
        super.onRequestPermissionsResult(requestCode, permissions, grantResults)
    }

    override fun onStart() {
        super.onStart()
        TunnPushBridge.setAppForeground(true)
        feedbackBridge.onStart()
    }

    override fun onResume() {
        super.onResume()
        hidePrivacyOverlay()
    }

    override fun onPause() {
        showPrivacyOverlay()
        super.onPause()
    }

    override fun onStop() {
        feedbackBridge.onStop()
        TunnPushBridge.setAppForeground(false)
        super.onStop()
    }

    override fun onDestroy() {
        hidePrivacyOverlay()
        super.onDestroy()
    }

    /**
     * Mirrors iOS `SceneDelegate.sceneWillResignActive`: covers the Activity
     * with a `#161616` canvas and `#E4E4E4` 34sp bold `"tunn.sh"` wordmark
     * while paused so pre-API 33 app-switcher snapshots never expose terminal
     * output. On API 33+, `setRecentsScreenshotEnabled(false)` already protects
     * the recents switcher without flashing an overlay over system dialogs.
     */
    private fun showPrivacyOverlay() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) return
        if (privacyOverlay != null) return
        val decor = window?.decorView as? ViewGroup ?: return
        val overlay = FrameLayout(this).apply {
            setBackgroundColor(Color.rgb(22, 22, 22))
            isClickable = true
            isFocusable = true
            addView(
                TextView(this@MainActivity).apply {
                    text = "tunn.sh"
                    setTextColor(Color.rgb(228, 228, 228))
                    setTextSize(TypedValue.COMPLEX_UNIT_SP, 34f)
                    typeface = Typeface.DEFAULT_BOLD
                    gravity = Gravity.CENTER
                },
                FrameLayout.LayoutParams(
                    ViewGroup.LayoutParams.WRAP_CONTENT,
                    ViewGroup.LayoutParams.WRAP_CONTENT,
                    Gravity.CENTER,
                ),
            )
        }
        decor.addView(
            overlay,
            ViewGroup.LayoutParams(
                ViewGroup.LayoutParams.MATCH_PARENT,
                ViewGroup.LayoutParams.MATCH_PARENT,
            ),
        )
        privacyOverlay = overlay
    }

    private fun hidePrivacyOverlay() {
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) return
        val overlay = privacyOverlay ?: return
        (overlay.parent as? ViewGroup)?.removeView(overlay)
        privacyOverlay = null
    }

    private fun registerExternalUrlChannel(flutterEngine: FlutterEngine) {
        MethodChannel(
            flutterEngine.dartExecutor.binaryMessenger,
            "sh.tunn/external_url"
        ).setMethodCallHandler { call, result ->
            if (call.method != "open") {
                result.notImplemented()
                return@setMethodCallHandler
            }
            val raw = call.argument<String>("url")
            val uri = raw?.let { runCatching { Uri.parse(it) }.getOrNull() }
            val scheme = uri?.scheme?.lowercase()
            if (uri == null || (scheme != "http" && scheme != "https")) {
                result.success(false)
                return@setMethodCallHandler
            }
            try {
                val intent = Intent(Intent.ACTION_VIEW, uri).apply {
                    addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
                }
                startActivity(intent)
                result.success(true)
            } catch (_: Exception) {
                result.success(false)
            }
        }
    }
}

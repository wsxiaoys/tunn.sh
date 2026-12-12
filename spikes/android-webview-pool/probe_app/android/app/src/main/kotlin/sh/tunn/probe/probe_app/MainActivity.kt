package sh.tunn.probe.probe_app

import android.content.Intent
import android.os.Bundle
import io.flutter.embedding.android.FlutterActivity
import io.flutter.embedding.engine.FlutterEngine

class MainActivity : FlutterActivity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        applyLaunchIntent(intent)
        super.onCreate(savedInstanceState)
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        applyLaunchIntent(intent)
    }

    private fun applyLaunchIntent(intent: Intent?) {
        if (intent == null) return
        intent.getStringExtra("probe")?.takeIf { it.isNotEmpty() }?.let {
            ProbeBrowserWebView.launchProbe = it
        }
        intent.getStringExtra("server")?.takeIf { it.isNotEmpty() }?.let {
            ProbeBrowserWebView.launchServer = it
        }
        val idleSec = intent.getIntExtra("idle_sec", -1)
        if (idleSec >= 0) {
            ProbeBrowserWebView.launchIdleSec = idleSec
        }
        val cap = intent.getIntExtra("cap", -1)
        if (cap > 0) {
            ProbeBrowserWebView.launchCap = cap
        }
    }

    override fun configureFlutterEngine(flutterEngine: FlutterEngine) {
        super.configureFlutterEngine(flutterEngine)
        ProbeBrowserWebView.register(flutterEngine, this)
    }
}

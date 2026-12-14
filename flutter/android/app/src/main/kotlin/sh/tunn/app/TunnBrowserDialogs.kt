package sh.tunn.app

import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.ContextWrapper
import android.net.Uri
import android.os.Build
import android.view.ViewGroup
import android.webkit.JsPromptResult
import android.webkit.JsResult
import android.widget.EditText
import android.widget.FrameLayout
import java.util.concurrent.atomic.AtomicBoolean

/**
 * Presents native [AlertDialog] UI for JavaScript `alert`/`confirm`/`prompt`
 * calls and link long-press context menus, ensuring at most one dialog is
 * active per platform view and every JS dialog result is resolved exactly once.
 */
internal class TunnBrowserDialogs(
    private val context: Context,
    private val isDisposed: () -> Boolean,
    private val onOpenNewTab: (String) -> Unit,
) {
    private var activeDialog: AlertDialog? = null

    fun dismissActive() {
        activeDialog?.dismiss()
        activeDialog = null
    }

    fun showLinkContextMenu(url: String): Boolean {
        val activity = resolveActivity() ?: return false
        val items = arrayOf("Open in New Tab", "Copy Link")
        val dialog = AlertDialog.Builder(activity)
            .setTitle(url)
            .setItems(items) { _, which ->
                if (isDisposed()) return@setItems
                when (which) {
                    0 -> onOpenNewTab(url)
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

    fun showJsAlert(
        url: String?,
        message: String?,
        result: JsResult?,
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

    fun showJsConfirm(
        url: String?,
        message: String?,
        result: JsResult?,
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

    fun showJsPrompt(
        url: String?,
        message: String?,
        defaultValue: String?,
        result: JsPromptResult?,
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
                    ),
                )
            }
            builder
                .setView(container)
                .setNegativeButton("Cancel") { _, _ -> resolveOnce(null) }
                .setPositiveButton("OK") { _, _ -> resolveOnce(input.text.toString()) }
        }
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
        if (isDisposed()) {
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
        if (isDisposed()) return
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
        return TunnBrowserPolicies.dialogTitleForHost(host)
    }
}

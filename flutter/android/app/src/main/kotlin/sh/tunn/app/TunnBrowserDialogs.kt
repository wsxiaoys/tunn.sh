package sh.tunn.app

import android.app.Activity
import android.app.AlertDialog
import android.content.ClipData
import android.content.ClipboardManager
import android.content.Context
import android.content.ContextWrapper
import android.net.Uri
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
    private val dialogBuilderFactory: (Activity) -> AlertDialog.Builder = { AlertDialog.Builder(it) },
) {
    private var activeDialog: AlertDialog? = null
    private var activeCancelAction: (() -> Unit)? = null

    fun dismissActive() {
        val dialog = activeDialog
        val cancelAction = activeCancelAction
        activeDialog = null
        activeCancelAction = null
        if (dialog != null) {
            runCatching { dialog.dismiss() }
        }
        cancelAction?.invoke()
    }

    fun showLinkContextMenu(url: String): Boolean {
        if (isDisposed()) return false
        val activity = resolveActivity() ?: return false
        val items = arrayOf("Open in New Tab", "Copy Link")
        val dialog = dialogBuilderFactory(activity)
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
            if (activeDialog === dialog) {
                activeDialog = null
                activeCancelAction = null
            }
        }
        return showDialog(dialog)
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
                setSelection(text?.length ?: 0)
            }
            val horizontalPad = (20 * (activity.resources?.displayMetrics?.density ?: 1f)).toInt()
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
                .setPositiveButton("OK") { _, _ -> resolveOnce(input.text?.toString().orEmpty()) }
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
        val cancelAction = { resolveOnce(defaultValue) }
        if (isDisposed()) {
            cancelAction()
            return true
        }
        val activity = resolveActivity() ?: run {
            cancelAction()
            return true
        }
        val builder = dialogBuilderFactory(activity)
            .setTitle(dialogTitleForUrl(url))
            .setMessage(message.orEmpty())
            .setOnCancelListener { cancelAction() }
        configure(activity, builder, resolveOnce)
        val dialog = builder.create()
        dialog.setOnDismissListener {
            if (activeDialog === dialog) {
                activeDialog = null
                activeCancelAction = null
            }
            cancelAction()
        }
        showDialog(dialog, onCancel = cancelAction)
        return true
    }

    private fun showDialog(
        dialog: AlertDialog,
        onCancel: (() -> Unit)? = null,
    ): Boolean {
        if (isDisposed()) {
            onCancel?.invoke()
            return false
        }
        dismissActive()
        activeDialog = dialog
        activeCancelAction = onCancel
        return try {
            dialog.show()
            true
        } catch (_: RuntimeException) {
            if (activeDialog === dialog) {
                activeDialog = null
                activeCancelAction = null
            }
            runCatching { dialog.dismiss() }
            onCancel?.invoke()
            false
        }
    }

    private fun resolveActivity(): Activity? {
        var cur: Context? = context
        while (cur is ContextWrapper) {
            if (cur is Activity) {
                return if (cur.isFinishing || cur.isDestroyed) null else cur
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

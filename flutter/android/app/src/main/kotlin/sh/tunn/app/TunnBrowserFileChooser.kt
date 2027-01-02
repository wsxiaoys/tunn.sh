package sh.tunn.app

import android.app.Activity
import android.content.ActivityNotFoundException
import android.content.Intent
import android.net.Uri
import android.webkit.MimeTypeMap
import android.webkit.ValueCallback
import android.webkit.WebChromeClient
import java.util.Locale

internal data class FileChooserIntentSpec(
    val action: String = Intent.ACTION_GET_CONTENT,
    val category: String = Intent.CATEGORY_OPENABLE,
    val mimeType: String = "*/*",
    val extraMimeTypes: List<String> = emptyList(),
    val allowMultiple: Boolean = false,
)

/**
 * Coordinates Android WebView `<input type="file">` requests (`onShowFileChooser`)
 * with `Activity.startActivityForResult` / `onActivityResult`.
 *
 * Keeps at most one pending [ValueCallback] at a time and guarantees every accepted
 * callback is resolved exactly once (on result, supersede, or teardown) so WebView
 * never locks subsequent file inputs.
 */
class TunnBrowserFileChooser internal constructor(
    private val launchIntent: (Intent, Int) -> Unit,
    private val extensionToMimeType: (String) -> String? = ::defaultExtensionToMimeType,
    private val intentFactory: (String) -> Intent = { action -> Intent(action) },
    private val parseFallbackResult: (Int, Intent) -> Array<Uri>? = { resultCode, data ->
        WebChromeClient.FileChooserParams.parseResult(resultCode, data)
    },
) {
    @Suppress("DEPRECATION")
    constructor(activity: Activity) : this(
        launchIntent = { intent, requestCode ->
            activity.startActivityForResult(intent, requestCode)
        },
    )

    private var pendingCallback: ValueCallback<Array<Uri>>? = null
    private var pendingOwner: Any? = null

    internal fun hasPendingCallback(): Boolean = pendingCallback != null

    fun openFileChooser(
        filePathCallback: ValueCallback<Array<Uri>>,
        params: WebChromeClient.FileChooserParams?,
        owner: Any? = null,
    ): Boolean {
        // Resolve any stale pending callback before starting a new request so
        // Android WebView never stalls waiting on an abandoned picker.
        cancelPending()
        val intent = buildFileChooserIntent(
            params = params,
            extensionToMimeType = extensionToMimeType,
            intentFactory = intentFactory,
        )
        pendingCallback = filePathCallback
        pendingOwner = owner
        return try {
            launchIntent(intent, FILE_CHOOSER_REQUEST_CODE)
            true
        } catch (_: ActivityNotFoundException) {
            pendingCallback = null
            pendingOwner = null
            false
        } catch (_: SecurityException) {
            pendingCallback = null
            pendingOwner = null
            false
        }
    }

    fun onActivityResult(requestCode: Int, resultCode: Int, data: Intent?): Boolean {
        if (requestCode != FILE_CHOOSER_REQUEST_CODE) {
            return false
        }
        val callback = pendingCallback
        pendingCallback = null
        pendingOwner = null
        if (callback != null) {
            val uris = extractSelectedUris(
                resultCode = resultCode,
                data = data,
                parseFallbackResult = parseFallbackResult,
            )
            callback.onReceiveValue(uris)
        }
        return true
    }

    fun cancelPending(owner: Any? = null) {
        val callback = pendingCallback ?: return
        if (owner != null && pendingOwner !== owner) {
            return
        }
        pendingCallback = null
        pendingOwner = null
        try {
            callback.onReceiveValue(null)
        } catch (_: IllegalStateException) {
        }
    }

    companion object {
        const val FILE_CHOOSER_REQUEST_CODE = 0x5446
        private const val WILDCARD_MIME = "*/*"

        internal fun defaultExtensionToMimeType(extension: String): String? =
            MimeTypeMap.getSingleton()?.getMimeTypeFromExtension(extension)

        internal fun buildFileChooserIntentSpec(
            params: WebChromeClient.FileChooserParams?,
            extensionToMimeType: (String) -> String? = ::defaultExtensionToMimeType,
        ): FileChooserIntentSpec = buildFileChooserIntentSpec(
            mode = params?.mode ?: WebChromeClient.FileChooserParams.MODE_OPEN,
            acceptTypes = params?.acceptTypes,
            extensionToMimeType = extensionToMimeType,
        )

        internal fun buildFileChooserIntentSpec(
            mode: Int,
            acceptTypes: Array<String>?,
            extensionToMimeType: (String) -> String? = ::defaultExtensionToMimeType,
        ): FileChooserIntentSpec {
            val allowMultiple = mode == WebChromeClient.FileChooserParams.MODE_OPEN_MULTIPLE
            val normalizedMimes = normalizeAcceptTypes(acceptTypes, extensionToMimeType)
            return when (normalizedMimes.size) {
                0 -> FileChooserIntentSpec(
                    mimeType = WILDCARD_MIME,
                    extraMimeTypes = emptyList(),
                    allowMultiple = allowMultiple,
                )
                1 -> FileChooserIntentSpec(
                    mimeType = normalizedMimes[0],
                    extraMimeTypes = emptyList(),
                    allowMultiple = allowMultiple,
                )
                else -> FileChooserIntentSpec(
                    mimeType = WILDCARD_MIME,
                    extraMimeTypes = normalizedMimes,
                    allowMultiple = allowMultiple,
                )
            }
        }

        internal fun buildFileChooserIntent(
            params: WebChromeClient.FileChooserParams?,
            extensionToMimeType: (String) -> String? = ::defaultExtensionToMimeType,
            intentFactory: (String) -> Intent = { action -> Intent(action) },
        ): Intent {
            val spec = buildFileChooserIntentSpec(params, extensionToMimeType)
            return applyIntentSpec(spec, intentFactory)
        }

        internal fun applyIntentSpec(
            spec: FileChooserIntentSpec,
            intentFactory: (String) -> Intent = { action -> Intent(action) },
        ): Intent = intentFactory(spec.action).apply {
            addCategory(spec.category)
            type = spec.mimeType
            if (spec.extraMimeTypes.isNotEmpty()) {
                putExtra(Intent.EXTRA_MIME_TYPES, spec.extraMimeTypes.toTypedArray())
            }
            if (spec.allowMultiple) {
                putExtra(Intent.EXTRA_ALLOW_MULTIPLE, true)
            }
        }

        internal fun normalizeAcceptTypes(
            acceptTypes: Array<String>?,
            extensionToMimeType: (String) -> String? = ::defaultExtensionToMimeType,
        ): List<String> {
            if (acceptTypes == null || acceptTypes.isEmpty()) {
                return emptyList()
            }
            val resolved = LinkedHashSet<String>()
            for (rawEntry in acceptTypes) {
                for (part in rawEntry.split(",")) {
                    val token = part.substringBefore(";").trim().lowercase(Locale.ROOT)
                    if (token.isEmpty()) continue
                    if (token == WILDCARD_MIME || token == "*") {
                        return emptyList()
                    }
                    val mime = if (token.startsWith(".")) {
                        val ext = token.removePrefix(".")
                        if (ext.isEmpty()) return emptyList()
                        extensionToMimeType(ext)
                            ?.substringBefore(";")
                            ?.trim()
                            ?.lowercase(Locale.ROOT)
                            ?.takeIf(::isValidMimeType)
                            ?: return emptyList()
                    } else if (isValidMimeType(token)) {
                        token
                    } else {
                        return emptyList()
                    }
                    if (mime == WILDCARD_MIME) {
                        return emptyList()
                    }
                    resolved.add(mime)
                }
            }
            return resolved.toList()
        }

        private fun isValidMimeType(value: String): Boolean {
            val slash = value.indexOf("/")
            if (slash <= 0 || slash >= value.lastIndex) return false
            if (value.indexOf("/", slash + 1) != -1) return false
            if (value.any { it.isWhitespace() }) return false
            val typePart = value.substring(0, slash)
            val subPart = value.substring(slash + 1)
            if (typePart == "*" && subPart != "*") return false
            return true
        }

        internal fun extractSelectedUris(
            resultCode: Int,
            data: Intent?,
            parseFallbackResult: (Int, Intent) -> Array<Uri>? = { code, intent ->
                WebChromeClient.FileChooserParams.parseResult(code, intent)
            },
        ): Array<Uri>? {
            if (resultCode != Activity.RESULT_OK || data == null) {
                return null
            }
            val clipData = data.clipData
            if (clipData != null) {
                val uris = ArrayList<Uri>(clipData.itemCount)
                for (i in 0 until clipData.itemCount) {
                    val uri = clipData.getItemAt(i)?.uri
                    if (uri != null) {
                        uris.add(uri)
                    }
                }
                if (uris.isNotEmpty()) {
                    return uris.toTypedArray()
                }
            }
            val singleUri = data.data
            if (singleUri != null) {
                return arrayOf(singleUri)
            }
            return parseFallbackResult(resultCode, data)?.takeIf { it.isNotEmpty() }
        }
    }
}

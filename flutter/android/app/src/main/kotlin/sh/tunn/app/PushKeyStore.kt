package sh.tunn.app

import android.content.Context
import android.content.SharedPreferences
import android.security.keystore.KeyGenParameterSpec
import android.security.keystore.KeyPermanentlyInvalidatedException
import android.security.keystore.KeyProperties
import android.util.Log
import org.bouncycastle.util.encoders.Base64
import java.security.InvalidKeyException
import java.security.KeyStore
import java.security.UnrecoverableKeyException
import javax.crypto.AEADBadTagException
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

private const val PUSH_STORE_TAG = "TunnPushKeyStore"
private const val PUSH_STORE_PREFS_NAME = "sh_tunn_push_store"

/** Key/value surface the store persists into. */
internal interface PushStoreBackend {
    fun allKeys(): Set<String>
    fun allStrings(): Map<String, String>
    fun getString(key: String): String?
    fun putString(key: String, value: String): Boolean
    fun remove(keys: Collection<String>): Boolean
    fun getBoolean(key: String, default: Boolean): Boolean
    fun putBoolean(key: String, value: Boolean): Boolean
    fun getLong(key: String, default: Long): Long
    fun putLong(key: String, value: Long): Boolean
}

/** Result of attempting to decrypt an entry from [PushStoreCipher]. */
internal sealed class DecryptResult {
    class Ok(val bytes: ByteArray) : DecryptResult()
    object PermanentFailure : DecryptResult()
    object TransientFailure : DecryptResult()
}

/** Encryption surface: AES-256-GCM under the Android Keystore key in production. */
internal interface PushStoreCipher {
    fun encrypt(plaintext: ByteArray): String?
    fun decrypt(encoded: String): DecryptResult
}

internal class SharedPreferencesPushStore(context: Context) : PushStoreBackend {
    private val prefs: SharedPreferences =
        context.getSharedPreferences(PUSH_STORE_PREFS_NAME, Context.MODE_PRIVATE)

    override fun allKeys(): Set<String> = prefs.all.keys.toSet()

    override fun allStrings(): Map<String, String> {
        val out = LinkedHashMap<String, String>()
        for ((key, value) in prefs.all) {
            if (value is String) {
                out[key] = value
            }
        }
        return out
    }

    override fun getString(key: String): String? = prefs.getString(key, null)

    override fun putString(key: String, value: String): Boolean =
        prefs.edit().putString(key, value).commit()

    override fun remove(keys: Collection<String>): Boolean {
        if (keys.isEmpty()) return true
        val editor = prefs.edit()
        for (key in keys) {
            editor.remove(key)
        }
        return editor.commit()
    }

    override fun getBoolean(key: String, default: Boolean): Boolean =
        prefs.getBoolean(key, default)

    override fun putBoolean(key: String, value: Boolean): Boolean =
        prefs.edit().putBoolean(key, value).commit()

    override fun getLong(key: String, default: Long): Long =
        prefs.getLong(key, default)

    override fun putLong(key: String, value: Long): Boolean =
        prefs.edit().putLong(key, value).commit()
}

internal class AndroidKeystoreCipher : PushStoreCipher {
    override fun encrypt(plaintext: ByteArray): String? {
        return try {
            encryptWithKey(getOrCreateSecretKey(), plaintext)
        } catch (firstError: Throwable) {
            if (!isPermanentKeyInvalidation(firstError)) {
                Log.w(PUSH_STORE_TAG, "Android Keystore encrypt failed transiently; preserving existing key", firstError)
                return null
            }
            Log.w(PUSH_STORE_TAG, "Android Keystore key permanently invalidated; regenerating key", firstError)
            try {
                deleteSecretKey()
                encryptWithKey(getOrCreateSecretKey(), plaintext)
            } catch (secondError: Throwable) {
                Log.w(PUSH_STORE_TAG, "Android Keystore unavailable; skipping encrypted write", secondError)
                null
            }
        }
    }

    override fun decrypt(encoded: String): DecryptResult {
        val combined = try {
            Base64.decode(encoded)
        } catch (e: Throwable) {
            Log.w(PUSH_STORE_TAG, "Stored push entry is not valid Base64", e)
            return DecryptResult.PermanentFailure
        }
        if (combined.size <= GCM_IV_LENGTH + GCM_TAG_BYTES) {
            return DecryptResult.PermanentFailure
        }
        return try {
            val key = getExistingSecretKey() ?: return DecryptResult.PermanentFailure
            val iv = combined.copyOfRange(0, GCM_IV_LENGTH)
            val ciphertext = combined.copyOfRange(GCM_IV_LENGTH, combined.size)
            val cipher = Cipher.getInstance(AES_GCM_TRANSFORMATION)
            cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(GCM_TAG_BITS, iv))
            DecryptResult.Ok(cipher.doFinal(ciphertext))
        } catch (e: Throwable) {
            val classified = classifyDecryptError(e)
            if (classified === DecryptResult.PermanentFailure) {
                Log.w(PUSH_STORE_TAG, "Permanent failure decrypting stored push entry", e)
            } else {
                Log.w(PUSH_STORE_TAG, "Transient failure decrypting stored push entry", e)
            }
            classified
        }
    }

    private fun isPermanentKeyInvalidation(error: Throwable): Boolean {
        var cur: Throwable? = error
        while (cur != null) {
            if (cur is KeyPermanentlyInvalidatedException ||
                cur is UnrecoverableKeyException ||
                cur is InvalidKeyException
            ) {
                return true
            }
            cur = cur.cause
        }
        return false
    }

    private fun encryptWithKey(key: SecretKey, plaintext: ByteArray): String {
        val cipher = Cipher.getInstance(AES_GCM_TRANSFORMATION)
        cipher.init(Cipher.ENCRYPT_MODE, key)
        val iv = cipher.iv
        require(iv.size == GCM_IV_LENGTH) { "Unexpected GCM IV length: ${iv.size}" }
        val ciphertext = cipher.doFinal(plaintext)
        val combined = ByteArray(iv.size + ciphertext.size)
        System.arraycopy(iv, 0, combined, 0, iv.size)
        System.arraycopy(ciphertext, 0, combined, iv.size, ciphertext.size)
        return String(Base64.encode(combined), Charsets.US_ASCII)
    }

    private fun getExistingSecretKey(): SecretKey? {
        val ks = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
        val entry = ks.getEntry(KEY_ALIAS, null) as? KeyStore.SecretKeyEntry
        return entry?.secretKey
    }

    private fun getOrCreateSecretKey(): SecretKey {
        getExistingSecretKey()?.let { return it }
        val generator = KeyGenerator.getInstance(KeyProperties.KEY_ALGORITHM_AES, ANDROID_KEYSTORE)
        val spec = KeyGenParameterSpec.Builder(
            KEY_ALIAS,
            KeyProperties.PURPOSE_ENCRYPT or KeyProperties.PURPOSE_DECRYPT,
        )
            .setBlockModes(KeyProperties.BLOCK_MODE_GCM)
            .setEncryptionPaddings(KeyProperties.ENCRYPTION_PADDING_NONE)
            .setKeySize(256)
            .build()
        generator.init(spec)
        return generator.generateKey()
    }

    private fun deleteSecretKey() {
        runCatching {
            val ks = KeyStore.getInstance(ANDROID_KEYSTORE).apply { load(null) }
            if (ks.containsAlias(KEY_ALIAS)) {
                ks.deleteEntry(KEY_ALIAS)
            }
        }
    }

    internal companion object {
        private const val ANDROID_KEYSTORE = "AndroidKeyStore"
        private const val KEY_ALIAS = "sh.tunn.app.push.v1"
        private const val AES_GCM_TRANSFORMATION = "AES/GCM/NoPadding"
        private const val GCM_IV_LENGTH = 12
        private const val GCM_TAG_BITS = 128
        private const val GCM_TAG_BYTES = 16

        internal fun classifyDecryptError(error: Throwable): DecryptResult {
            var cur: Throwable? = error
            while (cur != null) {
                if (cur is AEADBadTagException ||
                    cur is KeyPermanentlyInvalidatedException ||
                    cur is UnrecoverableKeyException ||
                    cur is InvalidKeyException
                ) {
                    return DecryptResult.PermanentFailure
                }
                cur = cur.cause
            }
            return DecryptResult.TransientFailure
        }
    }
}

/**
 * Encrypted local store for the shared push decryption keychain, the
 * persistent delivered-alert inbox queue, and the dismissed-alert tombstone
 * queue.
 *
 * Values are AES-256-GCM encrypted using an Android Keystore key
 * (`sh.tunn.app.push.v1`) without user-authentication gating so background
 * FCM messages can decrypt while the device is locked (matching iOS
 * `kSecAttrAccessibleAfterFirstUnlock`), and stored in `MODE_PRIVATE`
 * [SharedPreferences] (`sh_tunn_push_store`).
 *
 * All operations synchronize on a process-wide lock so concurrent background
 * [TunnFirebaseMessagingService] writes and foreground [MainActivity] drains
 * never lose alerts or dismissals.
 */
class PushKeyStore internal constructor(
    private val store: PushStoreBackend,
    private val cipher: PushStoreCipher,
) {
    constructor(context: Context) : this(
        SharedPreferencesPushStore(context.applicationContext),
        AndroidKeystoreCipher(),
    )

    private val inboxQueue = PushQueue(
        prefix = INBOX_PREFIX,
        toJson = { it.toJson() },
        fromJson = { DeliveredPushAlert.fromJson(it) },
        idOf = { it.id },
        nodeOf = { it.node },
        roomOf = { it.room },
        timestampOf = { it.receivedAt },
        order = ALERT_ORDER,
    )

    private val dismissedQueue = PushQueue(
        prefix = DISMISSED_PREFIX,
        toJson = { it.toJson() },
        fromJson = { DismissedPushAlert.fromJson(it) },
        idOf = { it.id },
        nodeOf = { it.node },
        roomOf = { it.room },
        timestampOf = { it.dismissedAt },
        order = DISMISSED_ORDER,
    )

    fun writeKeychainData(data: ByteArray): Boolean {
        if (data.isEmpty()) return false
        synchronized(lock) {
            val encoded = cipher.encrypt(data) ?: return false
            return store.putString(KEY_KEYCHAIN, encoded)
        }
    }

    fun readKeychainData(): ByteArray? {
        synchronized(lock) {
            val raw = store.getString(KEY_KEYCHAIN) ?: return null
            return when (val result = cipher.decrypt(raw)) {
                is DecryptResult.Ok -> result.bytes
                is DecryptResult.PermanentFailure -> {
                    Log.w(PUSH_STORE_TAG, "Clearing unreadable encrypted push keychain entry")
                    store.remove(listOf(KEY_KEYCHAIN))
                    null
                }
                is DecryptResult.TransientFailure -> {
                    Log.w(PUSH_STORE_TAG, "Preserving push keychain entry after transient decrypt failure")
                    null
                }
            }
        }
    }

    fun readKeychain(): SharedPushKeychain? {
        val data = readKeychainData() ?: return null
        return SharedPushKeychain.decode(data)
    }

    fun clearKeychain(): Boolean {
        synchronized(lock) {
            return store.remove(listOf(KEY_KEYCHAIN))
        }
    }

    fun isLiveActivityEnabled(): Boolean {
        synchronized(lock) {
            return store.getBoolean(KEY_LIVE_ACTIVITY_ENABLED, false)
        }
    }

    fun setLiveActivityEnabled(enabled: Boolean): Boolean {
        synchronized(lock) {
            if (!enabled) {
                store.remove(listOf(KEY_LAST_LIVE_SUMMARY_TS))
            }
            return store.putBoolean(KEY_LIVE_ACTIVITY_ENABLED, enabled)
        }
    }

    /**
     * Returns the last applied FCM `live_summary` `tunn_ts` Unix timestamp, or
     * `null` if none has been recorded yet.
     */
    fun lastLiveSummaryTimestamp(): Long? {
        synchronized(lock) {
            val raw = store.getLong(KEY_LAST_LIVE_SUMMARY_TS, NO_LIVE_SUMMARY_TS)
            return if (raw >= 0L) raw else null
        }
    }

    /**
     * Atomically checks monotonic ordering for an incoming FCM `live_summary`
     * `tunn_ts` timestamp and persists it if accepted.
     *
     * - Returns `true` when [timestamp] is `null` (legacy/unspecified) without
     *   altering the stored watermark.
     * - Returns `false` when [timestamp] is strictly older than the last
     *   applied timestamp (`timestamp < lastAppliedTimestamp`), preventing
     *   out-of-order FCM deliveries from overwriting newer status.
     * - Returns `true` and advances the stored watermark when
     *   `timestamp >= lastAppliedTimestamp` (allowing same-second transitions
     *   such as `update` followed by `end`).
     */
    fun acceptLiveSummaryTimestamp(timestamp: Long?): Boolean {
        if (timestamp == null) return true
        if (timestamp < 0L) return false
        synchronized(lock) {
            val last = store.getLong(KEY_LAST_LIVE_SUMMARY_TS, NO_LIVE_SUMMARY_TS)
            if (last >= 0L && timestamp < last) {
                return false
            }
            store.putLong(KEY_LAST_LIVE_SUMMARY_TS, timestamp)
            return true
        }
    }

    fun enqueueAlert(
        alert: DeliveredPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (alert.id.isEmpty()) return false
        synchronized(lock) {
            return inboxQueue.enqueueLocked(alert, maxItems)
        }
    }

    /**
     * Atomically checks for a matching dismissed tombstone and enqueues [alert]
     * under a single lock acquisition so a concurrent dismiss cannot race
     * between the check and the write. Returns `false` if already dismissed or
     * if persisting the alert failed.
     */
    fun enqueueAlertIfNotDismissed(
        alert: DeliveredPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (alert.id.isEmpty()) return false
        synchronized(lock) {
            if (dismissedQueue.containsLocked(id = alert.id, node = alert.node, room = alert.room)) {
                return false
            }
            return inboxQueue.enqueueLocked(alert, maxItems)
        }
    }

    /**
     * Reads all queued alerts and deletes ONLY the exact keys that were read,
     * sorted by `receivedAt` ascending then `id` ascending.
     */
    fun drainAll(): List<DeliveredPushAlert> {
        synchronized(lock) {
            return inboxQueue.drainAllLocked()
        }
    }

    fun removeAlert(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        if (id.isEmpty()) return false
        synchronized(lock) {
            return inboxQueue.removeLocked(id = id, node = node, room = room)
        }
    }

    fun clearInbox(): Boolean {
        synchronized(lock) {
            return inboxQueue.clearLocked()
        }
    }

    fun enqueueDismissed(
        record: DismissedPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (record.id.isEmpty()) return false
        synchronized(lock) {
            return dismissedQueue.enqueueLocked(record, maxItems)
        }
    }

    /**
     * Atomically records a dismissed tombstone and removes any matching inbox
     * entry under a single lock acquisition so a concurrent alert delivery
     * cannot interleave between steps.
     */
    fun recordDismissAndRemoveAlert(
        record: DismissedPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (record.id.isEmpty()) return false
        synchronized(lock) {
            val recorded = dismissedQueue.enqueueLocked(record, maxItems)
            inboxQueue.removeLocked(id = record.id, node = record.node, room = record.room)
            return recorded
        }
    }

    fun containsDismissed(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        if (id.isEmpty()) return false
        synchronized(lock) {
            return dismissedQueue.containsLocked(id = id, node = node, room = room)
        }
    }

    fun removeDismissed(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        if (id.isEmpty()) return false
        synchronized(lock) {
            return dismissedQueue.removeLocked(id = id, node = node, room = room)
        }
    }

    /**
     * Reads all queued dismissals and deletes ONLY the exact keys that were read,
     * sorted by `dismissedAt` ascending then `id` ascending.
     */
    fun drainAllDismissed(): List<DismissedPushAlert> {
        synchronized(lock) {
            return dismissedQueue.drainAllLocked()
        }
    }

    fun clearDismissed(): Boolean {
        synchronized(lock) {
            return dismissedQueue.clearLocked()
        }
    }

    /**
     * Clears the shared push keychain, delivered-alert inbox queue, and
     * dismissed-alert tombstone queue while preserving unrelated preferences
     * such as [KEY_LIVE_ACTIVITY_ENABLED] (matching iOS `TunnPushBridge.clearSharedPushKeychain`).
     */
    fun clearSharedPushData(): Boolean {
        synchronized(lock) {
            val keysToRemove = ArrayList<String>()
            keysToRemove.add(KEY_KEYCHAIN)
            keysToRemove.add(KEY_LAST_LIVE_SUMMARY_TS)
            for (key in store.allKeys()) {
                if (key.startsWith(INBOX_PREFIX) || key.startsWith(DISMISSED_PREFIX)) {
                    keysToRemove.add(key)
                }
            }
            return store.remove(keysToRemove)
        }
    }

    fun clearAll(): Boolean {
        synchronized(lock) {
            val keysToRemove = ArrayList<String>()
            keysToRemove.add(KEY_KEYCHAIN)
            keysToRemove.add(KEY_LIVE_ACTIVITY_ENABLED)
            keysToRemove.add(KEY_LAST_LIVE_SUMMARY_TS)
            for (key in store.allKeys()) {
                if (key.startsWith(INBOX_PREFIX) || key.startsWith(DISMISSED_PREFIX)) {
                    keysToRemove.add(key)
                }
            }
            return store.remove(keysToRemove)
        }
    }

    private data class SortableQueueEntry(
        val prefKey: String,
        val itemId: String,
        val timestampMillis: Long,
    )

    private inner class PushQueue<T>(
        private val prefix: String,
        private val toJson: (T) -> String,
        private val fromJson: (String) -> T?,
        private val idOf: (T) -> String,
        private val nodeOf: (T) -> String,
        private val roomOf: (T) -> String,
        private val timestampOf: (T) -> String,
        private val order: Comparator<T>,
    ) {
        fun enqueueLocked(item: T, maxItems: Int): Boolean {
            val plain = toJson(item).toByteArray(Charsets.UTF_8)
            val encoded = cipher.encrypt(plain) ?: return false
            val ok = store.putString(prefix + idOf(item), encoded)
            if (ok && maxItems > 0) {
                pruneExcessLocked(maxItems)
            }
            return ok
        }

        fun drainAllLocked(): List<T> {
            val snapshot = LinkedHashMap<String, String>()
            for ((key, value) in store.allStrings()) {
                if (key.startsWith(prefix)) {
                    snapshot[key] = value
                }
            }
            if (snapshot.isEmpty()) return emptyList()

            val items = ArrayList<T>(snapshot.size)
            val keysToDelete = ArrayList<String>(snapshot.size)
            for ((key, encoded) in snapshot) {
                when (val result = cipher.decrypt(encoded)) {
                    is DecryptResult.Ok -> {
                        keysToDelete.add(key)
                        val item = fromJson(String(result.bytes, Charsets.UTF_8)) ?: continue
                        items.add(item)
                    }
                    is DecryptResult.PermanentFailure -> {
                        keysToDelete.add(key)
                    }
                    is DecryptResult.TransientFailure -> {
                        // Preserve transiently unreadable entries for the next drain.
                    }
                }
            }

            if (keysToDelete.isNotEmpty()) {
                store.remove(keysToDelete)
            }

            items.sortWith(order)
            return items
        }

        fun containsLocked(
            id: String,
            node: String? = null,
            room: String? = null,
        ): Boolean {
            val raw = store.getString(prefix + id) ?: return false
            if (node == null && room == null) return true
            val plain = (cipher.decrypt(raw) as? DecryptResult.Ok)?.bytes ?: return false
            val decoded = fromJson(String(plain, Charsets.UTF_8)) ?: return false
            if (node != null && nodeOf(decoded) != node) return false
            if (room != null && roomOf(decoded) != room) return false
            return true
        }

        fun removeLocked(
            id: String,
            node: String? = null,
            room: String? = null,
        ): Boolean {
            val prefKey = prefix + id
            val raw = store.getString(prefKey) ?: return true
            if (node != null || room != null) {
                val result = cipher.decrypt(raw)
                if (result is DecryptResult.TransientFailure) return false
                val plain = (result as? DecryptResult.Ok)?.bytes
                val decoded = plain?.let { fromJson(String(it, Charsets.UTF_8)) }
                if (decoded != null) {
                    if (node != null && nodeOf(decoded) != node) return true
                    if (room != null && roomOf(decoded) != room) return true
                }
                // If the stored entry is permanently unreadable or malformed, fall through
                // and delete the corrupted entry rather than leaving garbage behind.
            }
            return store.remove(listOf(prefKey))
        }

        fun clearLocked(): Boolean {
            val keys = store.allKeys().filter { it.startsWith(prefix) }
            if (keys.isEmpty()) return true
            return store.remove(keys)
        }

        private fun pruneExcessLocked(maxItems: Int) {
            val entries = ArrayList<Pair<String, String>>()
            for ((key, value) in store.allStrings()) {
                if (key.startsWith(prefix)) {
                    entries.add(key to value)
                }
            }
            if (entries.size <= maxItems) return

            val sortable = entries.map { (prefKey, encoded) ->
                val itemId = prefKey.removePrefix(prefix)
                val timestampMillis = (cipher.decrypt(encoded) as? DecryptResult.Ok)?.bytes
                    ?.let { fromJson(String(it, Charsets.UTF_8)) }
                    ?.let { DeliveredPushAlert.parseTimestampMillis(timestampOf(it)) }
                    ?: Long.MIN_VALUE
                SortableQueueEntry(prefKey, itemId, timestampMillis)
            }.sortedWith(
                compareBy<SortableQueueEntry> { it.timestampMillis }
                    .thenBy { it.itemId }
            )

            val dropCount = sortable.size - maxItems
            val keysToRemove = ArrayList<String>(dropCount)
            for (i in 0 until dropCount) {
                keysToRemove.add(sortable[i].prefKey)
            }
            store.remove(keysToRemove)
        }
    }

    companion object {
        private const val KEY_KEYCHAIN = "keychain"
        private const val KEY_LIVE_ACTIVITY_ENABLED = "live_activity_enabled"
        private const val KEY_LAST_LIVE_SUMMARY_TS = "live_summary_last_ts"
        private const val NO_LIVE_SUMMARY_TS = -1L
        private const val INBOX_PREFIX = "inbox:"
        private const val DISMISSED_PREFIX = "dismissed:"
        const val DEFAULT_MAX_ITEMS = 100

        private val lock = Any()

        private val ALERT_ORDER = compareBy<DeliveredPushAlert>(
            { DeliveredPushAlert.parseTimestampMillis(it.receivedAt) ?: Long.MIN_VALUE },
            { it.id },
        )

        private val DISMISSED_ORDER = compareBy<DismissedPushAlert>(
            { DeliveredPushAlert.parseTimestampMillis(it.dismissedAt) ?: Long.MIN_VALUE },
            { it.id },
        )
    }
}

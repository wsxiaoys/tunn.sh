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
import javax.crypto.Cipher
import javax.crypto.KeyGenerator
import javax.crypto.SecretKey
import javax.crypto.spec.GCMParameterSpec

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
class PushKeyStore(context: Context) {
    private val appContext: Context = context.applicationContext
    private val prefs: SharedPreferences =
        appContext.getSharedPreferences(PREFS_NAME, Context.MODE_PRIVATE)

    fun writeKeychainData(data: ByteArray): Boolean {
        if (data.isEmpty()) return false
        synchronized(lock) {
            val encoded = encrypt(data) ?: return false
            return prefs.edit().putString(KEY_KEYCHAIN, encoded).commit()
        }
    }

    fun readKeychainData(): ByteArray? {
        synchronized(lock) {
            val raw = prefs.getString(KEY_KEYCHAIN, null) ?: return null
            val decrypted = decrypt(raw)
            if (decrypted == null) {
                Log.w(TAG, "Clearing unreadable encrypted push keychain entry")
                prefs.edit().remove(KEY_KEYCHAIN).commit()
            }
            return decrypted
        }
    }

    fun readKeychain(): SharedPushKeychain? {
        val data = readKeychainData() ?: return null
        return SharedPushKeychain.decode(data)
    }

    fun clearKeychain(): Boolean {
        synchronized(lock) {
            return prefs.edit().remove(KEY_KEYCHAIN).commit()
        }
    }

    fun isLiveActivityEnabled(): Boolean {
        synchronized(lock) {
            return prefs.getBoolean(KEY_LIVE_ACTIVITY_ENABLED, false)
        }
    }

    fun setLiveActivityEnabled(enabled: Boolean): Boolean {
        synchronized(lock) {
            return prefs.edit().putBoolean(KEY_LIVE_ACTIVITY_ENABLED, enabled).commit()
        }
    }

    fun enqueueAlert(
        alert: DeliveredPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (alert.id.isEmpty()) return false
        synchronized(lock) {
            return enqueueAlertLocked(alert, maxItems)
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
            if (containsDismissedLocked(id = alert.id, node = alert.node, room = alert.room)) {
                return false
            }
            return enqueueAlertLocked(alert, maxItems)
        }
    }

    /**
     * Reads all queued alerts and deletes ONLY the exact keys that were read,
     * sorted by `receivedAt` ascending then `id` ascending.
     */
    fun drainAll(): List<DeliveredPushAlert> {
        synchronized(lock) {
            val snapshot = LinkedHashMap<String, String>()
            for ((key, value) in prefs.all) {
                if (key.startsWith(INBOX_PREFIX) && value is String) {
                    snapshot[key] = value
                }
            }
            if (snapshot.isEmpty()) return emptyList()

            val alerts = ArrayList<DeliveredPushAlert>(snapshot.size)
            val keysToDelete = ArrayList<String>(snapshot.size)
            for ((key, encoded) in snapshot) {
                keysToDelete.add(key)
                val plain = decrypt(encoded) ?: continue
                val alert = DeliveredPushAlert.fromJson(String(plain, Charsets.UTF_8)) ?: continue
                alerts.add(alert)
            }

            val editor = prefs.edit()
            for (key in keysToDelete) {
                editor.remove(key)
            }
            editor.commit()

            alerts.sortWith(ALERT_ORDER)
            return alerts
        }
    }

    fun removeAlert(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        if (id.isEmpty()) return false
        synchronized(lock) {
            return removeAlertLocked(id = id, node = node, room = room)
        }
    }

    fun clearInbox(): Boolean {
        synchronized(lock) {
            val keys = prefs.all.keys.filter { it.startsWith(INBOX_PREFIX) }
            if (keys.isEmpty()) return true
            val editor = prefs.edit()
            for (key in keys) {
                editor.remove(key)
            }
            return editor.commit()
        }
    }

    fun enqueueDismissed(
        record: DismissedPushAlert,
        maxItems: Int = DEFAULT_MAX_ITEMS,
    ): Boolean {
        if (record.id.isEmpty()) return false
        synchronized(lock) {
            return enqueueDismissedLocked(record, maxItems)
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
            val recorded = enqueueDismissedLocked(record, maxItems)
            removeAlertLocked(id = record.id, node = record.node, room = record.room)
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
            return containsDismissedLocked(id = id, node = node, room = room)
        }
    }

    fun removeDismissed(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        if (id.isEmpty()) return false
        synchronized(lock) {
            return removeDismissedLocked(id = id, node = node, room = room)
        }
    }

    /**
     * Reads all queued dismissals and deletes ONLY the exact keys that were read,
     * sorted by `dismissedAt` ascending then `id` ascending.
     */
    fun drainAllDismissed(): List<DismissedPushAlert> {
        synchronized(lock) {
            val snapshot = LinkedHashMap<String, String>()
            for ((key, value) in prefs.all) {
                if (key.startsWith(DISMISSED_PREFIX) && value is String) {
                    snapshot[key] = value
                }
            }
            if (snapshot.isEmpty()) return emptyList()

            val records = ArrayList<DismissedPushAlert>(snapshot.size)
            val keysToDelete = ArrayList<String>(snapshot.size)
            for ((key, encoded) in snapshot) {
                keysToDelete.add(key)
                val plain = decrypt(encoded) ?: continue
                val record = DismissedPushAlert.fromJson(String(plain, Charsets.UTF_8)) ?: continue
                records.add(record)
            }

            val editor = prefs.edit()
            for (key in keysToDelete) {
                editor.remove(key)
            }
            editor.commit()

            records.sortWith(DISMISSED_ORDER)
            return records
        }
    }

    fun clearDismissed(): Boolean {
        synchronized(lock) {
            val keys = prefs.all.keys.filter { it.startsWith(DISMISSED_PREFIX) }
            if (keys.isEmpty()) return true
            val editor = prefs.edit()
            for (key in keys) {
                editor.remove(key)
            }
            return editor.commit()
        }
    }

    fun clearAll(): Boolean {
        synchronized(lock) {
            val editor = prefs.edit()
                .remove(KEY_KEYCHAIN)
                .remove(KEY_LIVE_ACTIVITY_ENABLED)
            for (key in prefs.all.keys) {
                if (key.startsWith(INBOX_PREFIX) || key.startsWith(DISMISSED_PREFIX)) {
                    editor.remove(key)
                }
            }
            return editor.commit()
        }
    }

    private fun enqueueAlertLocked(
        alert: DeliveredPushAlert,
        maxItems: Int,
    ): Boolean {
        val plain = alert.toJson().toByteArray(Charsets.UTF_8)
        val encoded = encrypt(plain) ?: return false
        val ok = prefs.edit().putString(INBOX_PREFIX + alert.id, encoded).commit()
        if (ok && maxItems > 0) {
            pruneExcessLocked(maxItems)
        }
        return ok
    }

    private fun removeAlertLocked(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        val prefKey = INBOX_PREFIX + id
        val raw = prefs.getString(prefKey, null) ?: return true
        if (node != null || room != null) {
            val plain = decrypt(raw)
            val decoded = plain?.let { DeliveredPushAlert.fromJson(String(it, Charsets.UTF_8)) }
            if (decoded != null) {
                if (node != null && decoded.node != node) return true
                if (room != null && decoded.room != room) return true
            }
            // If the stored entry cannot be decrypted or decoded, fall through
            // and delete the corrupted entry rather than leaving garbage behind.
        }
        return prefs.edit().remove(prefKey).commit()
    }

    private fun enqueueDismissedLocked(
        record: DismissedPushAlert,
        maxItems: Int,
    ): Boolean {
        val plain = record.toJson().toByteArray(Charsets.UTF_8)
        val encoded = encrypt(plain) ?: return false
        val ok = prefs.edit().putString(DISMISSED_PREFIX + record.id, encoded).commit()
        if (ok && maxItems > 0) {
            pruneExcessDismissedLocked(maxItems)
        }
        return ok
    }

    private fun containsDismissedLocked(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        val raw = prefs.getString(DISMISSED_PREFIX + id, null) ?: return false
        if (node == null && room == null) return true
        val plain = decrypt(raw) ?: return false
        val decoded = DismissedPushAlert.fromJson(String(plain, Charsets.UTF_8))
            ?: return false
        if (node != null && decoded.node != node) return false
        if (room != null && decoded.room != room) return false
        return true
    }

    private fun removeDismissedLocked(
        id: String,
        node: String? = null,
        room: String? = null,
    ): Boolean {
        val prefKey = DISMISSED_PREFIX + id
        val raw = prefs.getString(prefKey, null) ?: return true
        if (node != null || room != null) {
            val plain = decrypt(raw)
            val decoded = plain?.let { DismissedPushAlert.fromJson(String(it, Charsets.UTF_8)) }
            if (decoded != null) {
                if (node != null && decoded.node != node) return true
                if (room != null && decoded.room != room) return true
            }
            // If the stored entry cannot be decrypted or decoded, fall through
            // and delete the corrupted entry rather than leaving garbage behind.
        }
        return prefs.edit().remove(prefKey).commit()
    }

    private fun pruneExcessLocked(maxItems: Int) {
        val entries = ArrayList<Pair<String, String>>()
        for ((key, value) in prefs.all) {
            if (key.startsWith(INBOX_PREFIX) && value is String) {
                entries.add(key to value)
            }
        }
        if (entries.size <= maxItems) return

        data class SortableItem(
            val prefKey: String,
            val alertId: String,
            val receivedAtMillis: Long,
        )

        val sortable = entries.map { (prefKey, encoded) ->
            val alertId = prefKey.removePrefix(INBOX_PREFIX)
            val receivedAtMillis = decrypt(encoded)
                ?.let { DeliveredPushAlert.fromJson(String(it, Charsets.UTF_8)) }
                ?.let { DeliveredPushAlert.parseTimestampMillis(it.receivedAt) }
                ?: Long.MIN_VALUE
            SortableItem(prefKey, alertId, receivedAtMillis)
        }.sortedWith(
            compareBy<SortableItem> { it.receivedAtMillis }
                .thenBy { it.alertId }
        )

        val dropCount = sortable.size - maxItems
        val editor = prefs.edit()
        for (i in 0 until dropCount) {
            editor.remove(sortable[i].prefKey)
        }
        editor.commit()
    }

    private fun pruneExcessDismissedLocked(maxItems: Int) {
        val entries = ArrayList<Pair<String, String>>()
        for ((key, value) in prefs.all) {
            if (key.startsWith(DISMISSED_PREFIX) && value is String) {
                entries.add(key to value)
            }
        }
        if (entries.size <= maxItems) return

        data class SortableDismissedItem(
            val prefKey: String,
            val alertId: String,
            val dismissedAtMillis: Long,
        )

        val sortable = entries.map { (prefKey, encoded) ->
            val alertId = prefKey.removePrefix(DISMISSED_PREFIX)
            val dismissedAtMillis = decrypt(encoded)
                ?.let { DismissedPushAlert.fromJson(String(it, Charsets.UTF_8)) }
                ?.let { DeliveredPushAlert.parseTimestampMillis(it.dismissedAt) }
                ?: Long.MIN_VALUE
            SortableDismissedItem(prefKey, alertId, dismissedAtMillis)
        }.sortedWith(
            compareBy<SortableDismissedItem> { it.dismissedAtMillis }
                .thenBy { it.alertId }
        )

        val dropCount = sortable.size - maxItems
        val editor = prefs.edit()
        for (i in 0 until dropCount) {
            editor.remove(sortable[i].prefKey)
        }
        editor.commit()
    }

    private fun encrypt(plaintext: ByteArray): String? {
        return try {
            encryptWithKey(getOrCreateSecretKey(), plaintext)
        } catch (firstError: Throwable) {
            if (!isPermanentKeyInvalidation(firstError)) {
                Log.w(TAG, "Android Keystore encrypt failed transiently; preserving existing key", firstError)
                return null
            }
            Log.w(TAG, "Android Keystore key permanently invalidated; regenerating key", firstError)
            try {
                deleteSecretKey()
                encryptWithKey(getOrCreateSecretKey(), plaintext)
            } catch (secondError: Throwable) {
                Log.w(TAG, "Android Keystore unavailable; skipping encrypted write", secondError)
                null
            }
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

    private fun decrypt(encoded: String): ByteArray? {
        return try {
            val combined = Base64.decode(encoded)
            if (combined.size <= GCM_IV_LENGTH + GCM_TAG_BYTES) return null
            val key = getExistingSecretKey() ?: return null
            val iv = combined.copyOfRange(0, GCM_IV_LENGTH)
            val ciphertext = combined.copyOfRange(GCM_IV_LENGTH, combined.size)
            val cipher = Cipher.getInstance(AES_GCM_TRANSFORMATION)
            cipher.init(Cipher.DECRYPT_MODE, key, GCMParameterSpec(GCM_TAG_BITS, iv))
            cipher.doFinal(ciphertext)
        } catch (e: Throwable) {
            Log.w(TAG, "Failed to decrypt stored push entry", e)
            null
        }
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

    companion object {
        private const val TAG = "TunnPushKeyStore"
        private const val PREFS_NAME = "sh_tunn_push_store"
        private const val KEY_KEYCHAIN = "keychain"
        private const val KEY_LIVE_ACTIVITY_ENABLED = "live_activity_enabled"
        private const val INBOX_PREFIX = "inbox:"
        private const val DISMISSED_PREFIX = "dismissed:"
        private const val ANDROID_KEYSTORE = "AndroidKeyStore"
        private const val KEY_ALIAS = "sh.tunn.app.push.v1"
        private const val AES_GCM_TRANSFORMATION = "AES/GCM/NoPadding"
        private const val GCM_IV_LENGTH = 12
        private const val GCM_TAG_BITS = 128
        private const val GCM_TAG_BYTES = 16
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

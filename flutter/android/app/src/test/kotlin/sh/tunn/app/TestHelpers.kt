package sh.tunn.app

import org.json.JSONObject
import org.junit.Assert.assertNotNull
import java.io.File
import java.util.Base64

internal fun loadTestFixture(relativePath: String): JSONObject {
    var dir: File? = File(System.getProperty("user.dir") ?: ".").absoluteFile
    var fixture: File? = null
    while (dir != null) {
        val candidate = File(dir, relativePath)
        if (candidate.isFile) {
            fixture = candidate
            break
        }
        dir = dir.parentFile
    }
    assertNotNull(
        "Could not locate $relativePath from user.dir=${System.getProperty("user.dir")}",
        fixture,
    )
    return JSONObject(fixture!!.readText(Charsets.UTF_8))
}

internal class InMemoryPushStoreBackend : PushStoreBackend {
    private val values = LinkedHashMap<String, Any>()

    override fun allKeys(): Set<String> = values.keys.toSet()

    override fun allStrings(): Map<String, String> =
        values.entries.mapNotNull { (k, v) -> (v as? String)?.let { k to it } }.toMap()

    override fun getString(key: String): String? = values[key] as? String

    override fun putString(key: String, value: String): Boolean {
        values[key] = value
        return true
    }

    override fun remove(keys: Collection<String>): Boolean {
        keys.forEach { values.remove(it) }
        return true
    }

    override fun getBoolean(key: String, default: Boolean): Boolean =
        (values[key] as? Boolean) ?: default

    override fun putBoolean(key: String, value: Boolean): Boolean {
        values[key] = value
        return true
    }

    override fun getLong(key: String, default: Long): Long =
        (values[key] as? Long) ?: default

    override fun putLong(key: String, value: Long): Boolean {
        values[key] = value
        return true
    }
}

internal class FakePushStoreCipher(
    var failureMode: DecryptResult? = null,
) : PushStoreCipher {
    override fun encrypt(plaintext: ByteArray): String? =
        Base64.getEncoder().encodeToString(plaintext)

    override fun decrypt(encoded: String): DecryptResult {
        failureMode?.let { return it }
        val bytes = runCatching { Base64.getDecoder().decode(encoded) }.getOrNull()
            ?: return DecryptResult.PermanentFailure
        return DecryptResult.Ok(bytes)
    }
}

internal fun inMemoryPushKeyStore(
    backend: InMemoryPushStoreBackend = InMemoryPushStoreBackend(),
    cipher: FakePushStoreCipher = FakePushStoreCipher(),
): PushKeyStore = PushKeyStore(backend, cipher)

/**
 * Deterministic virtual-time scheduler for JVM unit tests of bounded
 * trailing-edge coalescing (debounce + maxWait).
 */
internal class VirtualScheduler : NetworkPathScheduler {
    private data class ScheduledTask(
        val id: Long,
        val runAtMs: Long,
        val task: Runnable,
        var cancelled: Boolean = false,
    )

    var nowMs: Long = 0L
        private set
    var scheduleCount: Int = 0
        private set
    private var nextId: Long = 0L
    private val tasks = mutableListOf<ScheduledTask>()

    override fun schedule(delayMs: Long, task: Runnable): NetworkPathCancellable {
        scheduleCount++
        val entry = ScheduledTask(
            id = ++nextId,
            runAtMs = nowMs + delayMs,
            task = task,
        )
        tasks.add(entry)
        return NetworkPathCancellable { entry.cancelled = true }
    }

    fun advanceBy(deltaMs: Long) {
        require(deltaMs >= 0) { "deltaMs must be non-negative" }
        val targetMs = nowMs + deltaMs
        while (true) {
            val next = tasks
                .filter { !it.cancelled && it.runAtMs <= targetMs }
                .minWithOrNull(compareBy<ScheduledTask> { it.runAtMs }.thenBy { it.id })
                ?: break
            tasks.remove(next)
            nowMs = next.runAtMs
            next.task.run()
        }
        nowMs = targetMs
        tasks.removeAll { it.cancelled }
    }

    fun pendingCount(): Int = tasks.count { !it.cancelled }
}

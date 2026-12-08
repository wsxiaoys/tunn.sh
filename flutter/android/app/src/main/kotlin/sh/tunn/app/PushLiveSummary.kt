package sh.tunn.app

/**
 * Desensitized room-level agent count summary carried by an FCM `live_summary`
 * data-only push (`tunn_v=1`, `tunn_kind=live_summary`,
 * `tunn_event=update|end`).
 */
data class PushLiveSummary(
    val working: Int,
    val blocked: Int,
    val error: Int,
    val done: Int,
    val isEnd: Boolean,
    val timestamp: Long? = null,
) {
    companion object {
        fun fromFcmData(data: Map<String, String>): PushLiveSummary? {
            if (data.isEmpty()) return null
            if (data["tunn_v"] != "1") return null
            if (data["tunn_kind"] != "live_summary") return null

            val isEnd = when (data["tunn_event"]) {
                "update" -> false
                "end" -> true
                else -> return null
            }

            val working = parseNonNegativeInt(data["tunn_working"], required = true) ?: return null
            val blocked = parseNonNegativeInt(data["tunn_blocked"], required = true) ?: return null
            val error = parseNonNegativeInt(data["tunn_error"], required = true) ?: return null
            val done = parseNonNegativeInt(data["tunn_done"], required = false) ?: return null

            val rawTs = data["tunn_ts"]
            val timestamp = if (rawTs.isNullOrEmpty()) {
                null
            } else {
                val parsed = rawTs.toLongOrNull() ?: return null
                if (parsed < 0L) return null
                parsed
            }

            return PushLiveSummary(
                working = working,
                blocked = blocked,
                error = error,
                done = done,
                isEnd = isEnd,
                timestamp = timestamp,
            )
        }

        private fun parseNonNegativeInt(raw: String?, required: Boolean): Int? {
            if (raw == null || raw.isEmpty()) {
                return if (required) null else 0
            }
            for (ch in raw) {
                if (ch !in '0'..'9') return null
            }
            val parsed = raw.toIntOrNull() ?: return null
            return if (parsed >= 0) parsed else null
        }
    }
}

/**
 * Rendered Option A copy for the Android ongoing Live Status notification
 * (mirrors iOS `TunnLiveActivityDisplay`).
 */
data class LiveSummaryPresentation(
    val title: String,
    val text: String,
    val ongoing: Boolean,
)

fun formatLiveSummaryNotification(
    working: Int,
    blocked: Int,
    error: Int,
    done: Int,
    isEnd: Boolean,
): LiveSummaryPresentation {
    val w = maxOf(0, working)
    val b = maxOf(0, blocked)
    val e = maxOf(0, error)
    if (isEnd || (w + b + e == 0)) {
        return LiveSummaryPresentation(
            title = "All done",
            text = "No active agents",
            ongoing = false,
        )
    }

    if (e > 0) {
        val parts = ArrayList<String>(3)
        parts.add("$e error")
        if (b > 0) parts.add("$b blocked")
        if (w > 0) parts.add("$w working")
        return LiveSummaryPresentation(
            title = parts.joinToString(" · "),
            text = "Attention required · Tap for Inbox",
            ongoing = true,
        )
    }

    if (b > 0) {
        val parts = ArrayList<String>(2)
        parts.add("$b blocked")
        if (w > 0) parts.add("$w working")
        return LiveSummaryPresentation(
            title = parts.joinToString(" · "),
            text = "Input needed · Tap to open Inbox",
            ongoing = true,
        )
    }

    return LiveSummaryPresentation(
        title = "$w working",
        text = "Agents running · Tap for Inbox",
        ongoing = true,
    )
}

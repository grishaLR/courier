package social.courier.app.model

import java.time.Instant

/**
 * A thread someone follows: replies under its anchors (the posts they
 * followed from) notify them. From GET /threads and POST /threads/follow.
 */
data class ThreadFollow(
    val root: String,
    val anchors: List<String> = emptyList(),
    val how: String = "manual",
    val title: String? = null,
    val followedAt: String,
    val lastActivity: String,
) {
    /** When the last reply in their branch came (or the follow). */
    val lastActivityInstant: Instant?
        get() = runCatching { Instant.parse(lastActivity) }.getOrNull()
}

data class ThreadList(val threads: List<ThreadFollow> = emptyList(), val max: Int = 50)

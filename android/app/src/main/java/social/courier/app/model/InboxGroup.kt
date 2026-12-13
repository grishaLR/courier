package social.courier.app.model

import java.time.Duration
import java.time.OffsetDateTime

/**
 * One row of the inbox: a notification on its own, or several that say the
 * same kind of thing ("Alice and 2 others liked your post · 1 repost").
 *
 * The rule matches the server's push batching (cmd/server batchKey) and the
 * iOS app: likes, favorites, reposts, stars and reactions on one post go
 * together, and follows (or subscriptions) per app. A group ends where 30
 * minutes pass between one of its notifications and the next.
 */
data class InboxEntry(
    /** Newest first; never empty. */
    val members: List<CourierNotification>,
) {
    val newest: CourierNotification get() = members.first()
    val isGroup: Boolean get() = members.size > 1

    /** Stable while the group grows: its oldest notification's key. */
    val key: String
        get() = if (isGroup) "group|" + members.last().let { it.uri + it.createdAt }
        else newest.uri + newest.createdAt

    /** The kind the row speaks of: the newest notification's. */
    val mainType: NotificationType? get() = newest.type

    /** Everyone who did the main kind, newest first, each once. */
    val people: List<CourierNotification>
        get() = members.filter { it.type == mainType }.distinctBy { it.fromDid }

    /** "Alice", "Alice and 1 other", "Alice and 2 others". */
    val who: String
        get() = when (val others = people.size - 1) {
            in Int.MIN_VALUE..0 -> newest.displayName
            1 -> "${newest.displayName} and 1 other"
            else -> "${newest.displayName} and $others others"
        }

    /** "liked your post", then the other kinds' counts: "· 1 repost". */
    val action: String
        get() {
            val parts = mutableListOf(newest.actionText)
            for (type in InboxGrouping.countedTypes) {
                if (type == mainType) continue
                val n = members.count { it.type == type }
                val noun = InboxGrouping.nouns[type] ?: continue
                if (n > 0) parts += if (n == 1) "1 ${noun.first}" else "$n ${noun.second}"
            }
            return parts.joinToString(" · ")
        }

    /**
     * The list "see all" opens: each person once per kind, newest first (a
     * like undone and done again is one line).
     */
    val lines: List<CourierNotification>
        get() = members.distinctBy { it.fromDid to it.type }

    /** Avatars to stack on the row: one per person, newest first. */
    val avatars: List<String>
        get() = members.distinctBy { it.fromDid }.mapNotNull { it.fromAvatar?.takeIf(String::isNotEmpty) }
}

object InboxGrouping {
    /** How long a group waits for its next notification before it ends. */
    val gap: Duration = Duration.ofMinutes(30)

    /** Kinds counted beside the main one, in this order. */
    val countedTypes = listOf(
        NotificationType.LIKE, NotificationType.FAVORITE, NotificationType.REPOST,
        NotificationType.STAR, NotificationType.REACTION,
    )

    val nouns = mapOf(
        NotificationType.LIKE to ("like" to "likes"),
        NotificationType.FAVORITE to ("favorite" to "favorites"),
        NotificationType.REPOST to ("repost" to "reposts"),
        NotificationType.STAR to ("star" to "stars"),
        NotificationType.REACTION to ("reaction" to "reactions"),
    )

    /**
     * What a notification groups under; null when it stands alone. One
     * missing details stays alone, to keep its "Load details".
     */
    fun key(n: CourierNotification): String? {
        if (n.isIncomplete) return null
        return when (n.type) {
            in countedTypes -> n.subjectUri?.takeIf { it.isNotEmpty() && n.threadRoot == null }?.let { "subject|$it" }
            NotificationType.FOLLOW, NotificationType.SUBSCRIPTION -> "${n.type}|${n.collection}"
            else -> null
        }
    }

    /** Groups a newest-first list. A group sits where its newest notification was. */
    fun group(notifications: List<CourierNotification>): List<InboxEntry> {
        val rows = mutableListOf<MutableList<CourierNotification>>()
        val open = mutableMapOf<String, Int>() // key → index in rows
        for (n in notifications) {
            val key = key(n)
            if (key == null) {
                rows += mutableListOf(n)
                continue
            }
            val i = open[key]
            val last = i?.let { rows[it].last() }
            val a = last?.let { time(it.createdAt) }
            val b = time(n.createdAt)
            if (i != null && a != null && b != null && Duration.between(b, a) <= gap) {
                rows[i] += n
            } else {
                open[key] = rows.size
                rows += mutableListOf(n)
            }
        }
        return rows.map(::InboxEntry)
    }

    private fun time(s: String): OffsetDateTime? = try {
        OffsetDateTime.parse(s)
    } catch (_: Exception) {
        null
    }
}

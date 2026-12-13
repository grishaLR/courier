package social.courier.app.model

import org.junit.Assert.assertEquals
import org.junit.Assert.assertTrue
import org.junit.Test

/** The same cases as the iOS app's InboxGroupTests: both group alike. */
class InboxGroupTest {
    private val post = "at://did:plc:me/app.bsky.feed.post/p"

    private fun notif(
        type: NotificationType,
        from: String,
        at: String,
        subject: String? = null,
        collection: String = "app.bsky.feed.like",
        incomplete: List<String>? = null,
        threadRoot: String? = null,
    ) = CourierNotification(
        type = type, fromDid = from, forDid = "did:plc:me", collection = collection,
        uri = "at://$from/$collection/$at", subjectUri = subject, fromName = from.removePrefix("did:plc:"),
        createdAt = "2026-12-13T${at}Z", incomplete = incomplete, threadRoot = threadRoot,
    )

    @Test fun groupsLikesAndRepostsOnOnePost() {
        val rows = InboxGrouping.group(listOf(
            notif(NotificationType.LIKE, "did:plc:alice", "12:10:00", post),
            notif(NotificationType.REPLY, "did:plc:dan", "12:09:00", post, "app.bsky.feed.post"),
            notif(NotificationType.REPOST, "did:plc:bob", "12:08:00", post, "app.bsky.feed.repost"),
            notif(NotificationType.LIKE, "did:plc:carol", "12:05:00", post),
            notif(NotificationType.LIKE, "did:plc:erin", "12:01:00", post),
        ))
        assertEquals(2, rows.size)
        assertEquals(4, rows[0].members.size)
        assertEquals("alice and 2 others", rows[0].who)
        assertEquals("liked your post · 1 repost", rows[0].action)
        assertEquals(NotificationType.REPLY, rows[1].newest.type)
    }

    @Test fun endsAGroupAfterThirtyQuietMinutes() {
        val rows = InboxGrouping.group(listOf(
            notif(NotificationType.LIKE, "did:plc:alice", "13:00:00", post),
            notif(NotificationType.LIKE, "did:plc:bob", "12:40:00", post),
            notif(NotificationType.LIKE, "did:plc:carol", "12:05:00", post),
        ))
        assertEquals(listOf(2, 1), rows.map { it.members.size })
    }

    @Test fun keepsPostsAppsAndOddOnesApart() {
        val rows = InboxGrouping.group(listOf(
            notif(NotificationType.LIKE, "did:plc:alice", "12:03:00", post),
            notif(NotificationType.LIKE, "did:plc:bob", "12:02:00", post + "2"),
            notif(NotificationType.FOLLOW, "did:plc:carol", "12:01:30", collection = "app.bsky.graph.follow"),
            notif(NotificationType.FOLLOW, "did:plc:dan", "12:01:00", collection = "sh.tangled.graph.follow"),
            notif(NotificationType.LIKE, "did:plc:erin", "12:00:30", post, incomplete = listOf("profile")),
            notif(NotificationType.LIKE, "did:plc:fay", "12:00:10", post, threadRoot = "at://did:plc:me/app.bsky.feed.post/root"),
        ))
        assertTrue(rows.none { it.isGroup })
    }

    @Test fun groupsFollowsPerApp() {
        val rows = InboxGrouping.group(listOf(
            notif(NotificationType.FOLLOW, "did:plc:alice", "12:02:00", collection = "app.bsky.graph.follow"),
            notif(NotificationType.FOLLOW, "did:plc:bob", "12:01:00", collection = "app.bsky.graph.follow"),
        ))
        assertEquals(1, rows.size)
        assertEquals("alice and 1 other", rows[0].who)
        assertEquals("followed you", rows[0].action)
    }

    @Test fun countsEachPersonOnce() {
        val rows = InboxGrouping.group(listOf(
            notif(NotificationType.LIKE, "did:plc:alice", "12:02:00", post),
            notif(NotificationType.LIKE, "did:plc:alice", "12:01:00", post),
        ))
        assertEquals("alice", rows[0].who)
        assertEquals(1, rows[0].lines.size)
    }

    @Test fun keepsItsKeyAsItGrows() {
        val older = notif(NotificationType.LIKE, "did:plc:bob", "12:01:00", post)
        val a = InboxGrouping.group(listOf(notif(NotificationType.LIKE, "did:plc:alice", "12:02:00", post), older))
        val b = InboxGrouping.group(listOf(notif(NotificationType.LIKE, "did:plc:carol", "12:03:00", post)) + a[0].members)
        assertEquals(a[0].key, b[0].key)
    }
}

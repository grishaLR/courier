package social.courier.app.model

/**
 * What "see more" shows for a notification: their record (the reply,
 * comment or quote) and the subject (what they reacted to), each with its
 * full text and media; for a follow, who followed. From POST
 * /notifications/details, or /notifications/details/link with a push's link.
 */
data class NotificationDetails(
    val theirs: DetailSide? = null,
    val subject: DetailSide? = null,
    val profile: ProfileCard? = null,
) {
    val isEmpty: Boolean get() = theirs == null && subject == null && profile == null
    val partlyMissing: Boolean get() = theirs?.missing == true || subject?.missing == true
}

/** Who followed (or subscribed). */
data class ProfileCard(
    val did: String,
    val handle: String? = null,
    val displayName: String? = null,
    val avatar: String? = null,
    val description: String? = null,
    /** The account is labelled adult or graphic: its avatar stays hidden. */
    val sensitive: Boolean? = null,
) {
    val name: String get() = displayName?.takeIf { it.isNotBlank() } ?: handle?.takeIf { it.isNotBlank() } ?: did
}

data class DetailSide(
    val uri: String,
    val text: String? = null,
    val media: List<MediaItem>? = null,
    /** How many there are; [media] holds the first few. */
    val mediaCount: Int? = null,
    /** A fetch failed on the server: worth trying again later. */
    val missing: Boolean? = null,
    /** Labelled adult or graphic (or not checked): media hidden until tapped. */
    val sensitive: Boolean? = null,
) {
    val items: List<MediaItem> get() = media.orEmpty()
    /** Shown beyond the tiles ("+N"). */
    val more: Int get() = maxOf(0, (mediaCount ?: items.size) - items.size)
}

data class MediaItem(
    val kind: String, // "image" or "video"
    val thumb: String? = null,
    val full: String? = null,
    val alt: String? = null,
    val aspectRatio: AspectRatio? = null,
) {
    val isVideo: Boolean get() = kind == "video"

    data class AspectRatio(val width: Int, val height: Int) {
        val value: Float get() = if (height > 0) width.toFloat() / height else 1f
    }
}

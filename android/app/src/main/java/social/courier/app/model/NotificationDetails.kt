package social.courier.app.model

/**
 * What "see more" shows for a notification: their record (the reply,
 * comment or quote) and the subject (what they reacted to), each with its
 * full text and media. From POST /notifications/details.
 */
data class NotificationDetails(
    val theirs: DetailSide? = null,
    val subject: DetailSide? = null,
) {
    val isEmpty: Boolean get() = theirs == null && subject == null
    val partlyMissing: Boolean get() = theirs?.missing == true || subject?.missing == true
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

package social.courier.app.model

/** Who you hear about when they go live on Stream.place. */
data class LiveSettings(
    /** "off", "mutuals" or "follows". */
    val level: String,
    /** People added by hand: they notify you whatever the level. */
    val people: List<LivePerson> = emptyList(),
    /** People the level covers who asked for no notifications on their latest stream. */
    val quietFollows: List<String> = emptyList(),
)

/** [pushOff]: they asked for no notifications on their latest stream, so theirs send none. */
data class LivePerson(val did: String, val pushOff: Boolean = false)

package social.courier.app.model

data class AppInfo(
    val collectionPrefix: String,
    val appName: String,
    val appUrl: String,
    val category: String,
    val description: String? = null,
    val faviconUrl: String? = null,
    val alternativeFor: String? = null,
    /** Off until switched on (statuses from everyone you follow). */
    val defaultOff: Boolean = false
)

data class AppGroup(
    val category: String,
    val apps: List<AppInfo>
)

data class UserAppsResponse(
    val yourApps: List<AppGroup>,
    val discoverApps: List<AppGroup>?
)

/** Apps outside the catalog that have notified you (GET catalog/user/other-apps). */
data class OtherAppsResponse(
    /** The switch for them all, as saved (on when never set). */
    val enabled: Boolean = true,
    /** Its key in the per-app settings. */
    val key: String = "_otherApps",
    val apps: List<OtherApp> = emptyList()
)

data class OtherApp(
    /** The app's name for now: its collections' first two parts (com.example). */
    val namespace: String,
    val lastSeen: Long,
    val enabled: Boolean
)

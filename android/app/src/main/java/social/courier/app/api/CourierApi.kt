package social.courier.app.api

import retrofit2.http.*
import social.courier.app.model.CourierNotification
import social.courier.app.model.OtherAppsResponse
import social.courier.app.model.Preferences
import social.courier.app.model.UserAppsResponse

data class ChallengeResponse(val challenge: String)
data class VerifyResponse(val did: String, val verified: Boolean)
data class PushKeys(val p256dh: String, val auth: String)
data class RegisterRequest(
    val handle: String? = null,
    val did: String? = null,
    val deviceToken: String,
    val platform: String = "android",
    val pushKeys: PushKeys? = null,
    val preferences: Preferences? = null,
    val deviceName: String = social.courier.app.service.DeviceIdentity.name,
    val notificationsOn: Boolean? = social.courier.app.service.DeviceIdentity.notificationsOn(),
    /** This app ignores check pushes quietly (see PushTransport.onCheckPush). */
    val checks: Boolean = true,
)
/** Where this device receives pushes. An empty [deviceToken] means "nowhere right now". */
data class DeviceTokenRequest(
    val deviceToken: String,
    val platform: String,
    val pushKeys: PushKeys? = null,
    val deviceName: String = social.courier.app.service.DeviceIdentity.name,
    val notificationsOn: Boolean? = social.courier.app.service.DeviceIdentity.notificationsOn(),
    /** This app ignores check pushes quietly (see PushTransport.onCheckPush). */
    val checks: Boolean = true,
)
data class NotificationsReport(val notificationsOn: Boolean)
/** One of the account's devices, from GET /devices. */
data class DeviceInfo(
    val id: String,
    val name: String? = null,
    val platform: String,
    val canPush: Boolean,
    val addedAt: Long,
    val lastSeen: Long,
    /** The device asking: this one. */
    val current: Boolean,
    /** Last expanded a notification or tapped one of its actions (0: never). */
    val activeAt: Long = 0,
) {
    /** The latest sign of use: registering, or using a notification. */
    val lastActive: Long get() = maxOf(lastSeen, activeAt)

    val displayName: String
        get() = name?.takeIf { it.isNotBlank() } ?: when (platform) {
            "ios" -> "iPhone or iPad"
            "android", "unifiedpush" -> "Android"
            else -> "Device"
        }
}
/** Gson skips constructors, so a missing field is null or 0, not a default: read through [list] and [limit]. */
data class DeviceList(val devices: List<DeviceInfo>? = null, val max: Int = 0) {
    val list: List<DeviceInfo> get() = devices.orEmpty()
    val limit: Int get() = if (max > 0) max else 10
}
/** An app that delivers notifications by pushing to Courier (e.g. Colibri). */
data class ConnectableApp(
    val app: String,
    val appName: String,
    val appUrl: String,
    val faviconUrl: String?,
    val connected: Boolean,
)
data class ConnectStartRequest(val mobile: Boolean = true)
data class ConnectStartResponse(val authorizationURL: String)
data class PushConfigResponse(val unifiedPush: Boolean, val vapidPublicKey: String?)
data class RegisterResponse(val did: String, val status: String)
data class StatusResponse(val status: String)

data class HydrateRequest(val uri: String)

/** A push's signed link to its details. [expanded]: someone opened it to see more (Android builds it on arrival: false). */
data class DetailsLinkRequest(val t: String, val expanded: Boolean = false)
data class SweepApproveRequest(val sig: String)
data class SweepApproveResponse(val summary: String? = null)

/** "Load all details": up to 30 at once. */
data class HydrateBatchRequest(val uris: List<String>)
data class HydrateBatch(
    val notifications: List<CourierNotification>?,
    /** Out of time before these were tried: still worth loading. */
    val notReached: List<String>? = null,
)

/** A stretch Courier wasn't listening, and what catch-up found for this account. */
data class CatchupWindow(val from: String, val to: String, val done: Boolean, val found: Int) {
    val id: String get() = "$from|$to"
}

/** checking: catch-up is running for this account now (null from older servers). */
data class CatchupResponse(val windows: List<CatchupWindow>? = null, val checking: Boolean? = null)

/** [did] releases the device for one account; without it, for every account on it. */
data class ReleaseTokenRequest(val deviceToken: String, val did: String? = null)
/** What /status says: each service Courier relies on, and a banner when delivery is affected. */
data class ServiceStatus(
    val state: String,
    val banner: String? = null,
    val since: String? = null,
    val components: List<StatusComponent> = emptyList(),
    val checkedAt: String? = null,
)
data class StatusComponent(
    val id: String,
    val name: String,
    val role: String,
    val state: String,
    val detail: String? = null,
    val since: String? = null,
)
data class TestPushResult(val sent: Boolean, val error: String? = null, val status: ServiceStatus? = null)
data class SuggestAppRequest(val collection: String, val appName: String, val appURL: String)
data class BlogSub(
    val publicationUri: String,
    val authorDid: String,
    val blogName: String,
    val platform: String,
    val webUrl: String?,
    val iconUrl: String?,
    val enabled: Boolean,
)
data class BlogPrefRequest(val publicationUri: String, val enabled: Boolean)
/** A Bluesky post's at-uri: any post in the thread to follow or silence. */
data class ThreadUriRequest(val uri: String)
data class SilenceResponse(val root: String)
data class OAuthStartRequest(val handle: String, val mobile: Boolean = true, val platform: String = "android")
data class OAuthStartResponse(val authorizationURL: String, val state: String)
data class OAuthExchangeResponse(val sessionToken: String, val did: String)

/** A DID, or a handle typed in full. */
data class AddLivePersonRequest(val actor: String)
data class LiveLevelRequest(val level: String)

interface CourierApi {
    // OAuth
    @POST("auth/oauth/start")
    suspend fun oauthStart(@Body body: OAuthStartRequest): OAuthStartResponse

    @POST("auth/oauth/exchange")
    suspend fun oauthExchange(@Body body: Map<String, String>): OAuthExchangeResponse

    // Auth
    @POST("auth/challenge")
    suspend fun requestChallenge(@Body body: Map<String, String>): ChallengeResponse

    @POST("auth/verify")
    suspend fun verifyChallenge(@Body body: Map<String, String>): VerifyResponse

    // Registration
    @POST("register")
    suspend fun register(
        @Header("Authorization") bearer: String,
        @Body request: RegisterRequest
    ): RegisterResponse

    /** Each kind of Bluesky notification's setting: "all", "follows" or "off". */
    @GET("preferences/bluesky")
    suspend fun getBlueskyPrefs(@Header("Authorization") bearer: String): Map<String, String>

    /** Saves the kinds sent; the server keeps the others. */
    @PUT("preferences/bluesky")
    suspend fun setBlueskyPrefs(
        @Header("Authorization") bearer: String,
        @Body prefs: Map<String, String>
    ): StatusResponse

    /** Whose streams on Stream.place notify you. */
    @GET("preferences/live")
    suspend fun getLiveSettings(@Header("Authorization") bearer: String): social.courier.app.model.LiveSettings

    @PUT("preferences/live")
    suspend fun setLiveLevel(@Header("Authorization") bearer: String, @Body body: LiveLevelRequest): StatusResponse

    /** 404: no such account; 409: the list is full. */
    @POST("preferences/live/people")
    suspend fun addLivePerson(
        @Header("Authorization") bearer: String,
        @Body body: AddLivePersonRequest
    ): social.courier.app.model.LivePerson

    @DELETE("preferences/live/people")
    suspend fun removeLivePerson(@Header("Authorization") bearer: String, @Query("did") did: String): StatusResponse

    @PUT("preferences")
    suspend fun updatePreferences(
        @Header("Authorization") bearer: String,
        @Body preferences: Preferences
    ): StatusResponse

    @PUT("device-token")
    suspend fun updateDeviceToken(
        @Header("Authorization") bearer: String,
        @Body body: DeviceTokenRequest
    ): StatusResponse

    @GET("push/config")
    suspend fun pushConfig(): PushConfigResponse

    @DELETE("unregister")
    suspend fun unregister(@Header("Authorization") bearer: String): StatusResponse

    /** Sends a concern from "Report a concern". 429: too many in the last hour. */
    @POST("report")
    suspend fun sendReport(@Header("Authorization") bearer: String, @Body body: Map<String, String>): StatusResponse

    /** Deletes everything Courier keeps for the account, on every device, and ends all its sign-ins. */
    @DELETE("account")
    suspend fun deleteAccount(@Header("Authorization") bearer: String): StatusResponse

    /** Stops pushes to a device token without a session (sign-out fallback). */
    @POST("device-token/release")
    suspend fun releaseDeviceToken(@Body body: ReleaseTokenRequest): StatusResponse

    // Notifications
    @GET("notifications/{did}")
    suspend fun getNotifications(
        @Header("Authorization") bearer: String,
        @Path("did") did: String
    ): List<CourierNotification>

    @DELETE("notifications")
    suspend fun clearNotifications(@Header("Authorization") bearer: String): StatusResponse

    /** Recent stretches Courier wasn't listening, and what catch-up found. */
    @GET("catchup")
    suspend fun getCatchup(@Header("Authorization") bearer: String): CatchupResponse

    /** Starts catch-up for this account; returns the same as getCatchup right away. */
    @POST("catchup")
    suspend fun runCatchup(@Header("Authorization") bearer: String): CatchupResponse

    /** "See more": the full text and media of a notification's records. */
    @POST("notifications/details")
    suspend fun notificationDetails(
        @Header("Authorization") bearer: String,
        @Body body: HydrateRequest
    ): social.courier.app.model.NotificationDetails

    /** The same, by the signed link a push carried: no session needed. */
    @POST("notifications/details/link")
    suspend fun notificationDetailsByLink(@Body body: DetailsLinkRequest): social.courier.app.model.NotificationDetails

    /** "Load all details" in one request; rows the server no longer has are left out. */
    @POST("notifications/hydrate")
    suspend fun hydrateNotifications(
        @Header("Authorization") bearer: String,
        @Body body: HydrateBatchRequest
    ): HydrateBatch

    /** Fills in details a service failed to give; returns the notification. */
    @POST("notifications/hydrate")
    suspend fun hydrateNotification(
        @Header("Authorization") bearer: String,
        @Body body: HydrateRequest
    ): CourierNotification

    // Service status
    @GET("status")
    suspend fun getStatus(): ServiceStatus

    /** The server explains a failure in the body, so the raw response is returned. */
    @POST("notifications/test")
    suspend fun sendTestPush(@Header("Authorization") bearer: String): retrofit2.Response<TestPushResult>

    // App catalog
    @GET("catalog/user")
    suspend fun getUserApps(@Query("actor") actor: String): UserAppsResponse

    @GET("catalog/user/prefs")
    suspend fun getAppPrefs(@Header("Authorization") bearer: String): Map<String, Boolean>

    @GET("catalog/user/other-apps")
    suspend fun getOtherApps(@Header("Authorization") bearer: String): OtherAppsResponse

    @PUT("catalog/user/prefs")
    suspend fun setAppPrefs(
        @Header("Authorization") bearer: String,
        @Body prefs: Map<String, Boolean>
    ): StatusResponse

    /** Adds an app to "Apps You're On" and switches it on. */
    @POST("catalog/user/pin")
    suspend fun pinApp(
        @Header("Authorization") bearer: String,
        @Body body: Map<String, String>
    ): StatusResponse

    // App registry
    @POST("apps/suggest")
    suspend fun suggestApp(@Body request: SuggestAppRequest): StatusResponse

    // Apps that push to Courier
    @GET("connect")
    suspend fun listConnections(@Header("Authorization") bearer: String): List<ConnectableApp>

    @POST("connect/{app}/start")
    suspend fun startConnect(
        @Header("Authorization") bearer: String,
        @Path("app") app: String,
        @Body body: ConnectStartRequest = ConnectStartRequest(),
    ): ConnectStartResponse

    @DELETE("connect/{app}")
    suspend fun disconnect(
        @Header("Authorization") bearer: String,
        @Path("app") app: String,
    ): StatusResponse

    // Blog subscriptions
    @GET("subscriptions/blogs")
    suspend fun getBlogSubs(@Header("Authorization") bearer: String): List<BlogSub>

    @PUT("subscriptions/blogs")
    suspend fun setBlogPref(
        @Header("Authorization") bearer: String,
        @Body body: BlogPrefRequest
    ): StatusResponse

    @POST("subscriptions/blogs/refresh")
    suspend fun refreshBlogSubs(@Header("Authorization") bearer: String): List<BlogSub>

    // Devices
    /** Whether this device lets Courier show notifications, token or not. */
    @PUT("devices/current")
    suspend fun setNotifications(@Header("Authorization") bearer: String, @Body body: NotificationsReport): retrofit2.Response<Unit>

    /** Someone used one of this device's notifications. */
    @POST("devices/current/active")
    suspend fun markActive(@Header("Authorization") bearer: String): retrofit2.Response<Unit>

    /** Approves the stale sweep's report [SweepApproveRequest.sig] (admins only; 409: it changed since). */
    @POST("admin/sweep/apply")
    suspend fun approveSweep(
        @Header("Authorization") bearer: String,
        @Body body: SweepApproveRequest,
    ): retrofit2.Response<SweepApproveResponse>

    /** Where this account's pushes go. */
    @GET("devices")
    suspend fun listDevices(@Header("Authorization") bearer: String): DeviceList

    /** Stops pushes to another of the account's devices and signs it out. */
    @DELETE("devices/{id}")
    suspend fun removeDevice(@Header("Authorization") bearer: String, @Path("id") id: String): StatusResponse

    /** A test push to another of the account's devices; the body explains a failure. */
    @POST("devices/{id}/test")
    suspend fun sendTestPushTo(@Header("Authorization") bearer: String, @Path("id") id: String): retrofit2.Response<TestPushResult>

    // Threads
    /** Follows the thread uri is in, from uri: replies under it notify. 409 when at the limit. */
    @POST("threads/follow")
    suspend fun followThread(
        @Header("Authorization") bearer: String,
        @Body body: ThreadUriRequest,
    ): social.courier.app.model.ThreadFollow

    /** Stops following the thread uri is in; returns its root. */
    @POST("threads/silence")
    suspend fun silenceThread(
        @Header("Authorization") bearer: String,
        @Body body: ThreadUriRequest,
    ): SilenceResponse

    @GET("threads")
    suspend fun listThreads(@Header("Authorization") bearer: String): social.courier.app.model.ThreadList
}

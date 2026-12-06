package social.courier.app.service

import android.content.Context
import android.content.SharedPreferences
import android.os.SystemClock
import android.util.Log
import com.google.firebase.messaging.FirebaseMessaging
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.SupervisorJob
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.launch
import kotlinx.coroutines.sync.Mutex
import kotlinx.coroutines.sync.withLock
import retrofit2.HttpException
import kotlinx.coroutines.tasks.await
import org.unifiedpush.android.connector.UnifiedPush
import social.courier.app.api.ApiClient
import social.courier.app.api.ReleaseTokenRequest
import social.courier.app.api.DeviceTokenRequest
import social.courier.app.api.PushKeys

/**
 * How this device receives push notifications: Firebase Cloud Messaging (the
 * default) or UnifiedPush, for phones without Google Play services.
 *
 * The choice lives in its own preferences file, so it survives sign-out.
 */
object PushTransport {
    private const val TAG = "PushTransport"
    private const val PREFS = "courier_push"
    private const val KEY_MODE = "mode"
    private const val KEY_UP_ENDPOINT = "up_endpoint"
    private const val KEY_UP_P256DH = "up_p256dh"
    private const val KEY_UP_AUTH = "up_auth"
    private const val KEY_UP_ERROR = "up_error"
    /** Set when the server may still hold an endpoint the user turned off. */
    private const val KEY_SERVER_CLEAR_PENDING = "server_clear_pending"
    private const val KEY_PENDING_RELEASE = "pending_release"

    const val PLATFORM_FCM = "android"
    const val PLATFORM_UNIFIED_PUSH = "unifiedpush"

    enum class Mode { FCM, UNIFIED_PUSH }

    /** What the settings screen shows. */
    data class Status(
        val mode: Mode,
        val endpointReady: Boolean,
        val distributorPackage: String?,
        val error: String?,
        /** Display name of the distributor, looked up off the main thread. */
        val distributorLabel: String? = null,
    )

    /** For callbacks (FCM, UnifiedPush) that have no lifecycle scope of their own. */
    val scope = CoroutineScope(SupervisorJob() + Dispatchers.IO)

    private val _status = MutableStateFlow(Status(Mode.FCM, false, null, null))
    val status: StateFlow<Status> = _status.asStateFlow()

    private fun prefs(context: Context): SharedPreferences =
        context.applicationContext.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

    fun mode(context: Context): Mode =
        if (prefs(context).getString(KEY_MODE, null) == Mode.UNIFIED_PUSH.name) Mode.UNIFIED_PUSH else Mode.FCM

    /**
     * Recompute [status]. Runs on a background thread: reading the distributor
     * queries its database and the package manager.
     */
    fun refreshStatus(context: Context) {
        val ctx = context.applicationContext
        scope.launch {
            val p = prefs(ctx)
            val pkg = runCatching { UnifiedPush.getAckDistributor(ctx) }.getOrNull()
            _status.value = Status(
                mode = mode(ctx),
                endpointReady = p.getString(KEY_UP_ENDPOINT, null) != null,
                distributorPackage = pkg,
                error = p.getString(KEY_UP_ERROR, null),
                distributorLabel = pkg?.let { distributorLabel(ctx, it) },
            )
        }
    }

    // ── UnifiedPush callbacks (see UnifiedPushService) ───────────────────────

    fun saveEndpoint(context: Context, url: String, p256dh: String, auth: String) {
        if (mode(context) != Mode.UNIFIED_PUSH) {
            // Arrived after the user turned UnifiedPush off; its keys are gone.
            Log.i(TAG, "Ignoring UnifiedPush endpoint: UnifiedPush is off")
            return
        }
        prefs(context).edit()
            .putString(KEY_UP_ENDPOINT, url)
            .putString(KEY_UP_P256DH, p256dh)
            .putString(KEY_UP_AUTH, auth)
            .remove(KEY_UP_ERROR)
            .apply()
        refreshStatus(context)
    }

    fun clearEndpoint(context: Context, error: String? = null) {
        prefs(context).edit()
            .remove(KEY_UP_ENDPOINT)
            .remove(KEY_UP_P256DH)
            .remove(KEY_UP_AUTH)
            .apply {
                if (error != null) putString(KEY_UP_ERROR, error) else remove(KEY_UP_ERROR)
            }
            .apply()
        refreshStatus(context)
    }

    fun setError(context: Context, error: String) {
        prefs(context).edit().putString(KEY_UP_ERROR, error).apply()
        refreshStatus(context)
    }

    // ── Sign-out ─────────────────────────────────────────────────────────────

    /**
     * Ask the server to stop pushing to this device without a session: the
     * fallback when DELETE /unregister failed at sign-out. If this fails too
     * (offline), the token is kept and retried by [retryPendingRelease].
     */
    suspend fun releaseAfterSignOut(context: Context) {
        val token = currentTarget(context)?.deviceToken?.takeIf { it.isNotEmpty() } ?: return
        release(context, token)
    }

    /** Retry a release that failed at sign-out, unless the user signed in again. */
    suspend fun retryPendingRelease(context: Context, signedIn: Boolean) {
        val p = prefs(context)
        val token = p.getString(KEY_PENDING_RELEASE, null) ?: return
        if (signedIn) {
            p.edit().remove(KEY_PENDING_RELEASE).apply()
            return
        }
        release(context, token)
    }

    /** Signing in again makes this device's token live again. */
    fun cancelPendingRelease(context: Context) {
        prefs(context).edit().remove(KEY_PENDING_RELEASE).apply()
    }

    private suspend fun release(context: Context, token: String) {
        runCatching { ApiClient.api.releaseDeviceToken(ReleaseTokenRequest(token)) }
            .onSuccess { prefs(context).edit().remove(KEY_PENDING_RELEASE).apply() }
            .onFailure {
                Log.w(TAG, "Releasing push token failed; will retry", it)
                prefs(context).edit().putString(KEY_PENDING_RELEASE, token).apply()
            }
    }

    // ── Switching transports ─────────────────────────────────────────────────

    /** Server support for UnifiedPush; null when the server could not be reached. */
    suspend fun fetchVapidKey(): Result<String?> = runCatching {
        val config = ApiClient.api.pushConfig()
        config.vapidPublicKey?.takeIf { config.unifiedPush && it.isNotEmpty() }
    }

    /**
     * Switch to UnifiedPush through the distributor already saved with
     * UnifiedPush.saveDistributor or tryUseCurrentOrDefaultDistributor. The
     * endpoint arrives later in UnifiedPushService.onNewEndpoint, which sends it
     * to the server.
     */
    fun enableUnifiedPush(context: Context, vapidKey: String): Result<Unit> {
        // register throws on a malformed VAPID key; only switch mode once it succeeds.
        val result = runCatching {
            UnifiedPush.register(context, messageForDistributor = "Courier notifications", vapid = vapidKey)
        }.onSuccess {
            prefs(context).edit().putString(KEY_MODE, Mode.UNIFIED_PUSH.name).remove(KEY_UP_ERROR).apply()
        }.onFailure { Log.w(TAG, "UnifiedPush register failed", it) }
        refreshStatus(context)
        return result
    }

    /** Switch back to FCM and stop the server pushing to the old endpoint. */
    suspend fun disableUnifiedPush(context: Context) {
        runCatching { UnifiedPush.unregister(context) }
        prefs(context).edit()
            .putString(KEY_MODE, Mode.FCM.name)
            .putBoolean(KEY_SERVER_CLEAR_PENDING, true)
            .apply()
        clearEndpoint(context)
        // Send even an empty token: leaving the endpoint on the server would keep
        // delivering through the distributor the user just turned off. Run it on
        // the process scope so leaving the settings screen doesn't cancel it; if
        // it fails anyway, the pending flag makes the next sync retry it.
        val ctx = context.applicationContext
        scope.launch { syncWithServer(ctx, allowEmpty = true) }.join()
    }

    /**
     * On app start: renew the UnifiedPush registration (the distributor may have
     * been removed, or the server key changed), then make sure the server has
     * this device's current target.
     */
    suspend fun onAppStart(context: Context) {
        // onStart fires on every foreground and rotation; once a minute is plenty.
        val now = SystemClock.elapsedRealtime()
        if (now - lastAppStart < APP_START_INTERVAL_MS) return
        lastAppStart = now
        if (mode(context) == Mode.UNIFIED_PUSH) {
            fetchVapidKey().getOrNull()?.let { key ->
                runCatching {
                    UnifiedPush.register(context, messageForDistributor = "Courier notifications", vapid = key)
                }.onFailure { Log.w(TAG, "UnifiedPush re-register failed", it) }
            }
        }
        refreshStatus(context)
        syncWithServer(context)
    }

    // ── Talking to the server ────────────────────────────────────────────────

    private const val APP_START_INTERVAL_MS = 60_000L
    @Volatile private var lastAppStart = -APP_START_INTERVAL_MS

    /**
     * Syncs come from the app, the settings screen and push callbacks at once.
     * One at a time, each reading the target inside the lock, so a stale
     * target can't reach the server after a newer one.
     */
    private val syncLock = Mutex()

    /**
     * The push target to send to the server, or null if it can't be determined
     * right now (FCM token fetch failed). The token is "" when the device has no
     * transport set up yet, e.g. UnifiedPush selected but no endpoint received.
     */
    suspend fun currentTarget(context: Context, fcmToken: String? = null): DeviceTokenRequest? {
        val p = prefs(context)
        return when (mode(context)) {
            Mode.UNIFIED_PUSH -> {
                val endpoint = p.getString(KEY_UP_ENDPOINT, null)
                val p256dh = p.getString(KEY_UP_P256DH, null)
                val auth = p.getString(KEY_UP_AUTH, null)
                if (endpoint != null && p256dh != null && auth != null) {
                    DeviceTokenRequest(endpoint, PLATFORM_UNIFIED_PUSH, PushKeys(p256dh, auth))
                } else {
                    DeviceTokenRequest("", PLATFORM_UNIFIED_PUSH)
                }
            }
            Mode.FCM -> {
                val token = fcmToken ?: runCatching { FirebaseMessaging.getInstance().token.await() }
                    .onFailure { Log.i(TAG, "No FCM token (Google Play services missing?)", it) }
                    .getOrNull()
                token?.let { DeviceTokenRequest(it, PLATFORM_FCM) }
            }
        }
    }

    /**
     * Send this device's push target to the server if signed in. Without
     * [allowEmpty], an empty or missing target leaves the server's copy alone:
     * a transient FCM failure, or UnifiedPush turned on but no endpoint yet,
     * must not wipe a token that still works. A turn-off that never reached
     * the server is retried here.
     */
    suspend fun syncWithServer(context: Context, fcmToken: String? = null, allowEmpty: Boolean = false) = syncLock.withLock {
        val session = context.applicationContext
            .getSharedPreferences("courier_auth", Context.MODE_PRIVATE)
            .getString("session_token", null) ?: return@withLock
        val p = prefs(context)
        val sendEmpty = allowEmpty || p.getBoolean(KEY_SERVER_CLEAR_PENDING, false)
        val target = currentTarget(context, fcmToken)
            ?: if (sendEmpty) DeviceTokenRequest("", PLATFORM_FCM) else return@withLock
        if (target.deviceToken.isEmpty() && !sendEmpty) return@withLock
        runCatching { ApiClient.api.updateDeviceToken("Bearer $session", target) }
            // Any successful PUT replaces the server's whole target, old endpoint included.
            .onSuccess { p.edit().remove(KEY_SERVER_CLEAR_PENDING).apply() }
            .onFailure { e ->
                Log.w(TAG, "Failed to update push target", e)
                if (e is HttpException && e.code() == 400 && target.platform == PLATFORM_UNIFIED_PUSH) {
                    // The server refused the endpoint (for example plain http or
                    // a private address), so don't claim we're delivering.
                    setError(context, "The Courier server refused your distributor's address. It must be reachable over https from the internet.")
                }
            }
        Unit
    }

    /** Display name of a distributor app, falling back to its package name. */
    @Suppress("DEPRECATION") // the flags overload needs API 33
    fun distributorLabel(context: Context, pkg: String): String = runCatching {
        val pm = context.packageManager
        pm.getApplicationLabel(pm.getApplicationInfo(pkg, 0)).toString()
    }.getOrDefault(pkg)
}

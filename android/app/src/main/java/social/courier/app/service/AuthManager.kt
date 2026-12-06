package social.courier.app.service

import android.content.Context
import android.content.SharedPreferences
import android.net.Uri
import retrofit2.HttpException
import social.courier.app.api.ApiClient
import social.courier.app.api.DeviceTokenRequest
import social.courier.app.api.OAuthStartRequest
import social.courier.app.api.RegisterRequest

class AuthManager(context: Context) {
    private val appContext = context.applicationContext
    private val prefs: SharedPreferences =
        context.getSharedPreferences("courier_auth", Context.MODE_PRIVATE)

    val did: String?
        get() = prefs.getString("did", null)

    val handle: String?
        get() = prefs.getString("handle", null)

    val sessionToken: String?
        get() = prefs.getString("session_token", null)

    val isAuthenticated: Boolean
        get() = did != null

    suspend fun beginLogin(handle: String): String {
        val h = handle.removePrefix("@")
        val response = ApiClient.api.oauthStart(OAuthStartRequest(handle = h))
        prefs.edit().putString("handle", h).apply()
        return response.authorizationURL
    }

    /**
     * [pushTarget] is this device's push target; null or an empty token still
     * registers the account (so the inbox works) without push delivery.
     */
    suspend fun completeLogin(redirectUri: String, pushTarget: DeviceTokenRequest?) {
        val uri = Uri.parse(redirectUri)
        val oauthError = uri.getQueryParameter("error")
        if (oauthError != null) {
            error(uri.getQueryParameter("error_description")?.replace('+', ' ') ?: oauthError)
        }
        // Server completes the token exchange and redirects with session+did directly
        val sessionToken = uri.getQueryParameter("session") ?: error("No session in redirect")
        val did = uri.getQueryParameter("did") ?: error("No did in redirect")

        val request = RegisterRequest(
            did = did,
            deviceToken = pushTarget?.deviceToken.orEmpty(),
            platform = pushTarget?.platform ?: PushTransport.PLATFORM_FCM,
            pushKeys = pushTarget?.pushKeys,
        )
        try {
            ApiClient.api.register("Bearer $sessionToken", request)
        } catch (e: HttpException) {
            // The server refused this push target (for example UnifiedPush is
            // off there, or the endpoint is on a private network). Register
            // without push so sign-in still works; the target is retried on
            // app open.
            if (e.code() != 400 || request.deviceToken.isEmpty()) throw e
            ApiClient.api.register(
                "Bearer $sessionToken",
                request.copy(deviceToken = "", platform = PushTransport.PLATFORM_FCM, pushKeys = null),
            )
        }

        PushTransport.cancelPendingRelease(appContext)

        // Save the session only once the server has registered the account, so
        // a failed sign-in doesn't leave a half-signed-in app.
        prefs.edit()
            .putString("did", did)
            .putString("session_token", sessionToken)
            .commit()
    }

    suspend fun signOut() {
        // Unregister deletes this account's data and stops its pushes. If it
        // fails (expired session, no network), release the push token so a
        // signed-out phone doesn't keep getting notifications.
        val unregistered = sessionToken?.let {
            runCatching { ApiClient.api.unregister("Bearer $it") }.isSuccess
        } ?: false
        prefs.edit().clear().apply()
        if (!unregistered) PushTransport.releaseAfterSignOut(appContext)
    }
}

package social.courier.app.service

import android.content.Context
import android.content.SharedPreferences
import android.net.Uri
import org.json.JSONArray
import org.json.JSONObject
import retrofit2.HttpException
import social.courier.app.api.ApiClient
import social.courier.app.api.DeviceTokenRequest
import social.courier.app.api.OAuthStartRequest
import social.courier.app.api.RegisterRequest

/**
 * The accounts signed in on this phone. Like the Bluesky app, each account
 * keeps its own Courier session; one is active (inbox, preferences, live
 * stream) and every account gets push notifications.
 *
 * The active account also lives in the original single-account keys ("did",
 * "handle", "session_token"), so "did" != null still means "signed in" for
 * the push receivers, and a phone signed in before multi-account is migrated
 * on first read.
 */
class AuthManager(context: Context) {
    private val appContext = context.applicationContext
    private val prefs: SharedPreferences = prefs(appContext)

    data class Account(val did: String, val handle: String?, val sessionToken: String)

    val did: String?
        get() = prefs.getString(KEY_DID, null)

    val handle: String?
        get() = prefs.getString(KEY_HANDLE, null)

    val sessionToken: String?
        get() = prefs.getString(KEY_SESSION, null)

    val isAuthenticated: Boolean
        get() = did != null

    /** Every signed-in account, the active one included. */
    val accounts: List<Account>
        get() = accounts(appContext)

    suspend fun beginLogin(handle: String): String {
        val h = handle.removePrefix("@")
        val response = ApiClient.api.oauthStart(OAuthStartRequest(handle = h))
        // Not the active handle yet: this may be a second account.
        prefs.edit().putString(KEY_PENDING_HANDLE, h).apply()
        return response.authorizationURL
    }

    /**
     * Completes a sign-in (the first account or an added one) and makes the
     * account active. [pushTarget] is this device's push target; null or an
     * empty token still registers the account (so the inbox works) without
     * push delivery.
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

        // The handle signed in with, so the server can say which account a
        // push is for (it ignores a DID and drops a leading "@").
        val request = RegisterRequest(
            handle = prefs.getString(KEY_PENDING_HANDLE, null),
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

        PushTransport.cancelPendingRelease(appContext, did)

        // Save the session only once the server has registered the account, so
        // a failed sign-in doesn't leave a half-signed-in app.
        val handle = prefs.getString(KEY_PENDING_HANDLE, null)
        val updated = accounts.filter { it.did != did } + Account(did, handle, sessionToken)
        saveAccounts(updated, active = updated.last())
        prefs.edit().remove(KEY_PENDING_HANDLE).commit()
    }

    /** Makes another signed-in account the active one. */
    fun switchTo(did: String): Boolean {
        val all = accounts
        val target = all.firstOrNull { it.did == did } ?: return false
        saveAccounts(all, active = target)
        return true
    }

    /**
     * Signs out the active account only. Another account becomes active if
     * there is one; returns whether any account is still signed in.
     */
    suspend fun signOut(): Boolean {
        val all = accounts
        val current = all.firstOrNull { it.did == did }
        // Unregister deletes this account's data and stops its pushes. If it
        // fails (expired session, no network), release the push token for this
        // account so a signed-out phone doesn't keep getting its notifications.
        val unregistered = current?.let {
            runCatching { ApiClient.api.unregister("Bearer ${it.sessionToken}") }.isSuccess
        } ?: false
        val remaining = all.filter { it.did != current?.did }
        saveAccounts(remaining, active = remaining.firstOrNull())
        if (current != null && !unregistered) PushTransport.releaseAfterSignOut(appContext, current.did)
        return remaining.isNotEmpty()
    }

    /**
     * Deletes everything Courier keeps for the active account, on every
     * device, then drops it from this phone. Throws, keeping the account
     * signed in, when the server couldn't delete it. Returns whether another
     * account is still signed in.
     */
    suspend fun deleteAccountData(): Boolean {
        val all = accounts
        val current = all.firstOrNull { it.did == did } ?: return all.isNotEmpty()
        ApiClient.api.deleteAccount("Bearer ${current.sessionToken}")
        val remaining = all.filter { it.did != current.did }
        saveAccounts(remaining, active = remaining.firstOrNull())
        return remaining.isNotEmpty()
    }

    private fun saveAccounts(list: List<Account>, active: Account?) {
        // Another account's followed threads mustn't show for this one.
        ThreadFollows.clear()
        val json = JSONArray()
        list.forEach {
            json.put(JSONObject().put("did", it.did).put("handle", it.handle ?: "").put("session", it.sessionToken))
        }
        val edit = prefs.edit().putString(KEY_ACCOUNTS, json.toString())
        if (active != null) {
            edit.putString(KEY_DID, active.did)
                .putString(KEY_SESSION, active.sessionToken)
                .apply { if (active.handle != null) putString(KEY_HANDLE, active.handle) else remove(KEY_HANDLE) }
        } else {
            edit.remove(KEY_DID).remove(KEY_SESSION).remove(KEY_HANDLE)
        }
        edit.commit()
    }

    companion object {
        private const val PREFS = "courier_auth"
        private const val KEY_DID = "did"
        private const val KEY_HANDLE = "handle"
        private const val KEY_SESSION = "session_token"
        private const val KEY_ACCOUNTS = "accounts"
        private const val KEY_PENDING_HANDLE = "pending_handle"

        private fun prefs(context: Context): SharedPreferences =
            context.applicationContext.getSharedPreferences(PREFS, Context.MODE_PRIVATE)

        /**
         * Every signed-in account. Usable without an AuthManager (push
         * callbacks, PushTransport). A phone signed in before multi-account
         * has only the single-account keys: that account is the list.
         */
        fun accounts(context: Context): List<Account> {
            val p = prefs(context)
            val raw = p.getString(KEY_ACCOUNTS, null)
            if (raw == null) {
                val did = p.getString(KEY_DID, null) ?: return emptyList()
                val session = p.getString(KEY_SESSION, null) ?: return emptyList()
                return listOf(Account(did, p.getString(KEY_HANDLE, null), session))
            }
            return runCatching {
                val json = JSONArray(raw)
                (0 until json.length()).map { i ->
                    val o = json.getJSONObject(i)
                    Account(o.getString("did"), o.optString("handle").ifEmpty { null }, o.getString("session"))
                }
            }.getOrDefault(emptyList())
        }
    }
}

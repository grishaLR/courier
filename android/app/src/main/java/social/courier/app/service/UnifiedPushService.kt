package social.courier.app.service

import android.util.Log
import kotlinx.coroutines.launch
import org.json.JSONObject
import org.unifiedpush.android.connector.FailedReason
import org.unifiedpush.android.connector.PushService
import org.unifiedpush.android.connector.data.PushEndpoint
import org.unifiedpush.android.connector.data.PushMessage

/**
 * Receives UnifiedPush events from the user's distributor (ntfy, Sunup, …).
 * Messages arrive Web Push encrypted (RFC 8291); the connector decrypts them.
 */
class UnifiedPushService : PushService() {

    override fun onNewEndpoint(endpoint: PushEndpoint, instance: String) {
        val keys = endpoint.pubKeySet
        if (keys == null) {
            // Without keys the server can't encrypt messages for us.
            PushTransport.setError(this, "Your distributor didn't provide encryption keys. Try updating it.")
            return
        }
        PushTransport.saveEndpoint(this, endpoint.url, keys.pubKey, keys.auth)
        if (PushTransport.mode(this) == PushTransport.Mode.UNIFIED_PUSH) {
            val ctx = applicationContext
            PushTransport.scope.launch { PushTransport.syncWithServer(ctx) }
        }
    }

    override fun onMessage(message: PushMessage, instance: String) {
        // Signed out: the server may not have heard yet (offline at sign-out).
        val signedIn = getSharedPreferences("courier_auth", MODE_PRIVATE).getString("did", null) != null
        if (!signedIn) {
            Log.i(TAG, "Dropping push: signed out")
            return
        }
        if (!message.decrypted) {
            Log.w(TAG, "Dropping push message that could not be decrypted")
            return
        }
        val json = runCatching { JSONObject(message.content.decodeToString()) }.getOrElse {
            Log.w(TAG, "Dropping malformed push message", it)
            return
        }
        val ctx = applicationContext
        // A check push from the server: show nothing.
        if (json.optString("check") == "1") {
            NotificationReportWorker.enqueue(ctx)
            return
        }
        // Off the main thread: the avatar is downloaded before posting.
        PushTransport.scope.launch {
            NotificationPoster.show(
                context = ctx,
                title = json.optString("title").ifEmpty { "Courier" },
                body = json.optString("body"),
                type = json.optString("type").ifEmpty { "generic" },
                uri = json.optString("uri"),
                deepLink = json.optString("deepLink"),
                fromAvatar = json.optString("fromAvatar"),
                appFavicon = json.optString("appFavicon"),
                appName = json.optString("appName"),
                quiet = json.optString("quiet") == "1",
                forHandle = json.optString("forHandle"),
                forDid = json.optString("forDid"),
                group = json.optString("group"),
                fromName = json.optString("fromName"),
                fromHandle = json.optString("fromHandle"),
                details = json.optString("details"),
                threadRoot = json.optString("threadRoot"),
                sweepSig = json.optString("sweepSig"),
                image = json.optString("image"),
            )
        }
    }

    override fun onRegistrationFailed(reason: FailedReason, instance: String) {
        Log.w(TAG, "UnifiedPush registration failed: $reason")
        PushTransport.setError(
            this,
            when (reason) {
                FailedReason.NETWORK -> "Your distributor couldn't reach its push server. It will retry when you next open Courier."
                FailedReason.ACTION_REQUIRED -> "Your distributor needs attention. Open it to finish setup."
                FailedReason.VAPID_REQUIRED -> "Your distributor's server requires a VAPID key the Courier server didn't provide."
                FailedReason.INTERNAL_ERROR -> "Your distributor couldn't register Courier."
            },
        )
    }

    override fun onUnregistered(instance: String) {
        // The distributor dropped us (uninstalled, or the user removed Courier in it).
        PushTransport.clearEndpoint(this, error = "Your distributor unregistered Courier. Turn UnifiedPush off and on to pick one again.")
        if (PushTransport.mode(this) == PushTransport.Mode.UNIFIED_PUSH) {
            val ctx = applicationContext
            PushTransport.scope.launch { PushTransport.syncWithServer(ctx, allowEmpty = true) }
        }
    }

    private companion object {
        const val TAG = "UnifiedPushService"
    }
}

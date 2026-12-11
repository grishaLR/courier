package social.courier.app.service

import android.app.ActivityManager
import android.content.Context
import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage
import kotlinx.coroutines.launch

class FCMService : FirebaseMessagingService() {

    override fun onMessageReceived(message: RemoteMessage) {
        // A check push from the server: show nothing.
        if (message.data["check"] == "1") {
            NotificationReportWorker.enqueue(applicationContext)
            return
        }
        val title = message.data["title"] ?: message.notification?.title ?: "Courier"
        val body = message.data["body"] ?: message.notification?.body ?: ""
        val type = message.data["type"] ?: "generic"
        val uri = message.data["uri"] ?: ""
        val deepLink = message.data["deepLink"] ?: ""

        // An older server sent a notification block, which the system shows
        // by itself while the app is in the background.
        if (message.notification != null && !isAppInForeground()) return
        // Signed out: the server may not have heard yet (offline at sign-out).
        val signedIn = getSharedPreferences("courier_auth", MODE_PRIVATE).getString("did", null) != null
        if (!signedIn) return

        // Runs on a background thread, so the avatar can download here.
        NotificationPoster.show(
            this, title, body, type, uri, deepLink,
            fromAvatar = message.data["fromAvatar"] ?: "",
            appFavicon = message.data["appFavicon"] ?: "",
            appName = message.data["appName"] ?: "",
            quiet = message.data["quiet"] == "1",
            forHandle = message.data["forHandle"] ?: "",
            forDid = message.data["forDid"] ?: "",
            group = message.data["group"] ?: "",
            fromName = message.data["fromName"] ?: "",
            fromHandle = message.data["fromHandle"] ?: "",
            details = message.data["details"] ?: "",
            threadRoot = message.data["threadRoot"] ?: "",
            sweepSig = message.data["sweepSig"] ?: "",
            image = message.data["image"] ?: "",
        )
    }

    private fun isAppInForeground(): Boolean {
        val am = getSystemService(Context.ACTIVITY_SERVICE) as ActivityManager
        val tasks = am.getRunningTasks(1)
        return tasks.isNotEmpty() && tasks[0].topActivity?.packageName == packageName
    }

    override fun onNewToken(token: String) {
        // The rotated token only matters while FCM is the active transport; with
        // UnifiedPush on, pushing it would overwrite the user's endpoint.
        if (PushTransport.mode(this) != PushTransport.Mode.FCM) return
        PushTransport.scope.launch {
            PushTransport.syncWithServer(applicationContext, fcmToken = token)
        }
    }
}

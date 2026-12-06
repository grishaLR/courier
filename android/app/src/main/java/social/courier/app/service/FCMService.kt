package social.courier.app.service

import android.app.ActivityManager
import android.content.Context
import com.google.firebase.messaging.FirebaseMessagingService
import com.google.firebase.messaging.RemoteMessage
import kotlinx.coroutines.launch

class FCMService : FirebaseMessagingService() {

    override fun onMessageReceived(message: RemoteMessage) {
        val title = message.data["title"] ?: message.notification?.title ?: "Courier"
        val body = message.data["body"] ?: message.notification?.body ?: ""
        val type = message.data["type"] ?: "generic"
        val uri = message.data["uri"] ?: ""
        val deepLink = message.data["deepLink"] ?: ""

        // When the app is backgrounded/killed, the system already shows the notification
        // via the AndroidNotification field. Only show manually when in the foreground.
        if (isAppInForeground()) {
            NotificationPoster.show(this, title, body, type, uri, deepLink)
        }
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

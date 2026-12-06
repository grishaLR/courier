package social.courier.app.service

import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.net.Uri
import androidx.core.app.NotificationCompat
import social.courier.app.R

/** Posts a Courier notification. Shared by the FCM and UnifiedPush receivers. */
object NotificationPoster {

    fun show(
        context: Context,
        title: String,
        body: String,
        type: String,
        uri: String,
        deepLink: String = "",
    ) {
        val link = deepLink.takeIf { it.startsWith("https://") }
            ?: uri.takeIf { it.isNotEmpty() }?.let(::deepLinkFromURI)

        val intent = if (link != null) {
            Intent(Intent.ACTION_VIEW, Uri.parse(link))
        } else {
            context.packageManager.getLaunchIntentForPackage(context.packageName)
        }

        val pendingIntent = PendingIntent.getActivity(
            context, 0, intent,
            PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        )

        val notification = NotificationCompat.Builder(context, channelForType(type))
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(title)
            .setContentText(body)
            .setAutoCancel(true)
            .setContentIntent(pendingIntent)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            .build()

        val manager = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        manager.notify(System.currentTimeMillis().toInt(), notification)
    }

    private fun channelForType(type: String): String = when (type) {
        "like" -> "likes"
        "reply" -> "replies"
        "follow" -> "follows"
        "repost" -> "reposts"
        "mention" -> "mentions"
        "quote" -> "quotes"
        else -> "other"
    }

    private fun deepLinkFromURI(uri: String): String {
        if (uri.startsWith("https://")) return uri
        // at:// URI → bsky.app fallback
        val stripped = uri.removePrefix("at://")
        val parts = stripped.split("/", limit = 3)
        return if (parts.size == 3 && parts[1] == "app.bsky.feed.post") {
            "https://bsky.app/profile/${parts[0]}/post/${parts[2]}"
        } else {
            "https://bsky.app/profile/${parts.getOrElse(0) { "" }}"
        }
    }
}

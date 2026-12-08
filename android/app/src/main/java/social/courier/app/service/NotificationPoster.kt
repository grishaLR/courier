package social.courier.app.service

import social.courier.app.ui.inbox.MainActivity
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.Context
import android.content.Intent
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.graphics.Canvas
import android.graphics.Color
import android.graphics.Paint
import android.graphics.Path
import android.graphics.PorterDuff
import android.graphics.PorterDuffXfermode
import android.graphics.Rect
import android.graphics.RectF
import android.net.Uri
import android.util.Log
import androidx.core.app.NotificationCompat
import okhttp3.Request
import social.courier.app.R
import java.util.concurrent.TimeUnit

/** Posts a Courier notification. Shared by the FCM and UnifiedPush receivers. */
object NotificationPoster {

    fun show(
        context: Context,
        title: String,
        body: String,
        type: String,
        uri: String,
        deepLink: String = "",
        fromAvatar: String = "",
        appFavicon: String = "",
        appName: String = "",
        quiet: Boolean = false,
        forHandle: String = "",
        forDid: String = "",
        group: String = "",
    ) {
        val link = deepLink.takeIf { it.startsWith("https://") }
            ?: uri.takeIf { it.isNotEmpty() }?.let(::deepLinkFromURI)

        // Its own id, so each notification keeps its own tap action (with a
        // shared request code, every tap opened the newest notification).
        val id = System.currentTimeMillis().toInt()
        val flags = PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE
        // Courier's inbox, switched to the account this is for.
        val inbox = if (forDid.isNotEmpty()) {
            Intent(context, MainActivity::class.java)
                .putExtra(MainActivity.EXTRA_FOR_DID, forDid)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
        } else {
            context.packageManager.getLaunchIntentForPackage(context.packageName)
        }
        val pendingIntent = when {
            link == null -> PendingIntent.getActivity(context, id, inbox, flags)
            // Several accounts on the phone: switch Courier to this one
            // underneath, then open the post.
            forHandle.isNotEmpty() && inbox != null -> PendingIntent.getActivities(
                context, id, arrayOf(inbox, Intent(Intent.ACTION_VIEW, Uri.parse(link))), flags
            )
            else -> PendingIntent.getActivity(context, id, Intent(Intent.ACTION_VIEW, Uri.parse(link)), flags)
        }

        // The server's body is "<who> <did what>", then optionally a preview
        // of the post. With an avatar, the first line becomes the title and
        // the app's name moves to the header.
        val icon = senderIcon(fromAvatar, appFavicon)
        val headline = body.substringBefore('\n')
        val preview = if ('\n' in body) body.substringAfter('\n') else ""
        val rich = icon != null && headline.isNotBlank()
        val shownTitle = if (rich) headline else title
        val shownText = if (rich) preview else body

        val builder = NotificationCompat.Builder(context, channelForType(type))
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(shownTitle)
            .setAutoCancel(true)
            .setContentIntent(pendingIntent)
            .setPriority(NotificationCompat.PRIORITY_HIGH)
            // Likes and follows: no sound, vibration or pop-up.
            .setSilent(quiet)
        if (shownText.isNotEmpty()) {
            builder.setContentText(shownText)
                .setStyle(NotificationCompat.BigTextStyle().bigText(shownText))
        }
        if (rich) builder.setLargeIcon(icon)
        // The header: which app, and with several accounts on the phone,
        // which account it's for ("Bluesky · @alt.example").
        val header = listOfNotNull(
            appName.takeIf { rich && it.isNotEmpty() },
            forHandle.takeIf { it.isNotEmpty() }?.let { "@$it" },
        ).joinToString(" · ")
        if (header.isNotEmpty()) builder.setSubText(header)
        val notification = builder.build()

        val manager = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        // A group (a thread's first reply, then its summary) is posted
        // under its name as the tag, so the summary replaces the first push
        // instead of joining it; a tag can't collide with an untagged id.
        if (group.isNotEmpty()) manager.notify(group, GROUP_ID, notification)
        else manager.notify(id, notification)
    }

    /**
     * The sender's avatar as a circle, with the source app's icon in a white
     * disc at its lower left. Either image alone is used as is; null when
     * neither downloads. Blocks on the network: call off the main thread.
     */
    private fun senderIcon(avatarURL: String, faviconURL: String): Bitmap? {
        val avatar = download(avatarURL)
        val badge = download(faviconURL)
        val base = avatar ?: badge ?: return null
        val size = 256
        val out = Bitmap.createBitmap(size, size, Bitmap.Config.ARGB_8888)
        val canvas = Canvas(out)
        val paint = Paint(Paint.ANTI_ALIAS_FLAG or Paint.FILTER_BITMAP_FLAG)

        canvas.drawCircle(size / 2f, size / 2f, size / 2f, paint)
        paint.xfermode = PorterDuffXfermode(PorterDuff.Mode.SRC_IN)
        canvas.drawBitmap(base, centerCrop(base), RectF(0f, 0f, size.toFloat(), size.toFloat()), paint)
        paint.xfermode = null
        if (avatar == null || badge == null) return out

        val radius = size * 0.17f
        val offset = (size / 2f - radius) * 0.7071f
        val cx = size / 2f - offset
        val cy = size / 2f + offset
        paint.color = Color.WHITE
        canvas.drawCircle(cx, cy, radius, paint)
        val inner = radius * 0.78f
        val dst = RectF(cx - inner, cy - inner, cx + inner, cy + inner)
        canvas.save()
        canvas.clipPath(Path().apply { addRoundRect(dst, inner * 0.44f, inner * 0.44f, Path.Direction.CW) })
        canvas.drawBitmap(badge, centerCrop(badge), dst, paint)
        canvas.restore()
        return out
    }

    private fun centerCrop(b: Bitmap): Rect {
        val side = minOf(b.width, b.height)
        val left = (b.width - side) / 2
        val top = (b.height - side) / 2
        return Rect(left, top, left + side, top + side)
    }

    private val imageClient by lazy {
        CourierHttpClient.client.newBuilder()
            .callTimeout(8, TimeUnit.SECONDS)
            .build()
    }

    private fun download(url: String): Bitmap? {
        if (!url.startsWith("https://")) return null
        return runCatching {
            imageClient.newCall(Request.Builder().url(url).build()).execute().use { resp ->
                if (!resp.isSuccessful) return null
                val bytes = resp.body?.bytes() ?: return null
                if (bytes.size > MAX_IMAGE_BYTES) return null
                // Decode small: notification icons are tiny.
                val opts = BitmapFactory.Options().apply { inJustDecodeBounds = true }
                BitmapFactory.decodeByteArray(bytes, 0, bytes.size, opts)
                var sample = 1
                while (maxOf(opts.outWidth, opts.outHeight) / (sample * 2) >= 256) sample *= 2
                BitmapFactory.decodeByteArray(bytes, 0, bytes.size, BitmapFactory.Options().apply { inSampleSize = sample })
            }
        }.onFailure { Log.w(TAG, "notification image failed", it) }.getOrNull()
    }

    private const val TAG = "NotificationPoster"
    /** The id under a group's tag: one notification per group. */
    private const val GROUP_ID = 1
    private const val MAX_IMAGE_BYTES = 5 * 1024 * 1024

    private fun channelForType(type: String): String = when (type) {
        "like" -> "likes"
        "reply" -> "replies"
        "follow" -> "follows"
        "repost" -> "reposts"
        "mention" -> "mentions"
        "quote" -> "quotes"
        "thread" -> "replies"
        else -> "other"
    }

    /** A Bluesky web link for an at-uri (a post, or else the profile). */
    fun deepLinkFromURI(uri: String): String {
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

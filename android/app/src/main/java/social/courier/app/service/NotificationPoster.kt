package social.courier.app.service

import android.app.NotificationManager
import android.content.Context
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
import android.util.Log
import androidx.core.app.NotificationCompat
import androidx.core.app.Person
import androidx.core.graphics.drawable.IconCompat
import kotlinx.coroutines.runBlocking
import kotlinx.coroutines.withTimeoutOrNull
import social.courier.app.api.ApiClient
import social.courier.app.api.DetailsLinkRequest
import social.courier.app.model.NotificationDetails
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
        /** Who it's from, for the conversation layout. */
        fromName: String = "",
        fromHandle: String = "",
        /** The push's signed link to its details, for the expanded view. */
        details: String = "",
        /** A followed thread's root: offers "Mute thread". */
        threadRoot: String = "",
        /** The admins' stale-sweep report: offers "Remove", which approves it. */
        sweepSig: String = "",
        /** A picture standing for it (a status's bufo), beside it even collapsed. */
        image: String = "",
    ) {
        val link = deepLink.takeIf { it.startsWith("https://") }
            ?: uri.takeIf { it.isNotEmpty() }?.let(::deepLinkFromURI)

        // Its own id, so each notification stays separate.
        val id = System.currentTimeMillis().toInt()
        // The post in the person's app, or Courier's inbox; with several
        // accounts on the phone, Courier switches to this one underneath.
        // Each intent its own (see NotificationActions.unique), so two
        // notifications can't swap targets.
        val nonce = java.util.UUID.randomUUID().toString()
        val pendingIntent = NotificationActions.tap(context, nonce, link, forDid, switchAccount = forHandle.isNotEmpty())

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
        // Its picture, shown beside the words even collapsed.
        download(image, PICTURE_SIDE)?.let { picture ->
            val style = NotificationCompat.BigPictureStyle()
                .bigPicture(picture)
                .bigLargeIcon(null as Bitmap?)
            if (android.os.Build.VERSION.SDK_INT >= 31) style.showBigPictureWhenCollapsed(true)
            if (shownText.isNotEmpty()) style.setSummaryText(shownText)
            builder.setStyle(style)
        }
        // The buttons (Android shows them expanded).
        val tag = group.takeIf { it.isNotEmpty() }
        val nid = if (tag != null) GROUP_ID else id
        when {
            sweepSig.isNotEmpty() -> builder.addAction(
                0, "Remove",
                NotificationActions.background(context, nonce, NotificationActions.ACTION_REMOVE, forDid, sweepSig, tag, nid),
            )
            else -> {
                if (type == "thread" && threadRoot.isNotEmpty()) builder.addAction(
                    0, "Mute thread",
                    NotificationActions.background(context, nonce, NotificationActions.ACTION_MUTE, forDid, threadRoot, tag, nid),
                )
                // The tap opens the post; this opens Courier.
                if (link != null && forDid.isNotEmpty()) builder.addAction(0, "See in Courier", NotificationActions.inbox(context, nonce, forDid))
            }
        }
        // The header: which app, and with several accounts on the phone,
        // which account it's for ("Bluesky · @alt.example").
        val header = listOfNotNull(
            appName.takeIf { rich && it.isNotEmpty() },
            forHandle.takeIf { it.isNotEmpty() }?.let { "@$it" },
        ).joinToString(" · ")
        if (header.isNotEmpty()) builder.setSubText(header)
        // Which posting this is: a group's tag is reused (a thread's summary
        // replaces its first reply), so the update below checks it.
        builder.addExtras(android.os.Bundle().apply { putString(EXTRA_NONCE, nonce) })

        val manager = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        // A group (a thread's first reply, then its summary) is posted
        // under its name as the tag, so the summary replaces the first push
        // instead of joining it; a tag can't collide with an untagged id.
        fun post() = if (tag != null) manager.notify(tag, nid, builder.build()) else manager.notify(nid, builder.build())
        post()

        // Expanded: the post in full, a picture, or who followed. Android
        // builds it ahead, so the details are read now; the notification is
        // already up, so a slow network can't hold it back. Then it's
        // updated in place, quietly, if it's still there.
        if (details.isEmpty()) return
        val d = fetchDetails(details) ?: return
        val person = fromName.ifBlank { fromHandle }.ifBlank { "Them" }
        val style = expandedStyle(d, type, person, forDid, shownText, icon) ?: return
        // Tapped, swiped away, or replaced by a newer one under its tag: leave it.
        val showing = manager.activeNotifications.any {
            it.id == nid && it.tag == tag && it.notification.extras.getString(EXTRA_NONCE) == nonce
        }
        if (!showing) return
        builder.setStyle(style).setOnlyAlertOnce(true)
        post()
    }

    /** The notification's details by its push's link; null without one or when it fails (the push shows as it came). */
    private fun fetchDetails(link: String): NotificationDetails? {
        if (link.isEmpty()) return null
        return runCatching {
            runBlocking {
                withTimeoutOrNull(DETAILS_BUDGET_MS) {
                    ApiClient.api.notificationDetailsByLink(DetailsLinkRequest(link))
                }
            }
        }.onFailure { Log.w(TAG, "details failed", it) }.getOrNull()?.takeIf { !it.isEmpty }
    }

    /**
     * - With a picture (not labelled adult or graphic): it, large, with the
     *   words under it;
     * - replies, mentions, quotes, thread replies: theirs in full, after
     *   yours;
     * - follows: who it is (name, handle, bio);
     * - otherwise the record's text in full.
     */
    private fun expandedStyle(d: NotificationDetails, type: String, person: String, forDid: String, text: String, icon: Bitmap?): NotificationCompat.Style? {
        d.profile?.let { p ->
            val who = listOfNotNull(p.name, p.handle?.takeIf { it.isNotBlank() && it != p.name }?.let { "@$it" }).joinToString(" ")
            val bio = p.description?.takeIf { it.isNotBlank() }
            return NotificationCompat.BigTextStyle().bigText(listOfNotNull(who, bio).joinToString("\n\n"))
        }
        val theirs = d.theirs?.text?.takeIf { it.isNotBlank() }
        // What they answered: yours, or in a followed thread usually
        // someone else's.
        val subject = d.subject?.text?.takeIf { it.isNotBlank() }
        val subjectIsYours = d.subject?.uri?.removePrefix("at://")?.substringBefore('/') == forDid && forDid.isNotEmpty()
        val picture = listOfNotNull(d.theirs, d.subject)
            .firstOrNull { it.sensitive != true && it.items.isNotEmpty() }
            ?.items?.first()?.let { it.thumb ?: it.full }
            ?.let { download(it, PICTURE_SIDE) }
        val words = listOfNotNull(theirs ?: text.takeIf { it.isNotBlank() }, subject?.let { "↳ $it" }).joinToString("\n\n")
        if (picture != null) {
            val style = NotificationCompat.BigPictureStyle()
                .bigPicture(picture)
                // The avatar stays at the side, not over the picture.
                .bigLargeIcon(null as Bitmap?)
            // A status's bufo is the notification: shown collapsed too.
            if (android.os.Build.VERSION.SDK_INT >= 31) style.showBigPictureWhenCollapsed(type == "status")
            if (words.isNotEmpty()) style.setSummaryText(words)
            return style
        }
        // A conversation only when what they answered is yours (or there's
        // nothing before theirs): otherwise it'd read as "You: <Bob's post>".
        if (theirs != null && type in CONVERSATION && (subject == null || subjectIsYours)) {
            val me = Person.Builder().setName("You").build()
            val themBuilder = Person.Builder().setName(person)
            if (icon != null) themBuilder.setIcon(IconCompat.createWithBitmap(icon))
            val now = System.currentTimeMillis()
            val style = NotificationCompat.MessagingStyle(me)
            if (subject != null) style.addMessage(subject, now - 1, me)
            style.addMessage(theirs, now, themBuilder.build())
            return style
        }
        return words.takeIf { it.isNotEmpty() }?.let { NotificationCompat.BigTextStyle().bigText(it) }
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

    private fun download(url: String, side: Int = 256): Bitmap? {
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
                while (maxOf(opts.outWidth, opts.outHeight) / (sample * 2) >= side) sample *= 2
                BitmapFactory.decodeByteArray(bytes, 0, bytes.size, BitmapFactory.Options().apply { inSampleSize = sample })
            }
        }.onFailure { Log.w(TAG, "notification image failed", it) }.getOrNull()
    }

    private const val TAG = "NotificationPoster"
    private const val EXTRA_NONCE = "social.courier.app.nonce"
    /** The id under a group's tag: one notification per group. */
    private const val GROUP_ID = 1
    private const val MAX_IMAGE_BYTES = 5 * 1024 * 1024
    /** How long the push waits for its details before posting without. */
    private const val DETAILS_BUDGET_MS = 4000L
    /** The expanded picture's longer side, decoded. */
    private const val PICTURE_SIDE = 1024
    /** Shown as a conversation: their words after yours. */
    private val CONVERSATION = setOf("reply", "comment", "mention", "quote", "thread")

    private fun channelForType(type: String): String = when (type) {
        "like" -> "likes"
        "reply" -> "replies"
        "follow" -> "follows"
        "repost" -> "reposts"
        "mention" -> "mentions"
        "quote" -> "quotes"
        "thread" -> "replies"
        "comment" -> "replies"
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

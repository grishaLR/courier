package social.courier.app.service

import android.app.Activity
import android.app.NotificationManager
import android.app.PendingIntent
import android.content.BroadcastReceiver
import android.content.Context
import android.content.Intent
import android.net.Uri
import android.os.Bundle
import androidx.core.app.NotificationCompat
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters
import androidx.work.workDataOf
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.withContext
import social.courier.app.R
import social.courier.app.api.ApiClient
import social.courier.app.api.SweepApproveRequest
import social.courier.app.api.ThreadUriRequest
import social.courier.app.ui.inbox.MainActivity

/**
 * What a notification's tap and buttons do. Every one of them counts as
 * using Courier on this device (shown in Your Devices):
 * - a tap opens the post in the person's app (or Courier's inbox), through
 *   [NotificationTapActivity], which records it on the way;
 * - "See in Courier" opens the inbox, switched to that account;
 * - "Mute thread" (followed-thread pushes) and "Remove" (the admins'
 *   stale-sweep report) run in the background: [NotificationActionReceiver]
 *   hands them to [NotificationActionWorker].
 */
object NotificationActions {
    const val ACTION_MUTE = "social.courier.app.MUTE_THREAD"
    const val ACTION_REMOVE = "social.courier.app.SWEEP_REMOVE"

    const val EXTRA_FOR_DID = "forDid"
    const val EXTRA_VALUE = "value"
    const val EXTRA_LINK = "link"
    const val EXTRA_SWITCH = "switchAccount"
    const val EXTRA_TAG = "tag"
    const val EXTRA_ID = "id"

    private const val FLAGS = PendingIntent.FLAG_UPDATE_CURRENT or PendingIntent.FLAG_IMMUTABLE

    /**
     * A data URI per notification and button: PendingIntents that differ
     * only in extras are the same one, so without it two notifications
     * could swap targets.
     */
    private fun unique(nonce: String, kind: String): Uri = Uri.parse("courier-notification://$kind/$nonce")

    /**
     * The tap: [link] in the person's app (switching Courier to the account
     * underneath when [switchAccount]), or Courier's inbox without one.
     */
    fun tap(context: Context, nonce: String, link: String?, forDid: String, switchAccount: Boolean, kind: String = "tap"): PendingIntent {
        val intent = Intent(context, NotificationTapActivity::class.java)
            .setData(unique(nonce, kind))
            .putExtra(EXTRA_LINK, link)
            .putExtra(EXTRA_FOR_DID, forDid)
            .putExtra(EXTRA_SWITCH, switchAccount)
            .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK)
        return PendingIntent.getActivity(context, 0, intent, FLAGS)
    }

    /** "See in Courier": the inbox, switched to the account. */
    fun inbox(context: Context, nonce: String, forDid: String): PendingIntent =
        tap(context, nonce, link = null, forDid = forDid, switchAccount = false, kind = "inbox")

    /** A button that works in the background; the notification goes away. */
    fun background(context: Context, nonce: String, action: String, forDid: String, value: String, tag: String?, id: Int): PendingIntent {
        val intent = Intent(context, NotificationActionReceiver::class.java)
            .setAction(action)
            .setData(unique(nonce, action))
            .putExtra(EXTRA_FOR_DID, forDid)
            .putExtra(EXTRA_VALUE, value)
            .putExtra(EXTRA_TAG, tag)
            .putExtra(EXTRA_ID, id)
        return PendingIntent.getBroadcast(context, 0, intent, FLAGS)
    }
}

/** Opens what a notification points to, after recording the tap. Shows nothing itself. */
class NotificationTapActivity : Activity() {
    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        val forDid = intent.getStringExtra(NotificationActions.EXTRA_FOR_DID).orEmpty()
        val link = intent.getStringExtra(NotificationActions.EXTRA_LINK)
        NotificationActionWorker.enqueue(this, NotificationActionWorker.ACTIVE, forDid, "")

        val inbox = if (forDid.isNotEmpty()) {
            Intent(this, MainActivity::class.java)
                .putExtra(MainActivity.EXTRA_FOR_DID, forDid)
                .addFlags(Intent.FLAG_ACTIVITY_NEW_TASK or Intent.FLAG_ACTIVITY_CLEAR_TOP)
        } else {
            packageManager.getLaunchIntentForPackage(packageName)
        }
        val view = link?.let { Intent(Intent.ACTION_VIEW, Uri.parse(it)).addFlags(Intent.FLAG_ACTIVITY_NEW_TASK) }
        runCatching {
            when {
                view == null -> inbox?.let { startActivity(it) }
                // Several accounts on the phone: Courier switches to this
                // one underneath, then the post opens.
                intent.getBooleanExtra(NotificationActions.EXTRA_SWITCH, false) && inbox != null ->
                    startActivities(arrayOf(inbox, view))
                else -> startActivity(view)
            }
        }
        finish()
    }
}

/** Hands a background button to [NotificationActionWorker] and clears its notification. */
class NotificationActionReceiver : BroadcastReceiver() {
    override fun onReceive(context: Context, intent: Intent) {
        val kind = when (intent.action) {
            NotificationActions.ACTION_MUTE -> NotificationActionWorker.MUTE
            NotificationActions.ACTION_REMOVE -> NotificationActionWorker.REMOVE
            else -> return
        }
        NotificationActionWorker.enqueue(
            context, kind,
            intent.getStringExtra(NotificationActions.EXTRA_FOR_DID).orEmpty(),
            intent.getStringExtra(NotificationActions.EXTRA_VALUE).orEmpty(),
        )
        val manager = context.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        val id = intent.getIntExtra(NotificationActions.EXTRA_ID, 0)
        val tag = intent.getStringExtra(NotificationActions.EXTRA_TAG)
        if (tag != null) manager.cancel(tag, id) else manager.cancel(id)
    }
}

/**
 * Carries out a notification action with the session of the account the
 * push was for, once there's a network, and records it as activity.
 */
class NotificationActionWorker(context: Context, params: WorkerParameters) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result {
        val kind = inputData.getString(KEY_KIND) ?: return Result.failure()
        val forDid = inputData.getString(KEY_FOR_DID).orEmpty()
        val value = inputData.getString(KEY_VALUE).orEmpty()
        val account = AuthManager.accounts(applicationContext).firstOrNull { it.did == forDid }
        if (account == null) {
            when (kind) {
                MUTE -> tell("Couldn't mute the thread", "That account isn't signed in on this phone.")
                REMOVE -> tell("Courier sweep", "Couldn't approve: sign in to the admin account on this phone.")
            }
            return Result.success()
        }
        val bearer = "Bearer ${account.sessionToken}"
        val ok = runCatching {
            when (kind) {
                MUTE -> {
                    val root = ApiClient.api.silenceThread(bearer, ThreadUriRequest(value)).root
                    // Muted for the account the inbox shows: off its list too.
                    // ThreadFollows is the inbox's: changed on the main thread.
                    if (forDid == activeDid()) withContext(Dispatchers.Main) { ThreadFollows.silenced(root) }
                    true
                }
                REMOVE -> {
                    // On success the server's own push says what was done.
                    when (ApiClient.api.approveSweep(bearer, SweepApproveRequest(value)).code()) {
                        in 200..299 -> {}
                        409 -> tell("Courier sweep", "Nothing removed: the report changed since. The latest report has what's waiting.")
                        403 -> tell("Courier sweep", "Only an admin account can approve the sweep.")
                        401 -> tell("Courier sweep", "Your session expired. Open Courier and sign in again.")
                        else -> return@runCatching false
                    }
                    true
                }
                else -> true
            }
        }.getOrElse { e ->
            if (e is kotlinx.coroutines.CancellationException) throw e
            // Answers that retrying can't change.
            when ((e as? retrofit2.HttpException)?.code()) {
                401 -> { tell("Couldn't mute the thread", "Your session expired. Open Courier and sign in again."); true }
                404 -> { tell("Couldn't mute the thread", "That thread is gone."); true }
                else -> false
            }
        }
        if (!ok) {
            if (runAttemptCount < MAX_ATTEMPTS) return Result.retry()
            when (kind) {
                MUTE -> tell("Couldn't mute the thread", "Open Courier and mute it from the inbox.")
                REMOVE -> tell("Courier sweep", "Couldn't reach Courier. Try again from the report.")
            }
        }
        // Using a notification: worth recording, not worth retrying for.
        runCatching { ApiClient.api.markActive(bearer) }
        return Result.success()
    }

    private fun activeDid(): String? =
        applicationContext.getSharedPreferences("courier_auth", Context.MODE_PRIVATE).getString("did", null)

    /** A notification with the result of an action done in the background. */
    private fun tell(title: String, body: String) {
        val notification = NotificationCompat.Builder(applicationContext, "other")
            .setSmallIcon(R.drawable.ic_notification)
            .setContentTitle(title)
            .setContentText(body)
            .setStyle(NotificationCompat.BigTextStyle().bigText(body))
            .setAutoCancel(true)
            .build()
        val manager = applicationContext.getSystemService(Context.NOTIFICATION_SERVICE) as NotificationManager
        manager.notify(System.currentTimeMillis().toInt(), notification)
    }

    companion object {
        const val ACTIVE = "active"
        const val MUTE = "mute"
        const val REMOVE = "remove"
        private const val KEY_KIND = "kind"
        private const val KEY_FOR_DID = "forDid"
        private const val KEY_VALUE = "value"
        private const val MAX_ATTEMPTS = 3

        fun enqueue(context: Context, kind: String, forDid: String, value: String) {
            if (forDid.isEmpty() && kind == ACTIVE) return
            val request = OneTimeWorkRequestBuilder<NotificationActionWorker>()
                .setInputData(workDataOf(KEY_KIND to kind, KEY_FOR_DID to forDid, KEY_VALUE to value))
                .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
                .build()
            WorkManager.getInstance(context).enqueue(request)
        }
    }
}

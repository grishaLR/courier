package social.courier.app.service

import android.content.Context
import androidx.work.Constraints
import androidx.work.CoroutineWorker
import androidx.work.ExistingWorkPolicy
import androidx.work.NetworkType
import androidx.work.OneTimeWorkRequestBuilder
import androidx.work.WorkManager
import androidx.work.WorkerParameters

/**
 * Reports the notification setting if it changed (PushTransport). Queued
 * from a check push, so it runs after the push handler has returned, even
 * in Doze, once there's a network; and when the app comes back.
 */
class NotificationReportWorker(context: Context, params: WorkerParameters) : CoroutineWorker(context, params) {
    override suspend fun doWork(): Result =
        if (PushTransport.reportNotificationsIfChanged(applicationContext)) Result.success() else Result.retry()

    companion object {
        fun enqueue(context: Context) {
            val request = OneTimeWorkRequestBuilder<NotificationReportWorker>()
                .setConstraints(Constraints.Builder().setRequiredNetworkType(NetworkType.CONNECTED).build())
                .build()
            WorkManager.getInstance(context)
                .enqueueUniqueWork("notification-report", ExistingWorkPolicy.REPLACE, request)
        }
    }
}

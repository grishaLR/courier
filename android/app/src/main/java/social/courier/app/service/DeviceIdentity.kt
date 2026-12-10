package social.courier.app.service

import android.content.Context
import android.os.Build
import java.io.File
import java.util.UUID

/**
 * Who this install is to the server: every request carries its ID, so the
 * account's pushes reach each of its devices and signing out removes only
 * this one. Set up in CourierApplication.onCreate.
 */
object DeviceIdentity {
    @Volatile private var installId: String? = null
    @Volatile private var appContext: Context? = null

    /**
     * Reads or makes the ID. It's kept in noBackupFilesDir, which Auto
     * Backup and device-to-device transfer skip: a phone restored from this
     * one's backup gets its own ID, rather than taking this one's pushes.
     */
    fun init(context: Context) {
        appContext = context.applicationContext
        if (installId != null) return
        val file = File(context.noBackupFilesDir, FILE)
        installId = runCatching { file.readText().trim() }.getOrNull()?.takeIf { it.isNotEmpty() }
            ?: UUID.randomUUID().toString().also { id -> runCatching { file.writeText(id) } }
    }

    /** The install's ID; null only before [init]. */
    val id: String? get() = installId

    /** What "Your devices" calls this one ("Google Pixel 8"). */
    val name: String by lazy {
        val maker = Build.MANUFACTURER.replaceFirstChar { it.uppercase() }
        val model = Build.MODEL
        (if (model.startsWith(maker, ignoreCase = true)) model else "$maker $model").take(64)
    }

    /**
     * Whether Courier may show notifications here, sent with the push
     * token: the server signs out a device that's had them off for two
     * weeks. Null before [init].
     */
    fun notificationsOn(): Boolean? {
        val ctx = appContext ?: return null
        val nm = androidx.core.app.NotificationManagerCompat.from(ctx)
        if (!nm.areNotificationsEnabled()) {
            // Android 13+: off until the permission prompt is answered.
            // Not asked yet is unknown, as on iOS, not off.
            val answered = ctx.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getBoolean(KEY_ANSWERED, false)
            return if (Build.VERSION.SDK_INT >= 33 && !answered) null else false
        }
        // Every Courier channel turned off is off too.
        val channels = nm.notificationChannelsCompat
        if (channels.isNotEmpty() && channels.all { it.importance == androidx.core.app.NotificationManagerCompat.IMPORTANCE_NONE }) {
            return false
        }
        return true
    }

    /** The notification permission prompt was answered, yes or no. */
    fun markPermissionAnswered(context: Context) {
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit().putBoolean(KEY_ANSWERED, true).apply()
    }

    private const val PREFS = "courier_device"
    private const val KEY_ANSWERED = "notification_prompt_answered"

    private const val FILE = "courier_install_id"
}

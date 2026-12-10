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

    /**
     * Reads or makes the ID. It's kept in noBackupFilesDir, which Auto
     * Backup and device-to-device transfer skip: a phone restored from this
     * one's backup gets its own ID, rather than taking this one's pushes.
     */
    fun init(context: Context) {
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

    private const val FILE = "courier_install_id"
}

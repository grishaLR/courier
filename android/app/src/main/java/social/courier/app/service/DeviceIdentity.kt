package social.courier.app.service

import android.content.Context
import android.os.Build
import java.util.UUID

/**
 * Who this install is to the server: every request carries its ID, so the
 * account's pushes reach each of its devices and signing out removes only
 * this one. Set up in CourierApplication.onCreate.
 */
object DeviceIdentity {
    @Volatile private var installId: String? = null

    fun init(context: Context) {
        if (installId != null) return
        val prefs = context.getSharedPreferences("courier_device", Context.MODE_PRIVATE)
        installId = prefs.getString(KEY, null) ?: UUID.randomUUID().toString().also {
            prefs.edit().putString(KEY, it).apply()
        }
    }

    /** The install's ID; null only before [init]. */
    val id: String? get() = installId

    /** What "Your devices" calls this one ("Google Pixel 8"). */
    val name: String by lazy {
        val maker = Build.MANUFACTURER.replaceFirstChar { it.uppercase() }
        val model = Build.MODEL
        (if (model.startsWith(maker, ignoreCase = true)) model else "$maker $model").take(64)
    }

    private const val KEY = "install_id"
}

package social.courier.app.ui.common

import android.content.Context
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.withContext
import org.json.JSONObject
import java.net.HttpURLConnection
import java.net.URL
import java.net.URLEncoder

/**
 * Avatars of the signed-in accounts, from their public Bluesky profiles.
 * Kept on disk so they show at once on launch, and refreshed in the
 * background; a failed refresh keeps what was saved.
 */
object ProfileStore {
    private const val PREFS = "courier_profiles"

    private val _avatars = MutableStateFlow<Map<String, String>>(emptyMap())
    /** DID → avatar URL. */
    val avatars: StateFlow<Map<String, String>> = _avatars

    fun load(context: Context) {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        _avatars.value = p.all.mapNotNull { (k, v) -> (v as? String)?.let { k to it } }.toMap()
    }

    suspend fun refresh(context: Context, dids: List<String>) {
        val p = context.getSharedPreferences(PREFS, Context.MODE_PRIVATE)
        val updated = _avatars.value.toMutableMap()
        for (did in dids) {
            val avatar = fetchAvatar(did) ?: continue
            updated[did] = avatar
            p.edit().putString(did, avatar).apply()
        }
        _avatars.value = updated
    }

    private suspend fun fetchAvatar(did: String): String? = withContext(Dispatchers.IO) {
        runCatching {
            val url = URL(
                "https://public.api.bsky.app/xrpc/app.bsky.actor.getProfile?actor=" +
                    URLEncoder.encode(did, "UTF-8")
            )
            val conn = url.openConnection() as HttpURLConnection
            conn.connectTimeout = 10_000
            conn.readTimeout = 10_000
            try {
                if (conn.responseCode != 200) return@runCatching null
                val body = conn.inputStream.bufferedReader().use { it.readText() }
                JSONObject(body).optString("avatar").takeIf { it.isNotEmpty() }
            } finally {
                conn.disconnect()
            }
        }.getOrNull()
    }
}

package social.courier.app.service

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import retrofit2.HttpException
import social.courier.app.api.ApiClient
import social.courier.app.api.ThreadUriRequest
import social.courier.app.model.CourierNotification
import social.courier.app.model.NotificationType
import social.courier.app.model.ThreadFollow

/**
 * The threads this account follows, shared by the inbox and Preferences.
 * Touched from the main thread only (Compose's scopes).
 */
object ThreadFollows {
    private val _follows = MutableStateFlow<List<ThreadFollow>>(emptyList())
    val follows: StateFlow<List<ThreadFollow>> = _follows
    private val _max = MutableStateFlow(50)
    val max: StateFlow<Int> = _max
    /** Threads being followed or silenced, by thread key (see [key]). */
    private val _busy = MutableStateFlow<Set<String>>(emptySet())
    val busy: StateFlow<Set<String>> = _busy
    private val _loaded = MutableStateFlow(false)
    val loaded: StateFlow<Boolean> = _loaded
    /**
     * Bumped on account switch: a request from the old account that ends
     * afterwards must not write its follows here.
     */
    @Volatile private var generation = 0

    /** Fetches the list. Returns whether it loaded. */
    suspend fun load(sessionToken: String?): Boolean {
        val token = sessionToken ?: return false
        val gen = generation
        val list = runCatching { ApiClient.api.listThreads("Bearer $token") }.getOrNull() ?: return false
        if (gen != generation) return false
        _follows.value = list.threads
        _max.value = list.max
        _loaded.value = true
        return true
    }

    /** A thread silenced elsewhere (a notification's Mute thread). */
    fun silenced(root: String) {
        _follows.value = _follows.value.filter { it.root != root }
    }

    /** Switching or signing out of an account. */
    fun clear() {
        generation++
        _follows.value = emptyList()
        _busy.value = emptySet()
        _loaded.value = false
    }

    /**
     * The post a row follows from: for a reply to you, your post (the
     * conversation under it); for a mention, quote or reply in a thread you
     * follow, their post. Only Bluesky posts; null where following makes no
     * sense.
     */
    fun anchor(n: CourierNotification): String? {
        if (n.collection != "app.bsky.feed.post") return null
        return when (n.type) {
            NotificationType.REPLY -> n.subjectUri
            NotificationType.MENTION, NotificationType.QUOTE, NotificationType.THREAD -> n.uri
            else -> null
        }
    }

    /** The followed thread a row belongs to, when that's known. */
    private fun followFor(n: CourierNotification, follows: List<ThreadFollow>): ThreadFollow? {
        n.threadRoot?.let { root -> return follows.firstOrNull { it.root == root } }
        val anchor = anchor(n) ?: return null
        return follows.firstOrNull { it.root == anchor || anchor in it.anchors }
    }

    /** One key per thread where it's known, so two rows in one thread can't change it at once. */
    fun key(n: CourierNotification, follows: List<ThreadFollow>): String? =
        n.threadRoot ?: followFor(n, follows)?.root ?: anchor(n)

    /** null: the row can't be followed. Otherwise whether it is. */
    fun isFollowed(n: CourierNotification, follows: List<ThreadFollow>, loaded: Boolean): Boolean? {
        if (anchor(n) == null) return null
        // Before the list loads, a thread row is followed: it came from one.
        if (!loaded) return n.type == NotificationType.THREAD
        return followFor(n, follows) != null
    }

    /** Follows or silences the row's thread. Returns a message to show when it didn't work. */
    suspend fun toggle(n: CourierNotification, sessionToken: String?): String? {
        val token = sessionToken ?: return null
        val anchor = anchor(n) ?: return null
        val startKey = key(n, _follows.value) ?: return null
        if (startKey in _busy.value) return null
        val gen = generation
        _busy.value = _busy.value + startKey
        var followed = false
        try {
            // Acting on a guess would follow twice or silence nothing: get
            // the list first.
            if (!_loaded.value && !load(token)) return "Couldn't reach Courier. Try again."
            if (gen != generation) return null
            followed = isFollowed(n, _follows.value, true) ?: return null
            if (followed) {
                // Any post in the thread does; the root when it's known.
                val target = n.threadRoot ?: followFor(n, _follows.value)?.root ?: anchor
                val root = ApiClient.api.silenceThread("Bearer $token", ThreadUriRequest(target)).root
                if (gen != generation) return null
                _follows.value = _follows.value.filter { it.root != root }
            } else {
                val f = ApiClient.api.followThread("Bearer $token", ThreadUriRequest(anchor))
                if (gen != generation) return null
                _follows.value = listOf(f) + _follows.value.filter { it.root != f.root }
            }
            return null
        } catch (e: HttpException) {
            return when {
                e.code() == 409 && !followed ->
                    "You follow ${_max.value} threads, the most allowed. Silence one in Preferences first."
                e.code() == 404 -> "That post is gone."
                else -> "Couldn't change that. Try again."
            }
        } catch (_: Exception) {
            return "Couldn't change that. Try again."
        } finally {
            if (gen == generation) _busy.value = _busy.value - startKey
        }
    }

    /** Silences a thread from the Preferences list. Returns a message to show when it didn't work. */
    suspend fun silence(root: String, sessionToken: String?): String? {
        val token = sessionToken ?: return null
        if (root in _busy.value) return null
        val gen = generation
        _busy.value = _busy.value + root
        try {
            ApiClient.api.silenceThread("Bearer $token", ThreadUriRequest(root))
            if (gen == generation) _follows.value = _follows.value.filter { it.root != root }
            return null
        } catch (_: Exception) {
            return "Couldn't silence that thread. Try again."
        } finally {
            if (gen == generation) _busy.value = _busy.value - root
        }
    }
}

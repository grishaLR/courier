package social.courier.app.service

import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import retrofit2.HttpException
import social.courier.app.api.ApiClient
import social.courier.app.api.ThreadUriRequest
import social.courier.app.model.CourierNotification
import social.courier.app.model.NotificationType
import social.courier.app.model.ThreadFollow

/** The threads this account follows, shared by the inbox and Preferences. */
object ThreadFollows {
    private val _follows = MutableStateFlow<List<ThreadFollow>>(emptyList())
    val follows: StateFlow<List<ThreadFollow>> = _follows
    private val _max = MutableStateFlow(50)
    val max: StateFlow<Int> = _max
    /** Rows being followed or silenced, by notification id (uri + createdAt). */
    private val _busy = MutableStateFlow<Set<String>>(emptySet())
    val busy: StateFlow<Set<String>> = _busy
    private val _loaded = MutableStateFlow(false)
    val loaded: StateFlow<Boolean> = _loaded

    suspend fun load(sessionToken: String?) {
        val token = sessionToken ?: return
        val list = runCatching { ApiClient.api.listThreads("Bearer $token") }.getOrNull() ?: return
        _follows.value = list.threads
        _max.value = list.max
        _loaded.value = true
    }

    /** Switching or signing out of an account. */
    fun clear() {
        _follows.value = emptyList()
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
        val followed = isFollowed(n, _follows.value, _loaded.value) ?: return null
        val id = n.uri + n.createdAt
        if (id in _busy.value) return null
        _busy.value = _busy.value + id
        try {
            if (followed) {
                // Any post in the thread does; the root when it's known.
                val target = n.threadRoot ?: followFor(n, _follows.value)?.root ?: anchor
                val root = ApiClient.api.silenceThread("Bearer $token", ThreadUriRequest(target)).root
                _follows.value = _follows.value.filter { it.root != root }
            } else {
                val f = ApiClient.api.followThread("Bearer $token", ThreadUriRequest(anchor))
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
            _busy.value = _busy.value - id
        }
    }

    /** Silences a thread from the Preferences list. */
    suspend fun silence(root: String, sessionToken: String?) {
        val token = sessionToken ?: return
        if (runCatching { ApiClient.api.silenceThread("Bearer $token", ThreadUriRequest(root)) }.isSuccess) {
            _follows.value = _follows.value.filter { it.root != root }
        }
    }
}

package social.courier.app.ui.inbox

import android.Manifest
import android.content.ActivityNotFoundException
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.widget.Toast
import androidx.compose.foundation.combinedClickable
import social.courier.app.service.ThreadFollows
import social.courier.app.service.NotificationPoster
import social.courier.app.model.ThreadFollow
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.browser.customtabs.CustomTabsIntent
import androidx.core.content.ContextCompat
import androidx.compose.animation.animateContentSize
import androidx.compose.animation.core.animateFloatAsState
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.LazyRow
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.*
import androidx.compose.material3.*
import androidx.compose.material3.pulltorefresh.PullToRefreshBox
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.graphicsLayer
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontFamily
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import coil.compose.AsyncImage
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import social.courier.app.CourierApplication
import social.courier.app.api.ApiClient
import social.courier.app.api.BlogPrefRequest
import social.courier.app.api.BlogSub
import social.courier.app.api.DeviceInfo
import social.courier.app.api.ConnectableApp
import social.courier.app.api.CatchupWindow
import social.courier.app.api.HydrateBatchRequest
import social.courier.app.api.HydrateRequest
import social.courier.app.api.LiveLevelRequest
import social.courier.app.ui.status.CatchupDismissals
import social.courier.app.model.NotificationDetails
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import social.courier.app.ui.status.MissedActivityBanner
import social.courier.app.ui.status.MissingDetailsBanner
import social.courier.app.ui.status.NoticeArea
import social.courier.app.model.AppGroup
import social.courier.app.model.AppInfo
import social.courier.app.model.CourierNotification
import social.courier.app.model.InboxGrouping
import social.courier.app.model.LiveSettings
import social.courier.app.model.NotificationType
import social.courier.app.model.OtherAppsResponse
import social.courier.app.service.NotificationStream
import social.courier.app.service.PushTransport
import org.unifiedpush.android.connector.UnifiedPush
import social.courier.app.ui.common.AccountAvatar
import social.courier.app.ui.common.OrbitLoader
import social.courier.app.ui.common.ProfileStore
import social.courier.app.ui.preferences.LIVE_LEVELS
import social.courier.app.ui.preferences.LiveStreamsPeople
import social.courier.app.ui.onboarding.OnboardingActivity
import social.courier.app.ui.status.OutageBanner
import social.courier.app.ui.status.StatusMonitor
import social.courier.app.ui.status.StatusRow
import social.courier.app.ui.status.StatusSheet
import social.courier.app.ui.theme.AppTheme
import social.courier.app.ui.theme.CourierTheme

enum class AppTab { Inbox, Preferences }

class MainActivity : ComponentActivity() {
    private val authManager get() = (application as CourierApplication).authManager
    private val themeManager get() = (application as CourierApplication).themeManager
    private val stream = NotificationStream()

    /** Result of the last "connect an app" sign-in, delivered by deep link. */
    data class ConnectResult(val app: String, val connected: Boolean, val message: String?)
    private val connectResult = kotlinx.coroutines.flow.MutableStateFlow<ConnectResult?>(null)
    /** Bumped on resume, so screens can refresh after a sign-in tab closes. */
    private val resumes = kotlinx.coroutines.flow.MutableStateFlow(0)

    override fun onResume() {
        super.onResume()
        resumes.value++
        // Notifications turned on or off in Settings since the server heard.
        social.courier.app.service.NotificationReportWorker.enqueue(this)
    }

    companion object {
        /** Set by a notification tap: the account it was for. */
        const val EXTRA_FOR_DID = "social.courier.app.FOR_DID"

        fun isConnectCallback(uri: Uri): Boolean =
            uri.scheme == "social.courier" && uri.path == "/connect/callback"

        private const val SESSION_EXPIRED = "Your session has expired. Sign out and sign in again."

        private fun Throwable.isUnauthorized() = this is retrofit2.HttpException && code() == 401

        private const val ONBOARDING_PREFS = "courier_onboarding"
        private const val KEY_BLUESKY_NOTICE_SHOWN = "bluesky_notice_shown"
        /** Bluesky's catalog entry in Courier's per-app preferences. */
        private const val BLUESKY_APP = "app.bsky"
    }

    @Composable
    private fun BlueskyNoticeDialog(onDone: (turnOffBluesky: Boolean) -> Unit) {
        AlertDialog(
            onDismissRequest = { onDone(false) },
            title = { Text("Already using the Bluesky app?") },
            text = {
                Text(
                    "Bluesky sends its own notifications for likes, replies and follows, " +
                        "so you may get each one twice. Turn Bluesky off in Courier, or keep " +
                        "both and turn off notifications in the Bluesky app's settings instead. " +
                        "You can change this later in Preferences."
                )
            },
            confirmButton = {
                TextButton(onClick = { onDone(true) }) { Text("Turn off Bluesky in Courier") }
            },
            dismissButton = {
                TextButton(onClick = { onDone(false) }) { Text("Keep both") }
            },
        )
    }

    /**
     * The active account's handle; tapping it lists every signed-in account
     * to switch to, and "Add account". Every account gets push notifications;
     * the active one is what the inbox and preferences show.
     */
    @Composable
    private fun AccountMenu() {
        var open by remember { mutableStateOf(false) }
        var confirmSignOut by remember { mutableStateOf(false) }
        val accounts = remember(open) { authManager.accounts }
        val active = authManager.did
        val handle = authManager.handle ?: active ?: ""
        val scope = rememberCoroutineScope()
        Box {
            IconButton(onClick = { open = true }) {
                AccountAvatar(did = active, size = 32.dp)
            }
            DropdownMenu(expanded = open, onDismissRequest = { open = false }) {
                accounts.forEach { account ->
                    DropdownMenuItem(
                        text = { Text("@${account.handle ?: account.did}") },
                        leadingIcon = { AccountAvatar(did = account.did, size = 24.dp) },
                        trailingIcon = if (account.did == active) {
                            { Icon(Icons.Default.Check, "Active") }
                        } else null,
                        onClick = {
                            open = false
                            // Recreating reloads the inbox and reconnects the
                            // live stream with the new session.
                            if (account.did != active && authManager.switchTo(account.did)) recreate()
                        },
                    )
                }
                DropdownMenuItem(
                    text = { Text("Add account") },
                    leadingIcon = { Icon(Icons.Default.Add, null) },
                    onClick = {
                        open = false
                        startActivity(
                            Intent(this@MainActivity, OnboardingActivity::class.java)
                                .putExtra(OnboardingActivity.EXTRA_ADD_ACCOUNT, true)
                        )
                    },
                )
                HorizontalDivider()
                DropdownMenuItem(
                    text = { Text("Sign out of @$handle", color = MaterialTheme.colorScheme.error) },
                    leadingIcon = { Icon(Icons.Default.ExitToApp, null, tint = MaterialTheme.colorScheme.error) },
                    onClick = {
                        open = false
                        confirmSignOut = true
                    },
                )
            }
        }
        if (confirmSignOut) {
            AlertDialog(
                onDismissRequest = { confirmSignOut = false },
                title = { Text("Sign out of @$handle?") },
                text = {
                    Text(
                        if (authManager.accounts.size > 1)
                            "This device stops getting notifications for this account. Your other accounts stay signed in."
                        else "This device stops getting notifications. Other devices you're signed in on keep theirs."
                    )
                },
                confirmButton = {
                    TextButton(onClick = {
                        confirmSignOut = false
                        scope.launch {
                            // Signs out the active account only; with
                            // another one left, show that one's inbox.
                            if (authManager.signOut()) {
                                recreate()
                            } else {
                                startActivity(Intent(this@MainActivity, OnboardingActivity::class.java))
                                finish()
                            }
                        }
                    }) { Text("Sign out", color = MaterialTheme.colorScheme.error) }
                },
                dismissButton = {
                    TextButton(onClick = { confirmSignOut = false }) { Text("Cancel") }
                },
            )
        }
    }

    /** Turns off Bluesky in the per-app preferences, keeping the others. */
    private suspend fun turnOffBluesky() {
        val token = authManager.sessionToken ?: return
        val bearer = "Bearer $token"
        val result = runCatching {
            // The server replaces the whole map, so start from the saved one.
            val prefs = ApiClient.api.getAppPrefs(bearer).toMutableMap()
            prefs[BLUESKY_APP] = false
            ApiClient.api.setAppPrefs(bearer, prefs)
        }
        Toast.makeText(
            this,
            if (result.isSuccess) "Bluesky turned off in Courier"
            else "Couldn't turn off Bluesky. Try again in Preferences.",
            Toast.LENGTH_SHORT,
        ).show()
    }

    private fun handleConnectCallback(intent: Intent?) {
        val uri = intent?.data ?: return
        if (!isConnectCallback(uri)) return
        val app = uri.getQueryParameter("app") ?: return
        val ok = uri.getQueryParameter("status") == "connected"
        val message = uri.getQueryParameter("message")
        connectResult.value = ConnectResult(app, ok, message)
        // Consume it, so recreating the activity doesn't report it again.
        intent.data = null
        Toast.makeText(
            this,
            if (ok) "Connected" else (message ?: "Couldn't connect"),
            Toast.LENGTH_LONG,
        ).show()
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        setIntent(intent)
        handleConnectCallback(intent)
    }

    private val requestNotificationPermission =
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { granted ->
            // Allowed, or clearly denied (Android then offers a rationale).
            // A prompt swiped away is neither: still unknown, not off.
            val denied = !granted && Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU &&
                shouldShowRequestPermissionRationale(Manifest.permission.POST_NOTIFICATIONS)
            if (granted || denied) {
                social.courier.app.service.DeviceIdentity.markPermissionAnswered(this)
                social.courier.app.service.NotificationReportWorker.enqueue(this)
            }
        }

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)
        if (Build.VERSION.SDK_INT >= Build.VERSION_CODES.TIRAMISU) {
            if (ContextCompat.checkSelfPermission(this, Manifest.permission.POST_NOTIFICATIONS)
                != PackageManager.PERMISSION_GRANTED) {
                requestNotificationPermission.launch(Manifest.permission.POST_NOTIFICATIONS)
            }
        }
        // After a rotation the activity is recreated with the same intent;
        // its result was already shown.
        ProfileStore.load(this)
        lifecycleScope.launch {
            ProfileStore.refresh(applicationContext, authManager.accounts.map { it.did })
        }
        if (savedInstanceState == null) {
            intent?.getStringExtra(EXTRA_FOR_DID)?.let { authManager.switchTo(it) }
            handleConnectCallback(intent)
        }
        // Opened from a notification after signing out of everything.
        if (!authManager.isAuthenticated) {
            startActivity(Intent(this, OnboardingActivity::class.java))
            finish()
            return
        }
        setContent {
            CourierTheme(themeManager) {
                AppShell()
            }
        }
    }

    override fun onStart() {
        super.onStart()
        authManager.did?.let { stream.connect(it, authManager.sessionToken) }
        val ctx = applicationContext
        lifecycleScope.launch { PushTransport.onAppStart(ctx) }
        // Poll only while the app is open.
        StatusMonitor.start(lifecycleScope)
    }

    override fun onStop() {
        super.onStop()
        stream.disconnect()
        StatusMonitor.stop()
    }

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    fun AppShell() {
        var currentTab by remember { mutableStateOf(AppTab.Inbox) }
        var notifications by remember { mutableStateOf(listOf<CourierNotification>()) }
        var isLoading by remember { mutableStateOf(true) }
        var isRefreshing by remember { mutableStateOf(false) }
        // URIs whose details are being loaded.
        var loadingDetails by remember { mutableStateOf(setOf<String>()) }
        // URIs tried whose details are still missing.
        var detailsUnavailable by remember { mutableStateOf(setOf<String>()) }
        // URIs that hit Courier's own rate limit: worth a retry soon.
        var detailsBusy by remember { mutableStateOf(setOf<String>()) }
        val scope = rememberCoroutineScope()
        // A recent stretch Courier wasn't listening, offered as a banner.
        var catchupWindow by remember { mutableStateOf<CatchupWindow?>(null) }
        var checkingCatchup by remember { mutableStateOf(false) }
        var catchupNote by remember { mutableStateOf<String?>(null) }
        val loadCatchup: () -> Unit = {
            authManager.did?.let { did ->
                scope.launch {
                    try {
                        val res = ApiClient.api.getCatchup("Bearer ${authManager.sessionToken}")
                        val window = CatchupDismissals.toShow(
                            res.windows.orEmpty(), CatchupDismissals.dismissed(this@MainActivity, did),
                        )
                        // A note belongs to the window it was about, as it was then.
                        if (window != catchupWindow) catchupNote = null
                        catchupWindow = window
                    } catch (_: Exception) {}
                }
            }
        }
        var showStatus by remember { mutableStateOf(false) }

        val refresh: () -> Unit = {
            authManager.did?.let { did ->
                scope.launch {
                    isRefreshing = true
                    loadCatchup()
                    try {
                        notifications = ApiClient.api.getNotifications("Bearer ${authManager.sessionToken}", did)
                    } catch (_: Exception) {}
                    isRefreshing = false
                }
            }
        }
        val loadDetails: (CourierNotification) -> Unit = { notif ->
            if (notif.uri !in loadingDetails) {
                scope.launch {
                    loadingDetails = loadingDetails + notif.uri
                    try {
                        val filled = ApiClient.api.hydrateNotification(
                            "Bearer ${authManager.sessionToken}", HydrateRequest(notif.uri),
                        )
                        notifications = notifications.map { if (it.uri == notif.uri) filled else it }
                        detailsBusy = detailsBusy - notif.uri
                        // Still down: say so, or the tap looks ignored.
                        detailsUnavailable = if (filled.isIncomplete) detailsUnavailable + notif.uri
                        else detailsUnavailable - notif.uri
                    } catch (e: retrofit2.HttpException) {
                        if (e.code() == 404) {
                            // The server no longer has it: stop offering.
                            notifications = notifications.map {
                                if (it.uri == notif.uri) it.copy(incomplete = null) else it
                            }
                            detailsUnavailable = detailsUnavailable - notif.uri
                        } else if (e.code() == 429) {
                            detailsBusy = detailsBusy + notif.uri
                        } else {
                            detailsUnavailable = detailsUnavailable + notif.uri
                        }
                    } catch (_: Exception) {
                        detailsUnavailable = detailsUnavailable + notif.uri
                    }
                    loadingDetails = loadingDetails - notif.uri
                }
            }
        }
        // One request for all of them, so it doesn't use up the rate limit
        // (the server works through them a few at a time).
        val loadAllDetails: (List<CourierNotification>) -> Unit = { rows ->
            val uris = rows.map { it.uri }.filter { it !in loadingDetails }.take(30)
            if (uris.isNotEmpty()) scope.launch {
                loadingDetails = loadingDetails + uris
                try {
                    val batch = ApiClient.api.hydrateNotifications(
                        "Bearer ${authManager.sessionToken}", HydrateBatchRequest(uris),
                    )
                    val filled = batch.notifications.orEmpty().associateBy { it.uri }
                    // Out of time before these were tried: left as they are,
                    // still offered.
                    val untried = batch.notReached.orEmpty().toSet()
                    notifications = notifications.map { n ->
                        when {
                            n.uri !in uris || n.uri in untried -> n
                            n.uri in filled -> filled.getValue(n.uri)
                            else -> n.copy(incomplete = null) // the server no longer has it
                        }
                    }
                    val still = uris.filter { filled[it]?.isIncomplete == true }
                    val tried = uris.toSet() - untried
                    detailsUnavailable = detailsUnavailable - tried + still
                    detailsBusy = detailsBusy - tried
                } catch (e: retrofit2.HttpException) {
                    if (e.code() == 429) detailsBusy = detailsBusy + uris
                    else detailsUnavailable = detailsUnavailable + uris
                } catch (_: Exception) {
                    detailsUnavailable = detailsUnavailable + uris
                }
                loadingDetails = loadingDetails - uris.toSet()
            }
        }

        if (showStatus) {
            StatusSheet(sessionToken = authManager.sessionToken, onDismiss = { showStatus = false })
        }

        LaunchedEffect(Unit) {
            authManager.did?.let { did ->
                try { notifications = ApiClient.api.getNotifications("Bearer ${authManager.sessionToken}", did) } catch (_: Exception) {}
                isLoading = false
                loadCatchup()
            }
        }

        LaunchedEffect(Unit) {
            stream.notifications.collect { notif ->
                notifications = listOf(notif) + notifications.take(99)
            }
        }

        // Shown once, after the first sign-in: Bluesky's own app already
        // notifies, so each Bluesky notification could arrive twice.
        val onboardingPrefs = remember { getSharedPreferences(ONBOARDING_PREFS, MODE_PRIVATE) }
        var showBlueskyNotice by remember {
            mutableStateOf(!onboardingPrefs.getBoolean(KEY_BLUESKY_NOTICE_SHOWN, false))
        }
        if (showBlueskyNotice) {
            BlueskyNoticeDialog(onDone = { turnOff ->
                showBlueskyNotice = false
                onboardingPrefs.edit().putBoolean(KEY_BLUESKY_NOTICE_SHOWN, true).apply()
                if (turnOff) scope.launch { turnOffBluesky() }
            })
        }

        Scaffold(
            topBar = {
                TopAppBar(
                    title = { Text(if (currentTab == AppTab.Inbox) "Inbox" else "Preferences") },
                    navigationIcon = {
                        if (currentTab == AppTab.Inbox) {
                            IconButton(onClick = {
                                scope.launch {
                                    authManager.sessionToken?.let { token ->
                                        try {
                                            ApiClient.api.clearNotifications("Bearer $token")
                                            notifications = emptyList()
                                        } catch (_: Exception) {}
                                    }
                                }
                            }) {
                                Icon(Icons.Default.Delete, "Clear all")
                            }
                        }
                    },
                    actions = { AccountMenu() },
                )
            },
            bottomBar = {
                NavigationBar {
                    NavigationBarItem(
                        selected = currentTab == AppTab.Inbox,
                        onClick = { currentTab = AppTab.Inbox },
                        icon = { Icon(Icons.Default.Notifications, null) },
                        label = { Text("Inbox") },
                    )
                    NavigationBarItem(
                        selected = currentTab == AppTab.Preferences,
                        onClick = { currentTab = AppTab.Preferences },
                        icon = { Icon(Icons.Default.Settings, null) },
                        label = { Text("Preferences") },
                    )
                }
            },
        ) { padding ->
            when (currentTab) {
                AppTab.Inbox -> InboxContent(
                    notifications = notifications,
                    isLoading = isLoading,
                    padding = padding,
                    onShowStatus = { showStatus = true },
                    isRefreshing = isRefreshing,
                    onRefresh = refresh,
                    loadingDetails = loadingDetails,
                    detailsUnavailable = detailsUnavailable,
                    detailsBusy = detailsBusy,
                    onLoadDetails = loadDetails,
                    onLoadAllDetails = loadAllDetails,
                    catchupBanner = catchupWindow?.let { window ->
                        {
                            MissedActivityBanner(
                                window = window,
                                checking = checkingCatchup,
                                note = catchupNote,
                                onCheck = {
                                    val did = authManager.did
                                    if (did != null && !checkingCatchup) scope.launch {
                                        checkingCatchup = true
                                        try {
                                            var res = ApiClient.api.runCatchup("Bearer ${authManager.sessionToken}")
                                            // The server checks in the background: wait for it, up to
                                            // about as long as it allows itself. (Older servers answer when done.)
                                            val giveUp = System.currentTimeMillis() + 150_000
                                            while (res.checking == true && System.currentTimeMillis() < giveUp) {
                                                delay(3_000)
                                                res = ApiClient.api.getCatchup("Bearer ${authManager.sessionToken}")
                                            }
                                            val w = res.windows.orEmpty().firstOrNull { it.id == window.id } ?: window
                                            catchupWindow = w
                                            catchupNote = when {
                                                !w.done -> "Couldn't check right now. Try again later."
                                                w.found == 0 -> {
                                                    CatchupDismissals.dismiss(this@MainActivity, w.id, did)
                                                    "Nothing was missed."
                                                }
                                                else -> null
                                            }
                                            if (w.done && w.found > 0) {
                                                try {
                                                    notifications = ApiClient.api.getNotifications("Bearer ${authManager.sessionToken}", did)
                                                } catch (_: Exception) {}
                                            }
                                        } catch (_: Exception) {
                                            catchupNote = "Couldn't check right now. Try again later."
                                        }
                                        checkingCatchup = false
                                    }
                                },
                                onDismiss = {
                                    authManager.did?.let { CatchupDismissals.dismiss(this@MainActivity, window.id, it) }
                                    catchupWindow = null
                                    catchupNote = null
                                },
                            )
                        }
                    },
                )
                AppTab.Preferences -> PreferencesContent(padding = padding, onShowStatus = { showStatus = true })
            }
        }
    }

    // ── Inbox ─────────────────────────────────────────────────────────────────

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    fun InboxContent(
        notifications: List<CourierNotification>,
        isLoading: Boolean,
        padding: PaddingValues,
        onShowStatus: () -> Unit,
        isRefreshing: Boolean,
        onRefresh: () -> Unit,
        loadingDetails: Set<String>,
        detailsUnavailable: Set<String>,
        detailsBusy: Set<String>,
        onLoadDetails: (CourierNotification) -> Unit,
        onLoadAllDetails: (List<CourierNotification>) -> Unit,
        catchupBanner: (@Composable () -> Unit)? = null,
    ) {
        val status by StatusMonitor.status.collectAsState()
        val unreachable by StatusMonitor.unreachable.collectAsState()
        val fresh by StatusMonitor.fresh.collectAsState()
        var selectedFilter by remember { mutableStateOf<String?>(null) }
        // "See more": which rows are open, what each showed, and which to
        // fetch again (a side failed). Kept here, so refreshes keep them.
        var expandedRows by remember { mutableStateOf(setOf<String>()) }
        var rowDetails by remember { mutableStateOf(mapOf<String, NotificationDetails>()) }
        var loadingMore by remember { mutableStateOf(setOf<String>()) }
        var refetchDetails by remember { mutableStateOf(setOf<String>()) }
        val detailsScope = rememberCoroutineScope()
        val follows by ThreadFollows.follows.collectAsState()
        val followsLoaded by ThreadFollows.loaded.collectAsState()
        val threadBusy by ThreadFollows.busy.collectAsState()
        LaunchedEffect(authManager.did) { ThreadFollows.load(authManager.sessionToken) }
        val toggleThread: (CourierNotification) -> Unit = { notif ->
            detailsScope.launch {
                ThreadFollows.toggle(notif, authManager.sessionToken)?.let {
                    Toast.makeText(this@MainActivity, it, Toast.LENGTH_LONG).show()
                }
            }
        }
        val toggleMore: (CourierNotification) -> Unit = { notif ->
            val id = notif.uri + notif.createdAt
            if (id in expandedRows) {
                expandedRows = expandedRows - id
            } else {
                expandedRows = expandedRows + id
                val fetch = (rowDetails[notif.uri] == null || notif.uri in refetchDetails) && notif.uri !in loadingMore
                if (fetch) detailsScope.launch {
                    loadingMore = loadingMore + notif.uri
                    try {
                        val d = ApiClient.api.notificationDetails("Bearer ${authManager.sessionToken}", HydrateRequest(notif.uri))
                        rowDetails = rowDetails + (notif.uri to d)
                        refetchDetails = if (d.partlyMissing) refetchDetails + notif.uri else refetchDetails - notif.uri
                    } catch (e: retrofit2.HttpException) {
                        // 404: an older server, or a notification it no longer
                        // keeps: show the row's own text in full.
                        if (rowDetails[notif.uri] == null) rowDetails = rowDetails + (notif.uri to NotificationDetails())
                        refetchDetails = if (e.code() == 404) refetchDetails - notif.uri else refetchDetails + notif.uri
                    } catch (_: Exception) {
                        if (rowDetails[notif.uri] == null) rowDetails = rowDetails + (notif.uri to NotificationDetails())
                        refetchDetails = refetchDetails + notif.uri
                    }
                    loadingMore = loadingMore - notif.uri
                }
            }
        }

        val filters = remember(notifications) {
            notifications.mapNotNull { it.resolvedAppName }.distinct()
        }
        val filtered = remember(notifications, selectedFilter) {
            if (selectedFilter == null) notifications
            else notifications.filter { it.resolvedAppName == selectedFilter }
        }
        // Likes and the like on one post, or follows in one app, as one row
        // (see InboxGrouping).
        val entries = remember(filtered) { InboxGrouping.group(filtered) }

        Column(modifier = Modifier.padding(padding)) {
            // Most important first: an outage, then missed activity, then
            // rows missing details (when several are).
            val toLoad = notifications.filter { it.isIncomplete && it.uri !in detailsUnavailable }
            val notices = buildList<@Composable () -> Unit> {
                StatusMonitor.bannerText(status, unreachable, fresh)?.let { text ->
                    add { OutageBanner(text, onClick = onShowStatus) }
                }
                catchupBanner?.let { add(it) }
                if (toLoad.size >= 2) add {
                    MissingDetailsBanner(toLoad.size, loading = loadingDetails.isNotEmpty()) {
                        onLoadAllDetails(toLoad)
                    }
                }
            }
            NoticeArea(notices)
            if (filters.isNotEmpty()) {
                LazyRow(
                    contentPadding = PaddingValues(horizontal = 12.dp, vertical = 8.dp),
                    horizontalArrangement = Arrangement.spacedBy(8.dp),
                ) {
                    item {
                        FilterChip(
                            selected = selectedFilter == null,
                            onClick = { selectedFilter = null },
                            label = { Text("All") },
                            colors = FilterChipDefaults.filterChipColors(
                                selectedContainerColor = MaterialTheme.colorScheme.primary,
                                selectedLabelColor = MaterialTheme.colorScheme.onPrimary,
                            ),
                        )
                    }
                    items(filters) { app ->
                        FilterChip(
                            selected = selectedFilter == app,
                            onClick = { selectedFilter = if (selectedFilter == app) null else app },
                            label = { Text(app) },
                            colors = FilterChipDefaults.filterChipColors(
                                selectedContainerColor = MaterialTheme.colorScheme.primary,
                                selectedLabelColor = MaterialTheme.colorScheme.onPrimary,
                            ),
                        )
                    }
                }
            }

            if (isLoading) {
                OrbitLoader(did = authManager.did, label = "Loading notifications")
            } else PullToRefreshBox(
                isRefreshing = isRefreshing,
                onRefresh = onRefresh,
                modifier = Modifier.fillMaxSize(),
            ) {
                if (filtered.isEmpty()) {
                    // Scrollable, so pulling works on an empty inbox too.
                    LazyColumn(Modifier.fillMaxSize()) {
                        item {
                            Column(
                                Modifier.fillParentMaxSize(),
                                horizontalAlignment = Alignment.CenterHorizontally,
                                verticalArrangement = Arrangement.Center,
                            ) {
                                Icon(Icons.Default.Notifications, null, modifier = Modifier.size(48.dp))
                                Spacer(Modifier.height(8.dp))
                                Text("No notifications yet")
                            }
                        }
                    }
                } else LazyColumn(Modifier.fillMaxSize()) {
                    items(entries, key = { it.key }) { entry ->
                        val notif = entry.newest
                        val openPost = {
                            notif.deepLink?.let { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(it))) }
                            Unit
                        }
                        if (entry.isGroup) GroupedNotificationRow(
                            entry,
                            expanded = entry.key in expandedRows,
                            onToggleMore = {
                                expandedRows = if (entry.key in expandedRows) expandedRows - entry.key else expandedRows + entry.key
                            },
                            onOpenPerson = ::openPerson,
                            onClick = openPost,
                        ) else NotificationRow(
                            notif,
                            loadingDetails = notif.uri in loadingDetails,
                            detailsUnavailable = notif.uri in detailsUnavailable,
                            detailsBusy = notif.uri in detailsBusy,
                            onLoadDetails = { onLoadDetails(notif) },
                            expanded = (notif.uri + notif.createdAt) in expandedRows,
                            details = rowDetails[notif.uri],
                            loadingMore = notif.uri in loadingMore,
                            onToggleMore = { toggleMore(notif) },
                            onOpenMedia = openPost,
                            threadFollowed = ThreadFollows.isFollowed(notif, follows, followsLoaded),
                            threadBusy = ThreadFollows.key(notif, follows)?.let { it in threadBusy } ?: false,
                            onToggleThread = { toggleThread(notif) },
                            onClick = openPost,
                        )
                        HorizontalDivider(modifier = Modifier.padding(start = 72.dp))
                    }
                }
            }
        }
    }

    /**
     * Opens someone in a grouped row: their profile. A follow's own link is
     * already the follower; Bluesky people open on Bluesky; elsewhere, what
     * they did, in its app.
     */
    private fun openPerson(notif: CourierNotification) {
        val link = if (notif.type == NotificationType.FOLLOW || notif.type == NotificationType.SUBSCRIPTION ||
            !notif.collection.startsWith("app.bsky.")
        ) notif.deepLink
        else "https://bsky.app/profile/" + (notif.fromHandle?.takeIf { it.isNotEmpty() } ?: notif.fromDid)
        link?.let { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(it))) }
    }

    @OptIn(androidx.compose.foundation.ExperimentalFoundationApi::class)
    @Composable
    fun NotificationRow(
        notification: CourierNotification,
        loadingDetails: Boolean = false,
        detailsUnavailable: Boolean = false,
        detailsBusy: Boolean = false,
        onLoadDetails: () -> Unit = {},
        expanded: Boolean = false,
        details: NotificationDetails? = null,
        loadingMore: Boolean = false,
        onToggleMore: () -> Unit = {},
        onOpenMedia: () -> Unit = {},
        /** null: not a Bluesky conversation. Otherwise whether its thread is followed. */
        threadFollowed: Boolean? = null,
        threadBusy: Boolean = false,
        onToggleThread: () -> Unit = {},
        onClick: () -> Unit,
    ) {
        // The details have come for an open row.
        val showingDetails = expanded && details != null
        // The side the preview line stands for: their words, or else what
        // they reacted to (yours); the context line stands for yours under theirs.
        val primary = details?.theirs ?: details?.subject
        val secondary = if (details?.theirs != null) details.subject else null
        val bothHaveMedia = primary?.items.orEmpty().isNotEmpty() && secondary?.items.orEmpty().isNotEmpty()
        val previewText = primary?.text?.takeIf { showingDetails && it.isNotBlank() }
            ?: notification.subjectText?.takeIf { it.isNotBlank() }
        val contextLine = secondary?.text?.takeIf { showingDetails && it.isNotBlank() }
            ?: notification.contextText?.takeIf { it.isNotBlank() }
        val picture = notification.image?.takeIf { it.isNotEmpty() }
        // Room kept beside the lines for the thumbnail, open or not, so
        // opening the row rewraps nothing.
        val thumbInset = if (picture != null) 60.dp else 0.dp
        var menuOpen by remember { mutableStateOf(false) }
        Box {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .combinedClickable(
                    onClick = onClick,
                    onLongClickLabel = threadFollowed?.let { if (it) "Silence thread" else "Follow thread" },
                    onLongClick = if (threadFollowed != null) ({ menuOpen = true }) else null,
                )
                .padding(horizontal = RowPaddingH, vertical = RowPaddingV),
            verticalAlignment = Alignment.Top,
        ) {
            AppIcon(notification)

            Spacer(Modifier.width(12.dp))

            Column(modifier = Modifier.weight(1f).animateContentSize()) {
                // Icon + bold name + secondary action text — all inline like iOS
                Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.padding(end = thumbInset)) {
                    Icon(
                        iconForType(notification.type),
                        contentDescription = null,
                        modifier = Modifier.size(13.dp),
                        tint = colorForType(notification.type),
                    )
                    Spacer(Modifier.width(4.dp))
                    Text(
                        buildAnnotatedString {
                            withStyle(SpanStyle(fontWeight = FontWeight.Bold)) {
                                append(notification.displayName)
                            }
                            withStyle(SpanStyle(color = MaterialTheme.colorScheme.onSurfaceVariant)) {
                                append(" ${notification.actionText}")
                            }
                        },
                        style = MaterialTheme.typography.bodySmall,
                        lineHeight = 18.sp,
                    )
                }
                // The row's own lines stay put when it opens: they only run
                // past one line, and what's new appears under each.
                previewText?.let {
                    Spacer(Modifier.height(2.dp))
                    Text(
                        it,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary,
                        maxLines = if (expanded) Int.MAX_VALUE else 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.padding(end = thumbInset),
                    )
                }
                if (showingDetails && primary != null) {
                    SideMedia(primary, if (bothHaveMedia) "Theirs" else null, picture, onOpenMedia)
                }
                // What their words answered, marked as such (as in the push).
                contextLine?.let {
                    Text(
                        "↳ $it",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        maxLines = if (expanded) Int.MAX_VALUE else 1,
                        overflow = TextOverflow.Ellipsis,
                        modifier = Modifier.padding(end = thumbInset),
                    )
                }
                if (showingDetails && details != null) {
                    secondary?.let { SideMedia(it, if (bothHaveMedia) "Yours" else null, picture, onOpenMedia) }
                    details.profile?.let { ProfileDetails(it) }
                    if (details.partlyMissing) {
                        Text(
                            "Some of this couldn't load. Try again later.",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    if (threadFollowed != null) {
                        TextButton(
                            onClick = onToggleThread,
                            enabled = !threadBusy,
                            contentPadding = PaddingValues(horizontal = 0.dp, vertical = 0.dp),
                            modifier = Modifier.heightIn(min = 36.dp),
                        ) {
                            if (threadBusy) {
                                CircularProgressIndicator(Modifier.size(14.dp), strokeWidth = 1.5.dp)
                            } else {
                                Icon(
                                    if (threadFollowed) Icons.Default.NotificationsOff else Icons.Default.Forum,
                                    null,
                                    modifier = Modifier.size(16.dp),
                                )
                            }
                            Spacer(Modifier.width(6.dp))
                            Text(
                                if (threadFollowed) "Silence thread" else "Follow thread",
                                style = MaterialTheme.typography.labelMedium,
                            )
                        }
                    }
                }
                if (notification.missed == true) {
                    Text(
                        "While Courier wasn't listening",
                        style = MaterialTheme.typography.labelSmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                // A service was down when this arrived: offer to fetch
                // what's missing (the server also retries on its own).
                if (notification.isIncomplete) {
                    TextButton(
                        onClick = onLoadDetails,
                        enabled = !loadingDetails,
                        contentPadding = PaddingValues(horizontal = 0.dp, vertical = 0.dp),
                        modifier = Modifier.height(28.dp),
                    ) {
                        Text(
                            if (loadingDetails) "Loading details…" else "Load details",
                            style = MaterialTheme.typography.labelMedium,
                        )
                    }
                    if (detailsBusy && !loadingDetails) {
                        Text(
                            "Too many requests. Try again in a minute.",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    } else if (detailsUnavailable && !loadingDetails) {
                        Text(
                            "Still unavailable. Try again later.",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                }
                // Its own wide target: expanding never opens the post.
                if (notification.type != NotificationType.FOLLOW) {
                    Row(
                        Modifier
                            .fillMaxWidth()
                            .heightIn(min = 48.dp)
                            .clickable(onClickLabel = if (expanded) "Show less" else "See more", onClick = onToggleMore),
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        Text(
                            if (expanded) "show less" else "see more",
                            style = MaterialTheme.typography.labelMedium,
                            fontWeight = FontWeight.SemiBold,
                            color = MaterialTheme.colorScheme.primary,
                        )
                        Icon(
                            if (expanded) Icons.Default.KeyboardArrowUp else Icons.Default.KeyboardArrowDown,
                            null,
                            tint = MaterialTheme.colorScheme.primary,
                            modifier = Modifier.size(18.dp),
                        )
                        if (loadingMore) {
                            Spacer(Modifier.width(6.dp))
                            CircularProgressIndicator(Modifier.size(12.dp), strokeWidth = 1.5.dp)
                        }
                    }
                }
            }
        }
        // A picture standing for it (a status's bufo), over the room the
        // lines beside it leave in both states; it fades when the row opens,
        // for the sticker below.
        if (picture != null) {
            val alpha by animateFloatAsState(if (showingDetails) 0f else 1f, label = "thumb")
            AnimatedPicture(
                picture,
                Modifier
                    .align(Alignment.TopEnd)
                    // At the row's own padding: level with its first line.
                    .padding(top = RowPaddingV, end = RowPaddingH)
                    .size(48.dp)
                    .graphicsLayer { this.alpha = alpha }
                    .clip(RoundedCornerShape(8.dp)),
            )
        }
        // Press and hold: follow or silence the conversation.
        DropdownMenu(expanded = menuOpen, onDismissRequest = { menuOpen = false }) {
            if (threadFollowed != null) {
                DropdownMenuItem(
                    text = { Text(if (threadFollowed) "Silence thread" else "Follow thread") },
                    leadingIcon = {
                        Icon(if (threadFollowed) Icons.Default.NotificationsOff else Icons.Default.Forum, null)
                    },
                    onClick = {
                        menuOpen = false
                        onToggleThread()
                    },
                )
            }
        }
        }
    }

    // ── Preferences ───────────────────────────────────────────────────────────

    /**
     * Some apps keep their data private, so Courier can't see their activity
     * on the network. Connecting one lets it send its notifications to Courier
     * instead. Courier only gets permission to receive them, not to read the
     * account's data.
     */
    @Composable
    fun ConnectedAppsSettings() {
        var apps by remember { mutableStateOf<List<ConnectableApp>?>(null) }
        var busy by remember { mutableStateOf<String?>(null) }
        var error by remember { mutableStateOf<String?>(null) }
        val result by connectResult.collectAsState()
        val resumed by resumes.collectAsState()
        // Not rememberCoroutineScope: this section is a list item that leaves
        // composition when collapsed or scrolled away, which would cancel a
        // connect or disconnect mid-request.
        val scope = lifecycleScope
        val bearer = "Bearer ${authManager.sessionToken}"

        suspend fun reload() {
            runCatching { ApiClient.api.listConnections(bearer) }
                .onSuccess { apps = it; error = null }
                .onFailure { e ->
                    error = when {
                        e.isUnauthorized() -> SESSION_EXPIRED
                        apps == null -> "Couldn't load apps."
                        else -> error
                    }
                }
        }
        // Reload on open, when a connect sign-in comes back, and when the
        // screen returns after the sign-in tab was closed without finishing.
        LaunchedEffect(result, resumed) {
            reload()
            busy = null
        }

        Column(Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 8.dp)) {
            Text(
                "These apps keep their data private, so Courier can only show their " +
                    "notifications if you connect them. Courier gets permission to receive " +
                    "notifications only, not to read your messages.",
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.height(8.dp))
            error?.let {
                Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
            val list = apps
            if (list == null && error == null) {
                CircularProgressIndicator(Modifier.size(20.dp).padding(2.dp), strokeWidth = 2.dp)
            }
            list?.forEach { app ->
                Row(
                    Modifier.fillMaxWidth().padding(vertical = 6.dp),
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    AsyncImage(
                        model = app.faviconUrl,
                        contentDescription = null,
                        modifier = Modifier.size(28.dp).clip(RoundedCornerShape(6.dp)),
                        contentScale = ContentScale.Crop,
                    )
                    Spacer(Modifier.width(12.dp))
                    Column(Modifier.weight(1f)) {
                        Text(app.appName, style = MaterialTheme.typography.bodyLarge)
                        Text(
                            if (app.connected) "Connected" else "Not connected",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                    }
                    if (busy == app.app) {
                        CircularProgressIndicator(Modifier.size(20.dp), strokeWidth = 2.dp)
                    } else if (app.connected) {
                        TextButton(onClick = {
                            busy = app.app
                            error = null
                            connectResult.value = null
                            scope.launch {
                                runCatching { ApiClient.api.disconnect(bearer, app.app) }
                                    .onFailure { e ->
                                        error = if (e.isUnauthorized()) SESSION_EXPIRED else "Couldn't disconnect ${app.appName}."
                                    }
                                reload()
                                busy = null
                            }
                        }) { Text("Disconnect") }
                    } else {
                        Button(onClick = {
                            busy = app.app
                            error = null
                            connectResult.value = null
                            scope.launch {
                                runCatching { ApiClient.api.startConnect(bearer, app.app) }
                                    .onSuccess { res ->
                                        // The result returns via social.courier:/connect/callback.
                                        try {
                                            CustomTabsIntent.Builder().build()
                                                .launchUrl(this@MainActivity, Uri.parse(res.authorizationURL))
                                        } catch (_: ActivityNotFoundException) {
                                            error = "No browser is installed to sign in with."
                                            busy = null
                                        }
                                    }
                                    .onFailure { e ->
                                        error = if (e.isUnauthorized()) SESSION_EXPIRED else "Couldn't start connecting ${app.appName}."
                                        busy = null
                                    }
                            }
                        }) { Text("Connect") }
                    }
                }
            }
            result?.takeIf { !it.connected }?.message?.let {
                Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
        }
    }

    /**
     * Lets people without Google Play services (GrapheneOS, LineageOS without
     * GApps, …) receive notifications through a UnifiedPush distributor.
     */
    @Composable
    fun PushDeliverySettings() {
        val status by PushTransport.status.collectAsState()
        val scope = rememberCoroutineScope()
        var busy by remember { mutableStateOf(false) }
        var notice by remember { mutableStateOf<String?>(null) }
        var distributorChoices by remember { mutableStateOf<List<String>>(emptyList()) }
        var pendingVapid by remember { mutableStateOf<String?>(null) }

        LaunchedEffect(Unit) { PushTransport.refreshStatus(this@MainActivity) }

        val useUnifiedPush = status.mode == PushTransport.Mode.UNIFIED_PUSH

        fun finishEnable(vapid: String) {
            PushTransport.enableUnifiedPush(this@MainActivity, vapid).onFailure {
                notice = "The Courier server's UnifiedPush key isn't valid, so UnifiedPush can't be turned on."
            }
            busy = false
        }

        fun startEnable() {
            busy = true
            notice = null
            scope.launch {
                val vapid = PushTransport.fetchVapidKey().getOrElse {
                    notice = "Couldn't reach the Courier server. Try again."
                    busy = false
                    return@launch
                }
                if (vapid == null) {
                    notice = "The Courier server doesn't support UnifiedPush yet."
                    busy = false
                    return@launch
                }
                val installed = UnifiedPush.getDistributors(this@MainActivity)
                if (installed.isEmpty()) {
                    notice = "No UnifiedPush distributor is installed. Install one, such as ntfy or Sunup, then try again."
                    busy = false
                    return@launch
                }
                // Use the system-wide default distributor if there is one.
                UnifiedPush.tryUseCurrentOrDefaultDistributor(this@MainActivity) { ok ->
                    when {
                        ok -> finishEnable(vapid)
                        installed.size == 1 -> {
                            UnifiedPush.saveDistributor(this@MainActivity, installed.first())
                            finishEnable(vapid)
                        }
                        else -> {
                            pendingVapid = vapid
                            distributorChoices = installed
                        }
                    }
                }
            }
        }

        Column(Modifier.fillMaxWidth().padding(horizontal = 8.dp, vertical = 8.dp)) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Column(Modifier.weight(1f)) {
                    Text("Use UnifiedPush", style = MaterialTheme.typography.bodyLarge)
                    Text(
                        "For phones without Google Play services, such as GrapheneOS. " +
                            "Notifications go through a distributor app you choose instead of Google.",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
                Spacer(Modifier.width(12.dp))
                Switch(
                    checked = useUnifiedPush,
                    enabled = !busy,
                    onCheckedChange = { on ->
                        if (on) {
                            startEnable()
                        } else {
                            busy = true
                            notice = null
                            scope.launch {
                                PushTransport.disableUnifiedPush(this@MainActivity)
                                busy = false
                            }
                        }
                    },
                )
            }

            val statusText = when {
                busy -> "Working…"
                !useUnifiedPush -> "Using Google Firebase Cloud Messaging."
                status.error != null -> status.error
                !status.endpointReady -> "Waiting for your distributor…"
                else -> "Delivering through " +
                    (status.distributorLabel ?: "your distributor") + "."
            }
            Spacer(Modifier.height(8.dp))
            Text(
                statusText ?: "",
                style = MaterialTheme.typography.bodySmall,
                color = if (useUnifiedPush && status.error != null) MaterialTheme.colorScheme.error
                    else MaterialTheme.colorScheme.onSurfaceVariant,
            )
            notice?.let {
                Spacer(Modifier.height(4.dp))
                Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.error)
            }
        }

        if (distributorChoices.isNotEmpty()) {
            AlertDialog(
                onDismissRequest = {
                    distributorChoices = emptyList()
                    busy = false
                },
                title = { Text("Choose a distributor") },
                text = {
                    Column {
                        distributorChoices.forEach { pkg ->
                            Text(
                                PushTransport.distributorLabel(this@MainActivity, pkg),
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable {
                                        UnifiedPush.saveDistributor(this@MainActivity, pkg)
                                        distributorChoices = emptyList()
                                        pendingVapid?.let { finishEnable(it) }
                                    }
                                    .padding(vertical = 12.dp),
                            )
                        }
                    }
                },
                confirmButton = {},
                dismissButton = {
                    TextButton(onClick = {
                        distributorChoices = emptyList()
                        busy = false
                    }) { Text("Cancel") }
                },
            )
        }
    }

    /** The sections of Preferences. Only one is open at a time. */
    enum class PrefSection { Appearance, Delivery, Bluesky, Live, Devices, Connected, Blogs, Threads, YourApps, Discover, OtherApps }

    @Composable
    fun PreferencesContent(padding: PaddingValues, onShowStatus: () -> Unit) {
        val status by StatusMonitor.status.collectAsState()
        val unreachable by StatusMonitor.unreachable.collectAsState()
        var yourApps by remember { mutableStateOf(listOf<AppGroup>()) }
        var discoverApps by remember { mutableStateOf(listOf<AppGroup>()) }
        var appPrefs by remember { mutableStateOf(mapOf<String, Boolean>()) }
        // Each kind of Bluesky notification's setting; null until loaded.
        var blueskyPrefs by remember { mutableStateOf<Map<String, String>?>(null) }
        // Whose live streams notify you; null until loaded.
        var liveSettings by remember { mutableStateOf<LiveSettings?>(null) }
        var savingLiveLevel by remember { mutableStateOf(false) }
        var otherApps by remember { mutableStateOf<OtherAppsResponse?>(null) }
        var blogSubs by remember { mutableStateOf(listOf<BlogSub>()) }
        var isLoading by remember { mutableStateOf(true) }
        var isRefreshingBlogs by remember { mutableStateOf(false) }
        var selectedTheme by remember { mutableStateOf(themeManager.theme.value) }
        var open by remember { mutableStateOf<PrefSection?>(null) }
        // Bumped on every app change; saving waits for a pause.
        var appEdits by remember { mutableStateOf(0) }
        // Only the apps changed here are sent (the server keeps the rest),
        // so a list that failed to load can't overwrite what's saved.
        var appChanges by remember { mutableStateOf(mapOf<String, Boolean>()) }
        val follows by ThreadFollows.follows.collectAsState()
        val maxFollows by ThreadFollows.max.collectAsState()
        var devices by remember { mutableStateOf(listOf<DeviceInfo>()) }
        var maxDevices by remember { mutableStateOf(10) }
        var deviceBusy by remember { mutableStateOf(setOf<String>()) }
        var removing by remember { mutableStateOf<DeviceInfo?>(null) }

        val scope = rememberCoroutineScope()

        LaunchedEffect(Unit) {
            val did = authManager.did ?: return@LaunchedEffect
            val bearer = "Bearer ${authManager.sessionToken}"

            runCatching { ApiClient.api.getUserApps(did) }.onSuccess { response ->
                yourApps = response.yourApps
                discoverApps = response.discoverApps ?: emptyList()
                val prefs = runCatching { ApiClient.api.getAppPrefs(bearer) }
                    .onFailure {
                        Toast.makeText(this@MainActivity, "Couldn't load your app settings.", Toast.LENGTH_SHORT).show()
                    }
                    .getOrDefault(emptyMap()).toMutableMap()
                for (group in discoverApps) {
                    for (app in group.apps) {
                        if (app.collectionPrefix !in prefs) prefs[app.collectionPrefix] = false
                    }
                }
                appPrefs = prefs
            }
            otherApps = runCatching { ApiClient.api.getOtherApps(bearer) }.getOrNull()

            blueskyPrefs = runCatching { ApiClient.api.getBlueskyPrefs(bearer) }.getOrNull()
            liveSettings = runCatching { ApiClient.api.getLiveSettings(bearer) }.getOrNull()

            var subs = runCatching { ApiClient.api.getBlogSubs(bearer) }.getOrDefault(emptyList())
            if (subs.isEmpty()) {
                subs = runCatching { ApiClient.api.refreshBlogSubs(bearer) }.getOrDefault(emptyList())
            }
            blogSubs = subs
            ThreadFollows.load(authManager.sessionToken)
            runCatching { ApiClient.api.listDevices(bearer) }.onSuccess {
                devices = it.list
                maxDevices = it.limit
            }

            isLoading = false
        }

        // App toggles and additions save themselves, as on iOS.
        LaunchedEffect(appEdits) {
            if (appEdits == 0) return@LaunchedEffect
            kotlinx.coroutines.delay(600)
            val token = authManager.sessionToken ?: return@LaunchedEffect
            val sending = appChanges
            if (sending.isEmpty()) return@LaunchedEffect
            runCatching { ApiClient.api.setAppPrefs("Bearer $token", sending) }.onSuccess {
                // Keep anything changed while this was on its way.
                appChanges = appChanges.filter { (k, v) -> sending[k] != v }
            }.onFailure {
                Toast.makeText(this@MainActivity, "Couldn't save. Check your connection.", Toast.LENGTH_SHORT).show()
            }
        }

        if (isLoading) {
            OrbitLoader(
                did = authManager.did,
                label = "Loading preferences",
                modifier = Modifier.padding(padding),
            )
            return
        }

        // Shows the level picked and saves it. One save runs at a time, and
        // it goes on until what's shown is what's saved, so quick changes
        // can't land out of order. Leaving Preferences doesn't stop it.
        fun pickLiveLevel(level: String) {
            val before = liveSettings?.level ?: return
            val token = authManager.sessionToken ?: return
            liveSettings = liveSettings?.copy(level = level, quietFollows = emptyList())
            if (savingLiveLevel) return
            savingLiveLevel = true
            lifecycleScope.launch {
                try {
                    var saved = before
                    while (true) {
                        val sending = liveSettings?.level ?: return@launch
                        val result = runCatching { ApiClient.api.setLiveLevel("Bearer $token", LiveLevelRequest(sending)) }
                            .rethrowCancellation()
                        if (result.isSuccess) saved = sending
                        // What the server has, failed or not (its answer may
                        // be what was lost); and who asked for no
                        // notifications depends on the level.
                        val fresh = runCatching { ApiClient.api.getLiveSettings("Bearer $token") }
                            .rethrowCancellation().getOrNull()
                        if (liveSettings?.level != sending) continue // changed meanwhile
                        val now = fresh?.level ?: saved
                        liveSettings = liveSettings?.copy(level = now, quietFollows = fresh?.quietFollows.orEmpty())
                        if (result.isFailure && now != sending) {
                            Toast.makeText(this@MainActivity, "Couldn't save. Check your connection.", Toast.LENGTH_SHORT).show()
                        }
                        return@launch
                    }
                } finally {
                    savingLiveLevel = false
                }
            }
        }

        fun toggle(section: PrefSection) {
            open = if (open == section) null else section
        }

        removing?.let { device ->
            AlertDialog(
                onDismissRequest = { removing = null },
                title = { Text("Remove ${device.displayName}?") },
                text = { Text("It stops getting notifications and is signed out of this account.") },
                confirmButton = {
                    TextButton(onClick = {
                        removing = null
                        scope.launch {
                            deviceBusy = deviceBusy + device.id
                            val token = authManager.sessionToken
                            val result = runCatching { ApiClient.api.removeDevice("Bearer $token", device.id) }
                            deviceBusy = deviceBusy - device.id
                            // Leaving the screen isn't a failure: say nothing.
                            if (result.exceptionOrNull() is kotlinx.coroutines.CancellationException) return@launch
                            val gone = result.isSuccess ||
                                (result.exceptionOrNull() as? retrofit2.HttpException)?.code() == 404
                            if (gone) devices = devices.filter { it.id != device.id }
                            else Toast.makeText(this@MainActivity, "Couldn't remove it. Try again.", Toast.LENGTH_SHORT).show()
                        }
                    }) { Text("Remove", color = MaterialTheme.colorScheme.error) }
                },
                dismissButton = { TextButton(onClick = { removing = null }) { Text("Cancel") } },
            )
        }

        LazyColumn(
            // Above the keyboard too (it covers the tab bar, which padding
            // already leaves room for).
            modifier = Modifier.padding(padding).consumeWindowInsets(padding).imePadding(),
            contentPadding = PaddingValues(horizontal = 16.dp, vertical = 12.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item { AccountCard() }

            item { PrefCard { StatusRow(status, unreachable, onClick = onShowStatus) } }

            item {
                PrefCard {
                    SectionHeader("Appearance", Icons.Default.Palette, Color(0xFF5E5CE6), open == PrefSection.Appearance) {
                        toggle(PrefSection.Appearance)
                    }
                    if (open == PrefSection.Appearance) {
                        SingleChoiceSegmentedButtonRow(
                            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 12.dp),
                        ) {
                            AppTheme.entries.forEachIndexed { index, theme ->
                                SegmentedButton(
                                    selected = selectedTheme == theme,
                                    onClick = {
                                        selectedTheme = theme
                                        themeManager.setTheme(theme)
                                    },
                                    shape = SegmentedButtonDefaults.itemShape(index, AppTheme.entries.size),
                                ) { Text(theme.name) }
                            }
                        }
                    }
                }
            }

            item {
                PrefCard {
                    SectionHeader("Push Delivery", Icons.Default.Notifications, Color(0xFFFF2D55), open == PrefSection.Delivery) {
                        toggle(PrefSection.Delivery)
                    }
                    if (open == PrefSection.Delivery) {
                        Box(Modifier.padding(horizontal = 8.dp)) { PushDeliverySettings() }
                    }
                }
            }

            blueskyPrefs?.let { prefs ->
                item {
                    PrefCard {
                        SectionHeader("Bluesky", Icons.Default.ChatBubble, Color(0xFF0085FF), open == PrefSection.Bluesky) {
                            toggle(PrefSection.Bluesky)
                        }
                        if (open == PrefSection.Bluesky) {
                            // The kinds the server gives: likes and reposts of
                            // your reposts only once Bluesky is connected.
                            BLUESKY_KINDS.filter { it.first in prefs }.forEach { (key, title) ->
                                LevelRow(title, prefs[key] ?: "all", BLUESKY_LEVELS) { level ->
                                    val before = blueskyPrefs?.get(key)
                                    blueskyPrefs = blueskyPrefs.orEmpty() + (key to level)
                                    // Not scope: leaving Preferences would stop the
                                    // save, and read as a failed one.
                                    lifecycleScope.launch {
                                        val token = authManager.sessionToken ?: return@launch
                                        runCatching { ApiClient.api.setBlueskyPrefs("Bearer $token", mapOf(key to level)) }
                                            .rethrowCancellation()
                                            .onFailure {
                                                // Not saved: show what is, unless a
                                                // later change replaced it.
                                                blueskyPrefs = blueskyPrefs?.let { cur ->
                                                    when {
                                                        cur[key] != level -> cur
                                                        before == null -> cur - key
                                                        else -> cur + (key to before)
                                                    }
                                                }
                                                Toast.makeText(this@MainActivity, "Couldn't save. Check your connection.", Toast.LENGTH_SHORT).show()
                                            }
                                    }
                                }
                            }
                            Text(
                                "Who each kind of Bluesky notification comes from. Off stops its pushes and keeps it out of your inbox.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
                            )
                        }
                    }
                }
            }

            liveSettings?.let { live ->
                item {
                    PrefCard {
                        SectionHeader(
                            "Live Streams", Icons.Default.Sensors, Color(0xFFE53935),
                            open == PrefSection.Live, count = live.people.size,
                        ) { toggle(PrefSection.Live) }
                        if (open == PrefSection.Live) {
                            LevelRow("People who go live", live.level, LIVE_LEVELS, ::pickLiveLevel)
                            LiveStreamsPeople(
                                live,
                                me = authManager.did,
                                bearer = { "Bearer ${authManager.sessionToken}" },
                                requests = lifecycleScope,
                                update = { change -> liveSettings = liveSettings?.let(change) },
                            )
                            Text(
                                "Tells you when someone goes live on Stream.place. People you add notify you whatever you pick above. Streamers can ask for no notifications, and Courier respects that.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
                            )
                        }
                    }
                }
            }

            item {
                PrefCard {
                    SectionHeader(
                        "Your Devices", Icons.Default.Devices, Color(0xFF007AFF),
                        open == PrefSection.Devices, count = devices.size,
                    ) { toggle(PrefSection.Devices) }
                    if (open == PrefSection.Devices) {
                        devices.forEach { device ->
                            RowDivider()
                            DeviceRow(
                                device,
                                busy = device.id in deviceBusy,
                                onTest = {
                                    scope.launch {
                                        deviceBusy = deviceBusy + device.id
                                        val (_, message) = StatusMonitor.sendTest(
                                            authManager.sessionToken, if (device.current) null else device.id,
                                        )
                                        deviceBusy = deviceBusy - device.id
                                        Toast.makeText(this@MainActivity, message, Toast.LENGTH_LONG).show()
                                    }
                                },
                                onRemove = { removing = device },
                            )
                        }
                        RowDivider()
                        Text(
                            "Notifications go to every device you're signed in on, up to $maxDevices. Removing one signs it out.",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
                        )
                    }
                }
            }

            item {
                PrefCard {
                    SectionHeader("Connected Apps", Icons.Default.Link, Color(0xFF30B0C7), open == PrefSection.Connected) {
                        toggle(PrefSection.Connected)
                    }
                    if (open == PrefSection.Connected) {
                        Box(Modifier.padding(horizontal = 8.dp)) { ConnectedAppsSettings() }
                    }
                }
            }

            item {
                PrefCard {
                    SectionHeader(
                        "Blog Subscriptions", Icons.Default.Article, Color(0xFFFF9500),
                        open == PrefSection.Blogs, count = blogSubs.size,
                    ) { toggle(PrefSection.Blogs) }
                    if (open == PrefSection.Blogs) {
                        if (blogSubs.isEmpty()) {
                            Text(
                                "No blog subscriptions found. Follow publications on Bluesky and tap Refresh.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
                            )
                        }
                        blogSubs.forEach { sub ->
                            RowDivider()
                            BlogSubRow(
                                sub = sub,
                                onToggle = { enabled ->
                                    blogSubs = blogSubs.map {
                                        if (it.publicationUri == sub.publicationUri) it.copy(enabled = enabled) else it
                                    }
                                    scope.launch {
                                        runCatching {
                                            authManager.sessionToken?.let { token ->
                                                ApiClient.api.setBlogPref("Bearer $token", BlogPrefRequest(sub.publicationUri, enabled))
                                            }
                                        }
                                    }
                                },
                                onTap = {
                                    sub.webUrl?.let { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(it))) }
                                },
                            )
                        }
                        RowDivider()
                        TextButton(
                            onClick = {
                                scope.launch {
                                    isRefreshingBlogs = true
                                    val bearer = "Bearer ${authManager.sessionToken}"
                                    blogSubs = runCatching { ApiClient.api.refreshBlogSubs(bearer) }.getOrDefault(blogSubs)
                                    isRefreshingBlogs = false
                                }
                            },
                            enabled = !isRefreshingBlogs,
                            modifier = Modifier.padding(horizontal = 8.dp),
                        ) {
                            Icon(Icons.Default.Refresh, null, modifier = Modifier.size(18.dp))
                            Spacer(Modifier.width(6.dp))
                            Text(
                                when {
                                    isRefreshingBlogs -> "Refreshing…"
                                    blogSubs.isEmpty() -> "Discover Subscriptions"
                                    else -> "Refresh"
                                }
                            )
                        }
                    }
                }
            }

            item {
                PrefCard {
                    SectionHeader(
                        "Threads You Follow", Icons.Default.Forum, Color(0xFF30B0C7),
                        open == PrefSection.Threads, count = follows.size,
                    ) { toggle(PrefSection.Threads) }
                    if (open == PrefSection.Threads) {
                        if (follows.isEmpty()) {
                            Text(
                                "Follow a Bluesky conversation from your inbox: press and hold a reply, mention or quote. Replies under it will notify you.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(horizontal = 16.dp, vertical = 8.dp),
                            )
                        }
                        follows.forEach { follow ->
                            RowDivider()
                            ThreadFollowRow(
                                follow,
                                onTap = {
                                    startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(NotificationPoster.deepLinkFromURI(follow.root))))
                                },
                                onSilence = {
                                    scope.launch {
                                        ThreadFollows.silence(follow.root, authManager.sessionToken)?.let {
                                            Toast.makeText(this@MainActivity, it, Toast.LENGTH_LONG).show()
                                        }
                                    }
                                },
                            )
                        }
                        RowDivider()
                        Text(
                            "${follows.size} of $maxFollows. A thread with no new replies under your post for 14 days is unfollowed on its own.",
                            style = MaterialTheme.typography.labelSmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
                        )
                    }
                }
            }

            if (yourApps.isNotEmpty()) {
                item {
                    PrefCard {
                        SectionHeader(
                            "Apps You're On", Icons.Default.Apps, Color(0xFF007AFF),
                            open == PrefSection.YourApps, count = yourApps.sumOf { it.apps.size },
                        ) { toggle(PrefSection.YourApps) }
                        if (open == PrefSection.YourApps) {
                            yourApps.forEach { group ->
                                CategoryLabel(group.category)
                                group.apps.forEach { app ->
                                    AppToggleRow(
                                        app = app,
                                        isEnabled = appPrefs[app.collectionPrefix] ?: true,
                                        onToggle = {
                                            appPrefs = appPrefs + (app.collectionPrefix to it)
                                            appChanges = appChanges + (app.collectionPrefix to it)
                                            appEdits++
                                        },
                                        onTap = { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(app.appUrl))) },
                                    )
                                    if (app != group.apps.last()) RowDivider(start = 64.dp)
                                }
                            }
                            Spacer(Modifier.height(8.dp))
                        }
                    }
                }
            }

            if (discoverApps.isNotEmpty()) {
                item {
                    PrefCard {
                        SectionHeader(
                            "Apps You Could Be On", Icons.Default.AutoAwesome, Color(0xFF34C759),
                            open == PrefSection.Discover, count = discoverApps.sumOf { it.apps.size },
                        ) { toggle(PrefSection.Discover) }
                        if (open == PrefSection.Discover) {
                            discoverApps.forEach { group ->
                                CategoryLabel(group.category)
                                group.apps.forEach { app ->
                                    AppAddRow(
                                        app = app,
                                        onAdd = {
                                            appPrefs = appPrefs + (app.collectionPrefix to true)
                                            // Pinned, it stays in "Apps You're On" (the server
                                            // lists only apps you have records in, and pins);
                                            // pinning also switches it on.
                                            scope.launch {
                                                val token = authManager.sessionToken ?: return@launch
                                                runCatching {
                                                    ApiClient.api.pinApp("Bearer $token", mapOf("collectionPrefix" to app.collectionPrefix))
                                                }.onFailure {
                                                    Toast.makeText(this@MainActivity, "Couldn't add ${app.appName}. Check your connection.", Toast.LENGTH_SHORT).show()
                                                }
                                            }
                                            val existingIdx = yourApps.indexOfFirst { it.category == app.category }
                                            yourApps = if (existingIdx >= 0) {
                                                yourApps.toMutableList().apply {
                                                    set(existingIdx, AppGroup(app.category, get(existingIdx).apps + app))
                                                }
                                            } else {
                                                yourApps + AppGroup(app.category, listOf(app))
                                            }
                                            discoverApps = discoverApps.map { g ->
                                                AppGroup(g.category, g.apps.filter { it.collectionPrefix != app.collectionPrefix })
                                            }.filter { it.apps.isNotEmpty() }
                                        },
                                        onTap = { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(app.appUrl))) },
                                    )
                                    if (app != group.apps.last()) RowDivider(start = 64.dp)
                                }
                            }
                            Spacer(Modifier.height(8.dp))
                        }
                    }
                }
            }

            otherApps?.let { other ->
                item {
                    // Apps outside the catalog: one switch for them all, then
                    // each one that has notified you.
                    val allOn = appPrefs[other.key] ?: other.enabled
                    fun set(key: String, on: Boolean) {
                        appPrefs = appPrefs + (key to on)
                        appChanges = appChanges + (key to on)
                        appEdits++
                    }
                    PrefCard {
                        SectionHeader(
                            "Other Apps", Icons.Default.Extension, Color(0xFF8E8E93),
                            open == PrefSection.OtherApps, count = other.apps.size,
                        ) { toggle(PrefSection.OtherApps) }
                        if (open == PrefSection.OtherApps) {
                            Row(
                                modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                Column(modifier = Modifier.weight(1f)) {
                                    Text("Apps not in Courier's list", style = MaterialTheme.typography.bodyLarge)
                                    Text(
                                        "The apps above keep their own switches.",
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                                Spacer(Modifier.width(8.dp))
                                Switch(
                                    checked = allOn,
                                    onCheckedChange = { set(other.key, it) },
                                    modifier = Modifier.semantics { contentDescription = "Apps not in Courier's list" },
                                )
                            }
                            other.apps.forEach { app ->
                                RowDivider(start = 16.dp)
                                Row(
                                    modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
                                    verticalAlignment = Alignment.CenterVertically,
                                ) {
                                    Column(modifier = Modifier.weight(1f)) {
                                        Text(app.namespace, style = MaterialTheme.typography.bodyLarge, fontFamily = FontFamily.Monospace, maxLines = 1)
                                        Text(
                                            "Last notified you " + android.text.format.DateUtils.getRelativeTimeSpanString(
                                                app.lastSeen * 1000, System.currentTimeMillis(), android.text.format.DateUtils.MINUTE_IN_MILLIS,
                                            ),
                                            style = MaterialTheme.typography.bodySmall,
                                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                                        )
                                    }
                                    Spacer(Modifier.width(8.dp))
                                    Switch(
                                        checked = appPrefs[app.namespace] ?: allOn,
                                        onCheckedChange = { set(app.namespace, it) },
                                        modifier = Modifier.semantics { contentDescription = "Notifications from ${app.namespace}" },
                                    )
                                }
                            }
                            Text(
                                if (other.apps.isEmpty()) "Apps outside Courier's list show here once they notify you, each with its own switch."
                                else "Each app's own switch wins over the one for them all.",
                                style = MaterialTheme.typography.bodySmall,
                                color = MaterialTheme.colorScheme.onSurfaceVariant,
                                modifier = Modifier.padding(horizontal = 16.dp, vertical = 10.dp),
                            )
                        }
                    }
                }
            }

            item { Spacer(Modifier.height(8.dp)) }
        }
    }

    /** Which account these settings belong to. */
    @Composable
    fun AccountCard() {
        val handle = authManager.handle ?: authManager.did ?: ""
        PrefCard {
            Row(
                Modifier.fillMaxWidth().padding(16.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                AccountAvatar(did = authManager.did, size = 44.dp)
                Spacer(Modifier.width(12.dp))
                Column {
                    Text("@$handle", style = MaterialTheme.typography.titleMedium, maxLines = 1)
                    Text(
                        if (authManager.accounts.size > 1) "Settings for this account. Switch accounts at the top right."
                        else "Settings for this account",
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }

    @Composable
    fun PrefCard(content: @Composable ColumnScope.() -> Unit) {
        Surface(
            shape = RoundedCornerShape(16.dp),
            color = MaterialTheme.colorScheme.surfaceContainerHigh,
            modifier = Modifier.fillMaxWidth().animateContentSize(),
        ) {
            Column(content = content)
        }
    }

    /** The tappable first row of a card. Opening one section closes the open one. */
    @Composable
    fun SectionHeader(
        title: String,
        icon: ImageVector,
        tint: Color,
        expanded: Boolean,
        count: Int = 0,
        onToggle: () -> Unit,
    ) {
        val rotation by androidx.compose.animation.core.animateFloatAsState(
            if (expanded) 90f else 0f, label = "chevron",
        )
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .clickable(onClick = onToggle)
                .padding(horizontal = 16.dp, vertical = 12.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Box(
                Modifier.size(30.dp).clip(RoundedCornerShape(7.dp)).background(tint),
                contentAlignment = Alignment.Center,
            ) {
                Icon(icon, null, tint = Color.White, modifier = Modifier.size(18.dp))
            }
            Spacer(Modifier.width(12.dp))
            Text(
                title,
                style = MaterialTheme.typography.titleMedium.copy(fontWeight = FontWeight.SemiBold),
                modifier = Modifier.weight(1f),
            )
            if (count > 0) {
                Text(
                    "$count",
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Spacer(Modifier.width(8.dp))
            }
            Icon(
                Icons.Default.KeyboardArrowRight,
                contentDescription = if (expanded) "Collapse" else "Expand",
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.graphicsLayer { rotationZ = rotation },
            )
        }
    }

    @Composable
    fun CategoryLabel(category: String) {
        Text(
            category.uppercase(),
            style = MaterialTheme.typography.labelMedium.copy(letterSpacing = 0.6.sp, fontWeight = FontWeight.SemiBold),
            color = MaterialTheme.colorScheme.onSurfaceVariant,
            modifier = Modifier.padding(start = 16.dp, end = 16.dp, top = 14.dp, bottom = 4.dp),
        )
    }

    @Composable
    fun RowDivider(start: androidx.compose.ui.unit.Dp = 16.dp) {
        HorizontalDivider(
            modifier = Modifier.padding(start = start),
            color = MaterialTheme.colorScheme.outlineVariant.copy(alpha = 0.5f),
        )
    }

    @Composable
    fun DeviceRow(device: DeviceInfo, busy: Boolean, onTest: () -> Unit, onRemove: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(start = 16.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Icon(
                if (device.platform == "ios") Icons.Default.PhoneIphone else Icons.Default.PhoneAndroid,
                null,
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
            )
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(device.displayName, style = MaterialTheme.typography.bodyLarge, maxLines = 1, overflow = TextOverflow.Ellipsis)
                    if (device.current) {
                        Spacer(Modifier.width(6.dp))
                        Text(
                            "This device",
                            style = MaterialTheme.typography.labelSmall,
                            fontWeight = FontWeight.SemiBold,
                            color = MaterialTheme.colorScheme.primary,
                        )
                    }
                }
                Text(
                    if (device.canPush) "Active " + android.text.format.DateUtils.getRelativeTimeSpanString(
                        device.lastActive * 1000, System.currentTimeMillis(), android.text.format.DateUtils.MINUTE_IN_MILLIS,
                    ) else "Notifications off",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (busy) {
                CircularProgressIndicator(Modifier.size(18.dp).padding(end = 4.dp), strokeWidth = 2.dp)
            } else {
                if (device.canPush) TextButton(onClick = onTest) { Text("Test") }
                if (!device.current) {
                    IconButton(onClick = onRemove) {
                        Icon(Icons.Default.Delete, contentDescription = "Remove ${device.displayName}")
                    }
                }
            }
        }
    }

    @Composable
    fun ThreadFollowRow(follow: ThreadFollow, onTap: () -> Unit, onSilence: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(start = 16.dp, end = 4.dp, top = 6.dp, bottom = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap).padding(vertical = 4.dp)) {
                Text(
                    follow.title?.takeIf { it.isNotBlank() } ?: "A thread on Bluesky",
                    style = MaterialTheme.typography.bodyLarge,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
                follow.lastActivityInstant?.let {
                    Text(
                        "Last reply " + android.text.format.DateUtils.getRelativeTimeSpanString(
                            it.toEpochMilli(), System.currentTimeMillis(), android.text.format.DateUtils.MINUTE_IN_MILLIS,
                        ),
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
            IconButton(onClick = onSilence) {
                Icon(Icons.Default.NotificationsOff, contentDescription = "Silence thread")
            }
        }
    }

    @Composable
    fun BlogSubRow(sub: BlogSub, onToggle: (Boolean) -> Unit, onTap: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (!sub.iconUrl.isNullOrEmpty()) {
                AsyncImage(
                    model = sub.iconUrl,
                    contentDescription = null,
                    modifier = Modifier.size(36.dp).clip(RoundedCornerShape(8.dp)),
                    contentScale = ContentScale.Crop,
                )
            } else {
                InitialTile(sub.blogName)
            }
            Spacer(Modifier.width(12.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(sub.blogName.ifEmpty { "Untitled Blog" }, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
                Text(
                    sub.platform.replaceFirstChar { it.uppercase() },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            Switch(checked = sub.enabled, onCheckedChange = onToggle)
        }
    }

    /** A kind of notification and who it comes from, picked from a menu of [levels]. */
    @Composable
    fun LevelRow(title: String, level: String, levels: List<Pair<String, String>>, onPick: (String) -> Unit) {
        var menuOpen by remember { mutableStateOf(false) }
        Box {
            Row(
                modifier = Modifier.fillMaxWidth().clickable { menuOpen = true }
                    .padding(horizontal = 16.dp, vertical = 12.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(title, style = MaterialTheme.typography.bodyLarge, modifier = Modifier.weight(1f))
                Text(
                    (levels.firstOrNull { it.first == level } ?: levels.first()).second,
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.primary,
                )
                Icon(Icons.Default.KeyboardArrowDown, contentDescription = null, tint = MaterialTheme.colorScheme.primary)
            }
            DropdownMenu(expanded = menuOpen, onDismissRequest = { menuOpen = false }) {
                levels.forEach { (value, label) ->
                    DropdownMenuItem(
                        text = { Text(label) },
                        onClick = { menuOpen = false; if (value != level) onPick(value) },
                        trailingIcon = if (value == level) {
                            { Icon(Icons.Default.Check, contentDescription = "Selected") }
                        } else null,
                    )
                }
            }
        }
    }

    @Composable
    fun AppToggleRow(app: AppInfo, isEnabled: Boolean, onToggle: (Boolean) -> Unit, onTap: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            AppIcon(app)
            Spacer(Modifier.width(12.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(app.appName, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
                app.description?.takeIf { it.isNotEmpty() }?.let {
                    Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1)
                }
            }
            Spacer(Modifier.width(8.dp))
            Switch(checked = isEnabled, onCheckedChange = onToggle)
        }
    }

    @Composable
    fun AppAddRow(app: AppInfo, onAdd: () -> Unit, onTap: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            AppIcon(app)
            Spacer(Modifier.width(12.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(app.appName, style = MaterialTheme.typography.bodyLarge, maxLines = 1)
                app.description?.takeIf { it.isNotEmpty() }?.let {
                    Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1)
                }
            }
            Spacer(Modifier.width(8.dp))
            FilledTonalButton(
                onClick = onAdd,
                contentPadding = PaddingValues(horizontal = 14.dp, vertical = 0.dp),
                modifier = Modifier.height(32.dp).semantics { contentDescription = "Add ${app.appName}" },
            ) { Text("Add") }
        }
    }

    @Composable
    fun AppIcon(app: AppInfo) {
        if (!app.faviconUrl.isNullOrEmpty()) {
            AsyncImage(
                model = app.faviconUrl,
                contentDescription = null,
                modifier = Modifier.size(36.dp).clip(RoundedCornerShape(8.dp)),
                contentScale = ContentScale.Crop,
            )
        } else {
            InitialTile(app.appName)
        }
    }

    @Composable
    fun InitialTile(name: String) {
        Surface(
            modifier = Modifier.size(36.dp),
            shape = RoundedCornerShape(8.dp),
            color = MaterialTheme.colorScheme.surfaceVariant,
        ) {
            Box(contentAlignment = Alignment.Center) {
                Text(name.take(1).uppercase(), style = MaterialTheme.typography.titleSmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
    }
}

/** An inbox row's padding; its thumbnail sits at the same insets. */
private val RowPaddingH = 16.dp
private val RowPaddingV = 10.dp

// Shared by the inbox's rows.

internal fun monogramColor(name: String): Color {
    val colors = listOf(
        Color(0xFF9C27B0), Color(0xFF4CAF50), Color(0xFF2196F3), Color(0xFFFF9800),
        Color(0xFFE91E63), Color(0xFF009688), Color(0xFF3F51B5), Color(0xFF4DB6AC),
        Color(0xFF00BCD4), Color(0xFF795548),
    )
    val hash = name.fold(0) { acc, c -> acc + c.code }
    return colors[Math.abs(hash) % colors.size]
}

internal fun iconForType(type: NotificationType?): ImageVector = when (type) {
    NotificationType.LIKE -> Icons.Default.Favorite
    NotificationType.FAVORITE -> Icons.Default.Star
    NotificationType.REPLY -> Icons.Default.Reply
    NotificationType.COMMENT -> Icons.Default.Comment
    NotificationType.REPOST -> Icons.Default.Repeat
    NotificationType.FOLLOW -> Icons.Default.PersonAdd
    NotificationType.MENTION -> Icons.Default.AlternateEmail
    NotificationType.QUOTE -> Icons.Default.FormatQuote
    NotificationType.STAR -> Icons.Default.Star
    NotificationType.ISSUE -> Icons.Default.Warning
    NotificationType.PULL_REQUEST -> Icons.Default.CallMerge
    NotificationType.RSVP -> Icons.Default.DateRange
    NotificationType.SUBSCRIPTION -> Icons.Default.Email
    NotificationType.REACTION -> Icons.Default.Mood
    NotificationType.PLAY -> Icons.Default.PlayArrow
    NotificationType.RECOMMEND -> Icons.Default.ThumbUp
    NotificationType.VOTE -> Icons.Default.BarChart
    NotificationType.INVITE -> Icons.Default.Email
    NotificationType.BLOG_POST -> Icons.Default.Description
    NotificationType.THREAD -> Icons.Default.Forum
    NotificationType.STATUS -> Icons.Default.Mood
    NotificationType.LIVE -> Icons.Default.Sensors
    NotificationType.GENERIC, NotificationType.UNKNOWN, null -> Icons.Default.Notifications
}

internal fun colorForType(type: NotificationType?): Color = when (type) {
    NotificationType.LIKE -> Color(0xFFE91E63)
    NotificationType.FAVORITE -> Color(0xFFFFC107)
    NotificationType.REPLY -> Color(0xFF2196F3)
    NotificationType.COMMENT -> Color(0xFF2196F3)
    NotificationType.REPOST -> Color(0xFF4CAF50)
    NotificationType.FOLLOW -> Color(0xFF9C27B0)
    NotificationType.MENTION -> Color(0xFFFF9800)
    NotificationType.QUOTE -> Color(0xFF3F51B5)
    NotificationType.STAR -> Color(0xFFFFC107)
    NotificationType.ISSUE -> Color(0xFF4CAF50)
    NotificationType.PULL_REQUEST -> Color(0xFF9C27B0)
    NotificationType.RSVP -> Color(0xFF009688)
    NotificationType.SUBSCRIPTION -> Color(0xFF4DB6AC)
    NotificationType.REACTION -> Color(0xFFFF9800)
    NotificationType.PLAY -> Color(0xFF00BCD4)
    NotificationType.RECOMMEND -> Color(0xFF4CAF50)
    NotificationType.VOTE -> Color(0xFF3F51B5)
    NotificationType.INVITE -> Color(0xFFE91E63)
    NotificationType.BLOG_POST -> Color(0xFF2196F3)
    NotificationType.THREAD -> Color(0xFF30B0C7)
    NotificationType.STATUS -> Color(0xFFFF9800)
    NotificationType.LIVE -> Color(0xFFE53935)
    NotificationType.GENERIC, NotificationType.UNKNOWN, null -> Color.Gray
}

/** The kinds of Bluesky notification, as Bluesky's own settings have them. */
internal val BLUESKY_KINDS = listOf(
    "like" to "Likes", "likeViaRepost" to "Likes on your reposts",
    "repost" to "Reposts", "repostViaRepost" to "Reposts of your reposts",
    "follow" to "Follows", "reply" to "Replies", "mention" to "Mentions", "quote" to "Quotes",
)

/** Cancelled isn't failed: passes a cancellation on instead of keeping it as a failure. */
private fun <T> Result<T>.rethrowCancellation(): Result<T> =
    onFailure { if (it is kotlinx.coroutines.CancellationException) throw it }

/** Who a kind comes from: its saved value and its label. */
internal val BLUESKY_LEVELS = listOf("all" to "Everyone", "follows" to "People you follow", "off" to "Off")

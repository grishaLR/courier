package social.courier.app.ui.inbox

import android.Manifest
import android.content.ActivityNotFoundException
import android.content.Intent
import android.content.pm.PackageManager
import android.net.Uri
import android.os.Build
import android.os.Bundle
import android.widget.Toast
import androidx.activity.ComponentActivity
import androidx.activity.compose.setContent
import androidx.activity.result.contract.ActivityResultContracts
import androidx.browser.customtabs.CustomTabsIntent
import androidx.core.content.ContextCompat
import androidx.compose.animation.animateContentSize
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
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import coil.compose.AsyncImage
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.launch
import social.courier.app.CourierApplication
import social.courier.app.api.ApiClient
import social.courier.app.api.BlogPrefRequest
import social.courier.app.api.BlogSub
import social.courier.app.api.ConnectableApp
import social.courier.app.model.AppGroup
import social.courier.app.model.AppInfo
import social.courier.app.model.CourierNotification
import social.courier.app.model.NotificationType
import social.courier.app.service.NotificationStream
import social.courier.app.service.PushTransport
import org.unifiedpush.android.connector.UnifiedPush
import social.courier.app.ui.onboarding.OnboardingActivity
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
    private fun AccountSwitcher(editing: Boolean = false) {
        var open by remember { mutableStateOf(false) }
        val accounts = remember(open) { authManager.accounts }
        val active = authManager.did
        Box {
            Text(
                // On Preferences, with several accounts: whose settings these are.
                (if (editing && accounts.size > 1) "Editing " else "") +
                    "@${authManager.handle ?: active ?: ""} ▾",
                style = MaterialTheme.typography.labelMedium,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
                modifier = Modifier.clickable { open = true },
            )
            DropdownMenu(expanded = open, onDismissRequest = { open = false }) {
                accounts.forEach { account ->
                    DropdownMenuItem(
                        text = { Text("@${account.handle ?: account.did}") },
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
                HorizontalDivider()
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
            }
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
        registerForActivityResult(ActivityResultContracts.RequestPermission()) { /* no-op */ }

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
    }

    override fun onStop() {
        super.onStop()
        stream.disconnect()
    }

    @OptIn(ExperimentalMaterial3Api::class)
    @Composable
    fun AppShell() {
        var currentTab by remember { mutableStateOf(AppTab.Inbox) }
        var notifications by remember { mutableStateOf(listOf<CourierNotification>()) }
        var isLoading by remember { mutableStateOf(true) }
        val scope = rememberCoroutineScope()

        LaunchedEffect(Unit) {
            authManager.did?.let { did ->
                try { notifications = ApiClient.api.getNotifications("Bearer ${authManager.sessionToken}", did) } catch (_: Exception) {}
                isLoading = false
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
                    title = {
                        Column {
                            Text(if (currentTab == AppTab.Inbox) "Inbox" else "Preferences")
                            AccountSwitcher(editing = currentTab == AppTab.Preferences)
                        }
                    },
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
                    actions = {
                        IconButton(onClick = {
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
                        }) {
                            Icon(Icons.Default.ExitToApp, "Sign out")
                        }
                    },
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
                )
                AppTab.Preferences -> PreferencesContent(padding = padding)
            }
        }
    }

    // ── Inbox ─────────────────────────────────────────────────────────────────

    @Composable
    fun InboxContent(
        notifications: List<CourierNotification>,
        isLoading: Boolean,
        padding: PaddingValues,
    ) {
        var selectedFilter by remember { mutableStateOf<String?>(null) }

        val filters = remember(notifications) {
            notifications.mapNotNull { it.resolvedAppName }.distinct()
        }
        val filtered = remember(notifications, selectedFilter) {
            if (selectedFilter == null) notifications
            else notifications.filter { it.resolvedAppName == selectedFilter }
        }

        Column(modifier = Modifier.padding(padding)) {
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

            when {
                isLoading -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                    CircularProgressIndicator()
                }
                filtered.isEmpty() -> Box(Modifier.fillMaxSize(), contentAlignment = Alignment.Center) {
                    Column(horizontalAlignment = Alignment.CenterHorizontally) {
                        Icon(Icons.Default.Notifications, null, modifier = Modifier.size(48.dp))
                        Spacer(Modifier.height(8.dp))
                        Text("No notifications yet")
                    }
                }
                else -> LazyColumn {
                    items(filtered, key = { it.uri + it.createdAt }) { notif ->
                        NotificationRow(notif) {
                            notif.deepLink?.let { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(it))) }
                        }
                        HorizontalDivider(modifier = Modifier.padding(start = 72.dp))
                    }
                }
            }
        }
    }

    @Composable
    fun NotificationRow(notification: CourierNotification, onClick: () -> Unit) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .clickable(onClick = onClick)
                .padding(horizontal = 16.dp, vertical = 10.dp),
            verticalAlignment = Alignment.Top,
        ) {
            // App favicon or colored monogram (matches iOS layout)
            val favicon = notification.appFavicon
            if (!favicon.isNullOrEmpty()) {
                AsyncImage(
                    model = favicon,
                    contentDescription = null,
                    modifier = Modifier.size(40.dp).clip(RoundedCornerShape(8.dp)),
                    contentScale = ContentScale.Crop,
                )
            } else {
                val appLabel = notification.resolvedAppName ?: notification.collectionShortName
                Box(
                    modifier = Modifier
                        .size(40.dp)
                        .clip(RoundedCornerShape(8.dp))
                        .background(monogramColor(appLabel)),
                    contentAlignment = Alignment.Center,
                ) {
                    Text(
                        appLabel.take(1).uppercase(),
                        style = MaterialTheme.typography.titleMedium,
                        color = Color.White,
                        fontWeight = FontWeight.Bold,
                    )
                }
            }

            Spacer(Modifier.width(12.dp))

            Column(modifier = Modifier.weight(1f)) {
                // Icon + bold name + secondary action text — all inline like iOS
                Row(verticalAlignment = Alignment.CenterVertically) {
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
                            withStyle(SpanStyle(color = Color.Gray)) {
                                append(" ${notification.actionText}")
                            }
                        },
                        style = MaterialTheme.typography.bodySmall,
                        lineHeight = 18.sp,
                    )
                }
                if (!notification.subjectText.isNullOrBlank()) {
                    Spacer(Modifier.height(2.dp))
                    Text(
                        notification.subjectText,
                        style = MaterialTheme.typography.bodySmall,
                        color = MaterialTheme.colorScheme.primary,
                        maxLines = 1,
                    )
                }
            }
        }
    }

    private fun monogramColor(name: String): Color {
        val colors = listOf(
            Color(0xFF9C27B0), Color(0xFF4CAF50), Color(0xFF2196F3), Color(0xFFFF9800),
            Color(0xFFE91E63), Color(0xFF009688), Color(0xFF3F51B5), Color(0xFF4DB6AC),
            Color(0xFF00BCD4), Color(0xFF795548),
        )
        val hash = name.fold(0) { acc, c -> acc + c.code }
        return colors[Math.abs(hash) % colors.size]
    }

    private fun iconForType(type: NotificationType?): ImageVector = when (type) {
        NotificationType.LIKE -> Icons.Default.Favorite
        NotificationType.FAVORITE -> Icons.Default.Star
        NotificationType.REPLY -> Icons.Default.Reply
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
        NotificationType.BLOG_POST -> Icons.Default.Description
        NotificationType.GENERIC, NotificationType.UNKNOWN, null -> Icons.Default.Notifications
    }

    private fun colorForType(type: NotificationType?): Color = when (type) {
        NotificationType.LIKE -> Color(0xFFE91E63)
        NotificationType.FAVORITE -> Color(0xFFFFC107)
        NotificationType.REPLY -> Color(0xFF2196F3)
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
        NotificationType.BLOG_POST -> Color(0xFF2196F3)
        NotificationType.GENERIC, NotificationType.UNKNOWN, null -> Color.Gray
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

    @Composable
    fun PreferencesContent(padding: PaddingValues) {
        var yourApps by remember { mutableStateOf(listOf<AppGroup>()) }
        var discoverApps by remember { mutableStateOf(listOf<AppGroup>()) }
        var appPrefs by remember { mutableStateOf(mutableMapOf<String, Boolean>()) }
        var blogSubs by remember { mutableStateOf(listOf<BlogSub>()) }
        var isLoading by remember { mutableStateOf(true) }
        var isSaving by remember { mutableStateOf(false) }
        var isRefreshingBlogs by remember { mutableStateOf(false) }

        var appearanceExpanded by remember { mutableStateOf(false) }
        var yourAppsExpanded by remember { mutableStateOf(false) }
        var discoverAppsExpanded by remember { mutableStateOf(false) }
        var blogSubsExpanded by remember { mutableStateOf(false) }
        var selectedTheme by remember { mutableStateOf(themeManager.theme.value) }
        var deliveryExpanded by remember { mutableStateOf(false) }
        var connectedExpanded by remember { mutableStateOf(false) }
        var expandedCategories by remember { mutableStateOf(mutableSetOf<String>()) }

        val scope = rememberCoroutineScope()

        LaunchedEffect(Unit) {
            val did = authManager.did ?: return@LaunchedEffect
            val bearer = "Bearer ${authManager.sessionToken}"

            runCatching { ApiClient.api.getUserApps(did) }.onSuccess { response ->
                yourApps = response.yourApps
                discoverApps = response.discoverApps ?: emptyList()
                val prefs = runCatching { ApiClient.api.getAppPrefs(bearer) }
                    .getOrDefault(emptyMap()).toMutableMap()
                for (group in discoverApps) {
                    for (app in group.apps) {
                        if (app.collectionPrefix !in prefs) prefs[app.collectionPrefix] = false
                    }
                }
                appPrefs = prefs
            }

            var subs = runCatching { ApiClient.api.getBlogSubs(bearer) }.getOrDefault(emptyList())
            if (subs.isEmpty()) {
                subs = runCatching { ApiClient.api.refreshBlogSubs(bearer) }.getOrDefault(emptyList())
            }
            blogSubs = subs

            isLoading = false
        }

        if (isLoading) {
            Box(Modifier.fillMaxSize().padding(padding), contentAlignment = Alignment.Center) {
                CircularProgressIndicator()
            }
            return
        }

        LazyColumn(
            modifier = Modifier.padding(padding),
            contentPadding = PaddingValues(horizontal = 16.dp, vertical = 8.dp),
            verticalArrangement = Arrangement.spacedBy(4.dp),
        ) {
            item {
                Text(
                    "@${authManager.handle ?: authManager.did ?: ""}",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(vertical = 8.dp),
                )
            }

            // Appearance
            item {
                TopLevelSection(
                    title = "Appearance",
                    count = 0,
                    expanded = appearanceExpanded,
                    onToggle = { appearanceExpanded = !appearanceExpanded },
                )
            }
            if (appearanceExpanded) {
                item {
                    SingleChoiceSegmentedButtonRow(modifier = Modifier.fillMaxWidth().padding(vertical = 8.dp)) {
                        AppTheme.entries.forEachIndexed { index, theme ->
                            SegmentedButton(
                                selected = selectedTheme == theme,
                                onClick = {
                                    selectedTheme = theme
                                    themeManager.setTheme(theme)
                                },
                                shape = SegmentedButtonDefaults.itemShape(index, AppTheme.entries.size),
                            ) {
                                Text(theme.name)
                            }
                        }
                    }
                }
            }

            // Push delivery (FCM by default, UnifiedPush optional)
            item {
                TopLevelSection(
                    title = "Push Delivery",
                    count = 0,
                    expanded = deliveryExpanded,
                    onToggle = { deliveryExpanded = !deliveryExpanded },
                )
            }
            if (deliveryExpanded) {
                item { PushDeliverySettings() }
            }

            // Apps whose notifications reach Courier by push (e.g. Colibri)
            item {
                TopLevelSection(
                    title = "Connected Apps",
                    count = 0,
                    expanded = connectedExpanded,
                    onToggle = { connectedExpanded = !connectedExpanded },
                )
            }
            if (connectedExpanded) {
                item { ConnectedAppsSettings() }
            }

            // Blog Subscriptions
            item {
                TopLevelSection(
                    title = "Blog Subscriptions",
                    count = blogSubs.size,
                    expanded = blogSubsExpanded,
                    onToggle = { blogSubsExpanded = !blogSubsExpanded },
                    trailingAction = if (blogSubsExpanded) ({
                        TextButton(
                            onClick = {
                                scope.launch {
                                    isRefreshingBlogs = true
                                    val bearer = "Bearer ${authManager.sessionToken}"
                                    blogSubs = runCatching {
                                        ApiClient.api.refreshBlogSubs(bearer)
                                    }.getOrDefault(blogSubs)
                                    isRefreshingBlogs = false
                                }
                            },
                            enabled = !isRefreshingBlogs,
                        ) { Text(if (isRefreshingBlogs) "…" else "Refresh", style = MaterialTheme.typography.bodySmall) }
                    }) else null,
                )
            }
            if (blogSubsExpanded) {
                if (blogSubs.isEmpty()) {
                    item {
                        Text(
                            "No blog subscriptions found. Follow publications on Bluesky and tap Refresh.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(horizontal = 8.dp, vertical = 4.dp),
                        )
                    }
                } else {
                    items(blogSubs, key = { "blog-${it.publicationUri}" }) { sub ->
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
                }
            }

            // Apps You're On
            item {
                val total = yourApps.sumOf { it.apps.size }
                TopLevelSection(
                    title = "Apps You're On",
                    count = total,
                    expanded = yourAppsExpanded,
                    onToggle = { yourAppsExpanded = !yourAppsExpanded },
                )
            }
            if (yourAppsExpanded) {
                items(yourApps, key = { "your-${it.category}" }) { group ->
                    CategorySection(
                        group = group,
                        expanded = group.category in expandedCategories,
                        onToggleExpand = {
                            expandedCategories = expandedCategories.toMutableSet().apply {
                                if (group.category in this) remove(group.category) else add(group.category)
                            }
                        },
                    ) { app ->
                        AppToggleRow(
                            app = app,
                            isEnabled = appPrefs[app.collectionPrefix] ?: true,
                            onToggle = { appPrefs = appPrefs.toMutableMap().apply { put(app.collectionPrefix, it) } },
                            onTap = { startActivity(Intent(Intent.ACTION_VIEW, Uri.parse(app.appUrl))) },
                        )
                    }
                }

                item {
                    Spacer(Modifier.height(4.dp))
                    Button(
                        onClick = {
                            scope.launch {
                                isSaving = true
                                try {
                                    authManager.sessionToken?.let { ApiClient.api.setAppPrefs("Bearer $it", appPrefs) }
                                    Toast.makeText(this@MainActivity, "Saved", Toast.LENGTH_SHORT).show()
                                } catch (e: Exception) {
                                    Toast.makeText(this@MainActivity, "Error: ${e.message}", Toast.LENGTH_SHORT).show()
                                }
                                isSaving = false
                            }
                        },
                        modifier = Modifier.fillMaxWidth(),
                        enabled = !isSaving,
                    ) {
                        Text(if (isSaving) "Saving…" else "Save")
                    }
                }
            }

            // Apps You Could Be On
            item {
                val total = discoverApps.sumOf { it.apps.size }
                TopLevelSection(
                    title = "Apps You Could Be On",
                    count = total,
                    expanded = discoverAppsExpanded,
                    onToggle = { discoverAppsExpanded = !discoverAppsExpanded },
                )
            }
            if (discoverAppsExpanded) {
                items(discoverApps, key = { "discover-${it.category}" }) { group ->
                    CategorySection(
                        group = group,
                        expanded = group.category in expandedCategories,
                        onToggleExpand = {
                            expandedCategories = expandedCategories.toMutableSet().apply {
                                if (group.category in this) remove(group.category) else add(group.category)
                            }
                        },
                    ) { app ->
                        AppAddRow(
                            app = app,
                            onAdd = {
                                appPrefs = appPrefs.toMutableMap().apply { put(app.collectionPrefix, true) }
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
                    }
                }
            }

            item { Spacer(Modifier.height(16.dp)) }
        }
    }

    @Composable
    fun TopLevelSection(
        title: String,
        count: Int,
        expanded: Boolean,
        onToggle: () -> Unit,
        trailingAction: (@Composable () -> Unit)? = null,
    ) {
        Row(
            modifier = Modifier
                .fillMaxWidth()
                .clickable(onClick = onToggle)
                .padding(vertical = 12.dp),
            verticalAlignment = Alignment.CenterVertically,
            horizontalArrangement = Arrangement.SpaceBetween,
        ) {
            Row(verticalAlignment = Alignment.CenterVertically, modifier = Modifier.weight(1f)) {
                Text(
                    title,
                    style = MaterialTheme.typography.titleMedium,
                    color = MaterialTheme.colorScheme.primary,
                )
                if (count > 0) {
                    Spacer(Modifier.width(8.dp))
                    Surface(
                        shape = RoundedCornerShape(10.dp),
                        color = MaterialTheme.colorScheme.surfaceVariant,
                    ) {
                        Text(
                            "$count",
                            style = MaterialTheme.typography.labelSmall,
                            modifier = Modifier.padding(horizontal = 6.dp, vertical = 2.dp),
                        )
                    }
                }
            }
            trailingAction?.invoke()
            Icon(
                if (expanded) Icons.Default.KeyboardArrowDown else Icons.Default.KeyboardArrowRight,
                contentDescription = null,
                tint = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
        HorizontalDivider()
    }

    @Composable
    fun CategorySection(
        group: AppGroup,
        expanded: Boolean,
        onToggleExpand: () -> Unit,
        content: @Composable (AppInfo) -> Unit,
    ) {
        Card(modifier = Modifier.fillMaxWidth().animateContentSize()) {
            Column {
                Row(
                    modifier = Modifier
                        .fillMaxWidth()
                        .clickable(onClick = onToggleExpand)
                        .padding(16.dp),
                    horizontalArrangement = Arrangement.SpaceBetween,
                    verticalAlignment = Alignment.CenterVertically,
                ) {
                    Text(group.category, style = MaterialTheme.typography.titleSmall)
                    Row(verticalAlignment = Alignment.CenterVertically) {
                        Text(
                            "${group.apps.size}",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                        )
                        Icon(
                            if (expanded) Icons.Default.KeyboardArrowDown else Icons.Default.KeyboardArrowRight,
                            contentDescription = null,
                            modifier = Modifier.size(20.dp),
                        )
                    }
                }
                if (expanded) {
                    HorizontalDivider()
                    group.apps.forEach { app ->
                        content(app)
                        if (app != group.apps.last()) HorizontalDivider(modifier = Modifier.padding(start = 54.dp))
                    }
                }
            }
        }
    }

    @Composable
    fun BlogSubRow(sub: BlogSub, onToggle: (Boolean) -> Unit, onTap: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 4.dp, vertical = 6.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            if (!sub.iconUrl.isNullOrEmpty()) {
                AsyncImage(
                    model = sub.iconUrl,
                    contentDescription = sub.blogName,
                    modifier = Modifier.size(28.dp).clip(RoundedCornerShape(6.dp)),
                    contentScale = ContentScale.Crop,
                )
            } else {
                Surface(modifier = Modifier.size(28.dp), shape = RoundedCornerShape(6.dp), color = MaterialTheme.colorScheme.surfaceVariant) {
                    Box(contentAlignment = Alignment.Center) {
                        Text(sub.blogName.take(1), style = MaterialTheme.typography.bodySmall)
                    }
                }
            }
            Spacer(Modifier.width(10.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(sub.blogName, style = MaterialTheme.typography.bodyMedium)
                Text(sub.platform, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
            Switch(checked = sub.enabled, onCheckedChange = onToggle)
        }
    }

    @Composable
    fun AppToggleRow(app: AppInfo, isEnabled: Boolean, onToggle: (Boolean) -> Unit, onTap: () -> Unit) {
        Row(
            modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 10.dp),
            verticalAlignment = Alignment.CenterVertically,
        ) {
            AppIcon(app)
            Spacer(Modifier.width(10.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(app.appName, style = MaterialTheme.typography.bodyMedium)
                app.description?.let {
                    Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1)
                }
            }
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
            Spacer(Modifier.width(10.dp))
            Column(modifier = Modifier.weight(1f).clickable(onClick = onTap)) {
                Text(app.appName, style = MaterialTheme.typography.bodyMedium)
                app.description?.let {
                    Text(it, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant, maxLines = 1)
                }
            }
            IconButton(onClick = onAdd) {
                Icon(Icons.Default.KeyboardArrowRight, "Add", tint = MaterialTheme.colorScheme.primary)
            }
        }
    }

    @Composable
    fun AppIcon(app: AppInfo) {
        if (!app.faviconUrl.isNullOrEmpty()) {
            AsyncImage(
                model = app.faviconUrl,
                contentDescription = app.appName,
                modifier = Modifier.size(28.dp).clip(RoundedCornerShape(6.dp)),
                contentScale = ContentScale.Crop,
            )
        } else {
            Surface(modifier = Modifier.size(28.dp), shape = RoundedCornerShape(6.dp), color = MaterialTheme.colorScheme.surfaceVariant) {
                Box(contentAlignment = Alignment.Center) {
                    Text(app.appName.take(1), style = MaterialTheme.typography.bodySmall)
                }
            }
        }
    }
}

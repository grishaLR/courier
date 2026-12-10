package social.courier.app.ui.status

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.lazy.LazyColumn
import androidx.compose.foundation.lazy.items
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.*
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import com.google.gson.Gson
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import retrofit2.HttpException
import social.courier.app.api.ApiClient
import social.courier.app.api.ServiceStatus
import social.courier.app.api.StatusComponent
import social.courier.app.api.TestPushResult
import java.io.IOException

/** Keeps the server's status fresh while the app is open, for the outage banner and status sheet. */
object StatusMonitor {
    private val _status = MutableStateFlow<ServiceStatus?>(null)
    val status: StateFlow<ServiceStatus?> = _status
    /** The status couldn't be fetched: Courier itself may be unreachable. */
    private val _unreachable = MutableStateFlow(false)
    val unreachable: StateFlow<Boolean> = _unreachable

    /** When this device last got an answer, by its own clock (the server's checkedAt can't be compared with a phone's clock that's off). */
    @Volatile private var receivedAt: Long = 0L
    /** The last answer is recent enough to show its banner. Re-checked on every poll, so a banner goes away even while no answer arrives. */
    private val _fresh = MutableStateFlow(false)
    val fresh: StateFlow<Boolean> = _fresh

    /** A status older than this says nothing about now: its banner is hidden. */
    private const val STALE_AFTER_MS = 5 * 60 * 1000L

    private var loop: Job? = null

    /** Polls every minute until [stop]. */
    fun start(scope: CoroutineScope) {
        if (loop?.isActive == true) return
        loop = scope.launch {
            while (isActive) {
                refresh()
                _fresh.value = receivedAt != 0L && System.currentTimeMillis() - receivedAt < STALE_AFTER_MS
                delay(60_000)
            }
        }
    }

    fun stop() {
        loop?.cancel()
        loop = null
    }

    suspend fun refresh() {
        try {
            _status.value = ApiClient.api.getStatus()
            receivedAt = System.currentTimeMillis()
            _fresh.value = true
            _unreachable.value = false
        } catch (e: HttpException) {
            // A server without /status (an older deploy) is no news.
            _unreachable.value = e.code() >= 500 && !recentlyChecked()
        } catch (e: java.net.UnknownHostException) {
            // Usually this device is offline: not Courier's problem.
            _unreachable.value = false
        } catch (e: IOException) {
            // One failed poll could be a blip; only report it if the last good answer is old.
            if (!recentlyChecked()) _unreachable.value = true
        } catch (e: Exception) {
            if (e is kotlinx.coroutines.CancellationException) throw e
        }
    }

    fun update(status: ServiceStatus) {
        _status.value = status
        receivedAt = System.currentTimeMillis()
        _fresh.value = true
        _unreachable.value = false
    }

    private fun recentlyChecked(): Boolean =
        receivedAt != 0L && System.currentTimeMillis() - receivedAt < 180_000

    /** The sentence to show at the top of the inbox, if any. */
    fun bannerText(status: ServiceStatus?, unreachable: Boolean, fresh: Boolean = _fresh.value): String? = when {
        unreachable -> "Can't reach Courier right now. Notifications may be delayed."
        !fresh -> null
        !status?.banner.isNullOrBlank() -> status?.banner
        else -> null
    }

    /** Sends a test push to this device and says what happened. */
    /** Sends a test push to this device, or with [deviceId] to another of the account's. */
    suspend fun sendTest(sessionToken: String?, deviceId: String? = null): Pair<Boolean, String> {
        if (sessionToken == null) return false to "Sign in again to send a test."
        return try {
            val resp = if (deviceId != null) ApiClient.api.sendTestPushTo("Bearer $sessionToken", deviceId)
                else ApiClient.api.sendTestPush("Bearer $sessionToken")
            val result = resp.body() ?: resp.errorBody()?.string()?.let {
                runCatching { Gson().fromJson(it, TestPushResult::class.java) }.getOrNull()
            }
            result?.status?.let { update(it) }
            val banner = bannerText(status.value, unreachable.value)
            when {
                result?.sent == true && banner != null ->
                    true to "Sent. There's a problem right now, so it may arrive late: $banner"
                result?.sent == true -> true to "Sent. It should arrive in a few seconds."
                else -> false to (result?.error ?: "It couldn't be sent (HTTP ${resp.code()}).")
            }
        } catch (e: Exception) {
            if (e is kotlinx.coroutines.CancellationException) throw e
            false to "Couldn't reach Courier to send it. Check your connection and try again."
        }
    }
}

private fun stateColor(state: String?): Color = when (state) {
    "ok" -> Color(0xFF34C759)
    "down" -> Color(0xFFFF3B30)
    "degraded" -> Color(0xFFFF9500)
    else -> Color.Gray
}

private fun stateLabel(state: String): String = when (state) {
    "ok" -> "Working"
    "down" -> "Down"
    else -> "Degraded"
}

/** One line at the top of the inbox while notifications may be delayed. */
@Composable
fun OutageBanner(text: String, onClick: () -> Unit) {
    Row(
        Modifier
            .fillMaxWidth()
            .background(Color(0xFFFF9500).copy(alpha = 0.14f))
            .clickable(onClickLabel = "Show service status", onClick = onClick)
            .padding(horizontal = 14.dp, vertical = 10.dp),
        verticalAlignment = Alignment.Top,
    ) {
        Icon(Icons.Default.Warning, null, tint = Color(0xFFFF9500), modifier = Modifier.size(20.dp))
        Spacer(Modifier.width(10.dp))
        Text(text, style = MaterialTheme.typography.bodySmall, modifier = Modifier.weight(1f))
        Icon(Icons.Default.ChevronRight, null, tint = MaterialTheme.colorScheme.onSurfaceVariant, modifier = Modifier.size(18.dp))
    }
}

/** A Preferences row that opens the status sheet. */
@Composable
fun StatusRow(status: ServiceStatus?, unreachable: Boolean, onClick: () -> Unit) {
    val summary = when {
        unreachable -> "Can't reach Courier"
        status?.state == "ok" -> "Everything's working · send a test"
        status?.state == "down" -> "Notifications are delayed"
        status?.state == "degraded" -> if (!status.banner.isNullOrBlank()) "Notifications may be late" else "Partly working"
        else -> "Checking…"
    }
    Row(
        Modifier.fillMaxWidth().clickable(onClick = onClick).padding(16.dp),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        Box(
            Modifier.size(28.dp).clip(RoundedCornerShape(7.dp)).background(Color(0xFF30B0C7)),
            contentAlignment = Alignment.Center,
        ) { Icon(Icons.Default.MonitorHeart, null, tint = Color.White, modifier = Modifier.size(16.dp)) }
        Spacer(Modifier.width(12.dp))
        Column(Modifier.weight(1f)) {
            Text("Service status", style = MaterialTheme.typography.bodyLarge)
            Text(summary, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        Box(Modifier.size(9.dp).clip(CircleShape).background(if (unreachable) stateColor("degraded") else stateColor(status?.state)))
        Spacer(Modifier.width(8.dp))
        Icon(Icons.Default.ChevronRight, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
    }
}

/** Every service Courier relies on, what each does, whether it's working; plus a test notification. */
@OptIn(ExperimentalMaterial3Api::class)
@Composable
fun StatusSheet(sessionToken: String?, onDismiss: () -> Unit) {
    val status by StatusMonitor.status.collectAsState()
    val unreachable by StatusMonitor.unreachable.collectAsState()
    val scope = rememberCoroutineScope()
    var testing by remember { mutableStateOf(false) }
    var testResult by remember { mutableStateOf<Pair<Boolean, String>?>(null) }

    LaunchedEffect(Unit) { StatusMonitor.refresh() }

    ModalBottomSheet(onDismissRequest = onDismiss) {
        LazyColumn(
            contentPadding = PaddingValues(start = 16.dp, end = 16.dp, bottom = 32.dp),
            verticalArrangement = Arrangement.spacedBy(12.dp),
        ) {
            item {
                Text("Service status", style = MaterialTheme.typography.titleLarge, modifier = Modifier.padding(bottom = 4.dp))
            }
            item { Summary(status, unreachable) }
            item {
                Card {
                    Column(Modifier.padding(16.dp)) {
                        OutlinedButton(
                            onClick = {
                                testing = true
                                scope.launch {
                                    testResult = StatusMonitor.sendTest(sessionToken)
                                    testing = false
                                }
                            },
                            enabled = !testing,
                            modifier = Modifier.fillMaxWidth(),
                        ) {
                            if (testing) CircularProgressIndicator(Modifier.size(16.dp), strokeWidth = 2.dp)
                            else Icon(Icons.Default.NotificationsActive, null, Modifier.size(18.dp))
                            Spacer(Modifier.width(8.dp))
                            Text("Send a test notification")
                        }
                        Text(
                            "Sends a notification to this device, so you can check they arrive.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(top = 8.dp),
                        )
                        testResult?.let { (ok, message) ->
                            Row(Modifier.padding(top = 8.dp), verticalAlignment = Alignment.Top) {
                                Icon(
                                    if (ok) Icons.Default.CheckCircle else Icons.Default.Warning, null,
                                    tint = if (ok) stateColor("ok") else stateColor("degraded"),
                                    modifier = Modifier.size(18.dp),
                                )
                                Spacer(Modifier.width(8.dp))
                                Text(message, style = MaterialTheme.typography.bodySmall)
                            }
                        }
                    }
                }
            }
            val components = status?.components.orEmpty()
            if (components.isNotEmpty()) {
                item {
                    Text(
                        "WHAT COURIER RELIES ON",
                        style = MaterialTheme.typography.labelMedium,
                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                        modifier = Modifier.padding(top = 8.dp, start = 4.dp),
                    )
                }
                items(components, key = { it.id }) { ComponentRow(it) }
            }
        }
    }
}

@Composable
private fun Summary(status: ServiceStatus?, unreachable: Boolean) {
    data class S(val icon: androidx.compose.ui.graphics.vector.ImageVector, val color: Color, val title: String, val text: String)
    val s = when {
        unreachable -> S(Icons.Default.WifiOff, stateColor("degraded"), "Can't reach Courier",
            "Either this device is offline or Courier is down. Notifications may be delayed.")
        status == null -> S(Icons.Default.HourglassEmpty, Color.Gray, "Checking…", "")
        // The overall state covers delivery only; a service that adds names or previews can be down while notifications still arrive on time.
        status.state == "ok" && status.components.any { it.state != "ok" } ->
            S(Icons.Default.Warning, stateColor("degraded"), "Notifications are arriving", "Some may be missing names or previews for now.")
        status.state == "ok" -> S(Icons.Default.CheckCircle, stateColor("ok"), "Everything's working",
            "Notifications are arriving as they happen.")
        status.state == "down" -> S(Icons.Default.Error, stateColor("down"), "Notifications are delayed", status.banner.orEmpty())
        !status.banner.isNullOrBlank() -> S(Icons.Default.Warning, stateColor("degraded"), "Notifications may be late", status.banner)
        else -> S(Icons.Default.Sync, stateColor("degraded"), "Reconnecting",
            "Nothing is lost: anything missed is replayed when the connection is back.")
    }
    Card {
        Row(Modifier.fillMaxWidth().padding(16.dp), verticalAlignment = Alignment.Top) {
            Icon(s.icon, null, tint = s.color, modifier = Modifier.size(28.dp))
            Spacer(Modifier.width(12.dp))
            Column {
                Text(s.title, style = MaterialTheme.typography.titleMedium)
                if (s.text.isNotEmpty()) {
                    Text(s.text, style = MaterialTheme.typography.bodyMedium, color = MaterialTheme.colorScheme.onSurfaceVariant)
                }
            }
        }
    }
}

@Composable
private fun ComponentRow(c: StatusComponent) {
    Card {
        Row(
            Modifier.fillMaxWidth().padding(16.dp).semantics(mergeDescendants = true) {
                contentDescription = "${c.name}: ${stateLabel(c.state)}. ${c.role} ${c.detail.orEmpty()}"
            },
            verticalAlignment = Alignment.Top,
        ) {
            Box(Modifier.padding(top = 6.dp).size(10.dp).clip(CircleShape).background(stateColor(c.state)))
            Spacer(Modifier.width(12.dp))
            Column(Modifier.weight(1f)) {
                Row(verticalAlignment = Alignment.CenterVertically) {
                    Text(c.name, style = MaterialTheme.typography.bodyLarge, fontWeight = FontWeight.SemiBold, modifier = Modifier.weight(1f))
                    Text(stateLabel(c.state), style = MaterialTheme.typography.labelMedium, color = stateColor(c.state))
                }
                Text(c.role, style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
                if (!c.detail.isNullOrBlank()) {
                    Text(c.detail, style = MaterialTheme.typography.bodySmall, modifier = Modifier.padding(top = 2.dp))
                }
            }
        }
    }
}

package social.courier.app.ui.status

import android.content.Context
import androidx.compose.foundation.background
import androidx.compose.foundation.layout.*
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.History
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import social.courier.app.api.CatchupWindow
import java.time.OffsetDateTime
import java.time.ZoneId
import java.time.format.DateTimeFormatter
import java.time.format.FormatStyle

/** "Dec 7, 2026, 2:14 PM – 3:40 PM" for a window, in local time. */
fun CatchupWindow.rangeText(): String = try {
    val zone = ZoneId.systemDefault()
    val a = OffsetDateTime.parse(from).atZoneSameInstant(zone)
    val b = OffsetDateTime.parse(to).atZoneSameInstant(zone)
    val full = DateTimeFormatter.ofLocalizedDateTime(FormatStyle.MEDIUM, FormatStyle.SHORT)
    val time = DateTimeFormatter.ofLocalizedTime(FormatStyle.SHORT)
    val end = if (a.toLocalDate() == b.toLocalDate()) b.format(time) else b.format(full)
    "${a.format(full)} – $end"
} catch (_: Exception) {
    ""
}

/** Windows the user dismissed, per account. */
object CatchupDismissals {
    private const val PREFS = "catchup"
    private fun key(did: String) = "dismissed.$did"

    // One string, newline-separated, in the order dismissed (a string set
    // has no order), so the oldest go first past 50.
    private fun ordered(context: Context, did: String): List<String> =
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).getString(key(did), null)
            ?.split("\n")?.filter { it.isNotEmpty() } ?: emptyList()

    fun dismissed(context: Context, did: String): Set<String> = ordered(context, did).toSet()

    fun dismiss(context: Context, id: String, did: String) {
        val ids = (ordered(context, did) - id + id).takeLast(50)
        context.getSharedPreferences(PREFS, Context.MODE_PRIVATE).edit()
            .putString(key(did), ids.joinToString("\n")).apply()
    }

    /** The latest window not dismissed that hasn't been checked or found something. */
    fun toShow(windows: List<CatchupWindow>, dismissed: Set<String>): CatchupWindow? =
        windows.reversed().firstOrNull { it.id !in dismissed && (!it.done || it.found > 0) }
}

/** Offers to check for activity missed while Courier wasn't listening, or says what was found. */
@Composable
fun MissedActivityBanner(
    window: CatchupWindow,
    checking: Boolean,
    note: String?,
    onCheck: () -> Unit,
    onDismiss: () -> Unit,
) {
    val text = note ?: if (window.done && window.found > 0) {
        val n = if (window.found == 1) "1 notification" else "${window.found} notifications"
        "Added $n from while Courier wasn't listening (${window.rangeText()})."
    } else {
        "Courier wasn't listening ${window.rangeText()}. You may have missed some activity."
    }
    Row(
        Modifier
            .fillMaxWidth()
            .background(MaterialTheme.colorScheme.primary.copy(alpha = 0.10f))
            .padding(start = 14.dp, top = 10.dp, bottom = 6.dp),
        verticalAlignment = Alignment.Top,
    ) {
        Icon(Icons.Default.History, null, tint = MaterialTheme.colorScheme.primary, modifier = Modifier.size(20.dp))
        Spacer(Modifier.width(10.dp))
        Column(Modifier.weight(1f)) {
            Text(text, style = MaterialTheme.typography.bodySmall)
            if (!window.done) {
                TextButton(
                    onClick = onCheck,
                    enabled = !checking,
                    contentPadding = PaddingValues(0.dp),
                    modifier = Modifier.height(32.dp),
                ) {
                    Text(
                        if (checking) "Checking…" else "Check for missed activity",
                        style = MaterialTheme.typography.labelMedium,
                        fontWeight = FontWeight.SemiBold,
                    )
                }
            }
        }
        IconButton(onClick = onDismiss, modifier = Modifier.size(36.dp)) {
            Icon(Icons.Default.Close, "Dismiss", modifier = Modifier.size(16.dp))
        }
    }
}

package social.courier.app.ui.status

import androidx.compose.animation.animateContentSize
import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material.icons.filled.Refresh
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp

/**
 * The notices above the inbox, most important first. One shows; the rest
 * fold into "+N more" rather than stacking down the screen.
 */
@Composable
fun NoticeArea(notices: List<@Composable () -> Unit>) {
    if (notices.isEmpty()) return
    // Folded again once there's one notice, so the next pair doesn't
    // arrive already open.
    var showAll by remember(notices.size < 2) { mutableStateOf(false) }
    Column(Modifier.fillMaxWidth().animateContentSize()) {
        notices.first()()
        if (notices.size > 1) {
            if (showAll) {
                notices.drop(1).forEach { notice ->
                    HorizontalDivider()
                    notice()
                }
            }
            Row(
                Modifier
                    .fillMaxWidth()
                    .clickable { showAll = !showAll }
                    .padding(horizontal = 14.dp, vertical = 6.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    if (showAll) "Show fewer" else "+${notices.size - 1} more",
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
                Icon(
                    if (showAll) Icons.Default.KeyboardArrowUp else Icons.Default.KeyboardArrowDown,
                    null,
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.size(16.dp),
                )
            }
        }
        HorizontalDivider()
    }
}

/** Several rows are missing names or previews: offer to load them all. */
@Composable
fun MissingDetailsBanner(count: Int, loading: Boolean, onLoad: () -> Unit) {
    Row(
        Modifier
            .fillMaxWidth()
            .background(MaterialTheme.colorScheme.primary.copy(alpha = 0.06f))
            .padding(start = 14.dp, top = 10.dp, bottom = 6.dp, end = 14.dp),
        verticalAlignment = Alignment.Top,
    ) {
        Icon(Icons.Default.Refresh, null, tint = MaterialTheme.colorScheme.primary, modifier = Modifier.size(20.dp))
        Spacer(Modifier.width(10.dp))
        Column(Modifier.weight(1f)) {
            Text("$count notifications are missing names or previews.", style = MaterialTheme.typography.bodySmall)
            TextButton(
                onClick = onLoad,
                enabled = !loading,
                contentPadding = PaddingValues(0.dp),
                modifier = Modifier.height(32.dp),
            ) {
                Text(
                    if (loading) "Loading details…" else "Load all details",
                    style = MaterialTheme.typography.labelMedium,
                    fontWeight = FontWeight.SemiBold,
                )
            }
        }
    }
}

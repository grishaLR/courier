package social.courier.app.ui.inbox

import androidx.compose.foundation.background
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.PlayCircle
import androidx.compose.material.icons.filled.VisibilityOff
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.material3.*
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.unit.dp
import androidx.compose.ui.window.Dialog
import androidx.compose.ui.window.DialogProperties
import coil.compose.AsyncImage
import social.courier.app.model.CourierNotification
import social.courier.app.model.DetailSide
import social.courier.app.model.MediaItem
import social.courier.app.model.NotificationDetails

/**
 * The expanded part of an inbox row: their words and media, then what they
 * reacted to. Falls back to the row's own full text when the server has
 * nothing more (or predates "see more").
 */
@Composable
fun NotificationDetailsView(
    notification: CourierNotification,
    details: NotificationDetails,
    onOpenImage: (MediaItem) -> Unit,
    onOpenVideo: () -> Unit,
) {
    val bothHaveMedia = details.theirs?.items.orEmpty().isNotEmpty() && details.subject?.items.orEmpty().isNotEmpty()
    Column(verticalArrangement = Arrangement.spacedBy(8.dp), modifier = Modifier.padding(top = 4.dp)) {
        if (details.isEmpty) {
            notification.subjectText?.takeIf { it.isNotBlank() }?.let {
                Text(it, style = MaterialTheme.typography.bodyMedium)
            }
            notification.contextText?.takeIf { it.isNotBlank() }?.let {
                Text("↳ $it", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
            }
        }
        details.theirs?.let { Side(it, if (bothHaveMedia) "Theirs" else null, context = false, onOpenImage, onOpenVideo) }
        details.subject?.let {
            Side(it, if (bothHaveMedia) "Yours" else null, context = details.theirs != null, onOpenImage, onOpenVideo)
        }
        if (details.partlyMissing) {
            Text(
                "Some of this couldn't load. Try again later.",
                style = MaterialTheme.typography.labelSmall,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

@Composable
private fun Side(
    side: DetailSide,
    label: String?,
    context: Boolean,
    onOpenImage: (MediaItem) -> Unit,
    onOpenVideo: () -> Unit,
) {
    Column(verticalArrangement = Arrangement.spacedBy(6.dp)) {
        side.text?.takeIf { it.isNotBlank() }?.let { text ->
            Text(
                if (context) "↳ $text" else text,
                style = if (context) MaterialTheme.typography.bodySmall else MaterialTheme.typography.bodyMedium,
                color = if (context) MaterialTheme.colorScheme.onSurfaceVariant else MaterialTheme.colorScheme.onSurface,
            )
        }
        if (side.items.isNotEmpty()) {
            label?.let {
                Text(
                    it,
                    style = MaterialTheme.typography.labelSmall,
                    fontWeight = FontWeight.SemiBold,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            // Nothing is loaded until the person taps to see it.
            var revealed by remember(side.uri) { mutableStateOf(false) }
            if (side.sensitive == true && !revealed) {
                SensitiveCover(side.mediaCount ?: side.items.size) { revealed = true }
            } else {
                MediaGrid(side.items, side.more, onOpenImage, onOpenVideo)
            }
        }
    }
}

/** Stands in for media labelled adult or graphic. */
@Composable
private fun SensitiveCover(count: Int, onShow: () -> Unit) {
    Column(
        Modifier
            .fillMaxWidth()
            .heightIn(min = 120.dp)
            .clip(RoundedCornerShape(10.dp))
            .background(MaterialTheme.colorScheme.surfaceVariant)
            .clickable(onClickLabel = "Show sensitive content", onClick = onShow)
            .padding(12.dp),
        horizontalAlignment = Alignment.CenterHorizontally,
        verticalArrangement = Arrangement.Center,
    ) {
        Icon(Icons.Default.VisibilityOff, null, tint = MaterialTheme.colorScheme.onSurfaceVariant)
        Spacer(Modifier.height(6.dp))
        Text(
            "Sensitive content",
            style = MaterialTheme.typography.labelLarge,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
        Text(
            if (count == 1) "Labelled adult or graphic. Tap to show." else "$count items labelled adult or graphic. Tap to show.",
            style = MaterialTheme.typography.labelSmall,
            color = MaterialTheme.colorScheme.onSurfaceVariant,
        )
    }
}

/** One image large at its own shape; two to four as square tiles; "+N" on the last. */
@Composable
fun MediaGrid(items: List<MediaItem>, more: Int, onOpenImage: (MediaItem) -> Unit, onOpenVideo: () -> Unit) {
    if (items.size == 1) {
        val item = items.first()
        Tile(
            item, more, onOpenImage, onOpenVideo,
            // Height first: a portrait photo at full width would be taller
            // than the cap, and forcing both drew it over the text around it.
            // Capped, it narrows instead; a wide one still takes full width.
            Modifier.heightIn(max = 320.dp)
                .aspectRatio((item.aspectRatio?.value ?: 1f).coerceIn(0.6f, 2f), matchHeightConstraintsFirst = true),
        )
    } else {
        Column(verticalArrangement = Arrangement.spacedBy(4.dp)) {
            items.chunked(2).forEachIndexed { row, pair ->
                Row(horizontalArrangement = Arrangement.spacedBy(4.dp)) {
                    pair.forEachIndexed { col, item ->
                        val last = row * 2 + col == items.size - 1
                        Tile(item, if (last) more else 0, onOpenImage, onOpenVideo, Modifier.weight(1f).aspectRatio(1f))
                    }
                    if (pair.size == 1) Spacer(Modifier.weight(1f))
                }
            }
        }
    }
}

@Composable
private fun Tile(item: MediaItem, more: Int, onOpenImage: (MediaItem) -> Unit, onOpenVideo: () -> Unit, modifier: Modifier) {
    Box(
        modifier
            .clip(RoundedCornerShape(10.dp))
            .background(MaterialTheme.colorScheme.surfaceVariant)
            .clickable { if (item.isVideo) onOpenVideo() else onOpenImage(item) }
            .semantics { contentDescription = if (item.isVideo) "Video" else item.alt?.takeIf { it.isNotBlank() } ?: "Image" },
        contentAlignment = Alignment.Center,
    ) {
        item.thumb?.let {
            AsyncImage(model = it, contentDescription = null, contentScale = ContentScale.Crop, modifier = Modifier.matchParentSize())
        }
        if (item.isVideo) {
            Icon(Icons.Default.PlayCircle, null, tint = Color.White.copy(alpha = 0.9f), modifier = Modifier.size(44.dp))
        }
        if (more > 0) {
            Text(
                "+$more",
                style = MaterialTheme.typography.labelMedium,
                fontWeight = FontWeight.Bold,
                color = Color.White,
                modifier = Modifier
                    .align(Alignment.BottomEnd)
                    .padding(6.dp)
                    .background(Color.Black.copy(alpha = 0.6f), RoundedCornerShape(50))
                    .padding(horizontal = 7.dp, vertical = 2.dp),
            )
        }
    }
}

/** A full-size image and its description; tap anywhere to close. */
@Composable
fun ImageViewer(item: MediaItem, onDismiss: () -> Unit) {
    Dialog(onDismissRequest = onDismiss, properties = DialogProperties(usePlatformDefaultWidth = false)) {
        Box(Modifier.fillMaxSize().background(Color.Black).clickable(onClick = onDismiss)) {
            AsyncImage(
                model = item.full ?: item.thumb,
                contentDescription = item.alt,
                contentScale = ContentScale.Fit,
                modifier = Modifier.fillMaxSize(),
            )
            item.alt?.takeIf { it.isNotBlank() }?.let {
                Text(
                    it,
                    style = MaterialTheme.typography.bodySmall,
                    color = Color.White.copy(alpha = 0.85f),
                    modifier = Modifier.align(Alignment.BottomStart).padding(16.dp).navigationBarsPadding(),
                )
            }
        }
    }
}

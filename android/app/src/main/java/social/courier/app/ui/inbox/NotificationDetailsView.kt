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
import android.os.Build
import androidx.compose.ui.platform.LocalContext
import coil.compose.AsyncImage
import coil.decode.GifDecoder
import coil.decode.ImageDecoderDecoder
import coil.request.ImageRequest
import social.courier.app.model.DetailSide
import social.courier.app.model.MediaItem
import social.courier.app.model.ProfileCard

// The pieces an open inbox row adds under its own lines (see
// NotificationRow): each side's media under that side's words, and for a
// follow, who it is.

/** One side's media: the first picture large, or a cover while it's labelled adult or graphic. */
@Composable
fun SideMedia(
    side: DetailSide,
    label: String?,
    // The notification's own picture (a status's bufo): a sticker.
    picture: String?,
    // Opens the post in the person's app: Courier gives context, not a viewer.
    onOpenMedia: () -> Unit,
) {
    if (side.items.isEmpty()) return
    Column(verticalArrangement = Arrangement.spacedBy(6.dp), modifier = Modifier.padding(top = 4.dp)) {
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
            MediaGrid(side.items, side.more, picture, onOpenMedia)
        }
    }
}

/** A follow: who it is, in their own words. */
@Composable
fun ProfileDetails(p: ProfileCard) {
    Column(verticalArrangement = Arrangement.spacedBy(2.dp), modifier = Modifier.padding(top = 4.dp)) {
        Text(p.name, style = MaterialTheme.typography.titleSmall)
        p.handle?.takeIf { it.isNotBlank() && it != p.name }?.let {
            Text("@$it", style = MaterialTheme.typography.bodySmall, color = MaterialTheme.colorScheme.onSurfaceVariant)
        }
        p.description?.takeIf { it.isNotBlank() }?.let {
            Text(it, style = MaterialTheme.typography.bodyMedium)
        }
    }
}

/** A picture that plays when it's animated (a GIF bufo), unless the system has animations off. */
@Composable
fun AnimatedPicture(url: String, modifier: Modifier, contentScale: ContentScale = ContentScale.Fit) {
    val context = LocalContext.current
    val animate = remember {
        android.provider.Settings.Global.getFloat(
            context.contentResolver, android.provider.Settings.Global.ANIMATOR_DURATION_SCALE, 1f,
        ) > 0f
    }
    val request = remember(url, animate) {
        ImageRequest.Builder(context).data(url).apply {
            if (animate) {
                decoderFactory(if (Build.VERSION.SDK_INT >= 28) ImageDecoderDecoder.Factory() else GifDecoder.Factory())
            }
        }.build()
    }
    AsyncImage(model = request, contentDescription = null, modifier = modifier, contentScale = contentScale)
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

/** The first image or video, large at its own shape, with "+N" when the post has more. */
@Composable
fun MediaGrid(items: List<MediaItem>, more: Int, picture: String?, onOpen: () -> Unit) {
    // Only the first, with "+N" for the rest: one picture keeps the row short.
    val item = items.firstOrNull() ?: return
    // The notification's own picture (a status's bufo): itself, playing,
    // near its own size; not stretched across a photo tile.
    if (picture != null && item.thumb == picture) {
        AnimatedPicture(
            picture,
            Modifier.size(112.dp).clickable(onClickLabel = "Open", onClick = onOpen)
                .semantics { contentDescription = item.alt?.takeIf { it.isNotBlank() } ?: "Image" },
        )
        return
    }
    Tile(
        item, items.size - 1 + more, onOpen,
        // Height first: a portrait photo at full width would be taller
        // than the cap, and forcing both drew it over the text around it.
        // Capped, it narrows instead; a wide one still takes full width.
        Modifier.heightIn(max = 320.dp)
            .aspectRatio((item.aspectRatio?.value ?: 1f).coerceIn(0.6f, 2f), matchHeightConstraintsFirst = true),
    )
}

@Composable
private fun Tile(item: MediaItem, more: Int, onOpen: () -> Unit, modifier: Modifier) {
    Box(
        modifier
            .clip(RoundedCornerShape(10.dp))
            .background(MaterialTheme.colorScheme.surfaceVariant)
            .clickable(onClick = onOpen)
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

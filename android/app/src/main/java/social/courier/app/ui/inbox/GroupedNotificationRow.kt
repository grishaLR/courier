package social.courier.app.ui.inbox

import androidx.compose.animation.animateContentSize
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Arrangement
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.heightIn
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.layout.width
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.text.SpanStyle
import androidx.compose.ui.text.buildAnnotatedString
import androidx.compose.ui.text.font.FontWeight
import androidx.compose.ui.text.style.TextOverflow
import androidx.compose.ui.text.withStyle
import androidx.compose.ui.unit.dp
import androidx.compose.ui.unit.sp
import coil.compose.AsyncImage
import social.courier.app.model.CourierNotification
import social.courier.app.model.InboxEntry

/**
 * Several notifications that say the same kind of thing, as one row:
 * "Alice and 2 others liked your post · 1 repost", their avatars, and the
 * post. "see all" lists everyone in it.
 */
@Composable
fun GroupedNotificationRow(
    entry: InboxEntry,
    expanded: Boolean,
    onToggleMore: () -> Unit,
    /** Opens someone in it: their profile. */
    onOpenPerson: (CourierNotification) -> Unit,
    onClick: () -> Unit,
) {
    val newest = entry.newest
    Row(
        modifier = Modifier
            .fillMaxWidth()
            .clickable(onClick = onClick)
            .padding(horizontal = 16.dp, vertical = 10.dp),
        verticalAlignment = Alignment.Top,
    ) {
        AppIcon(newest)
        Spacer(Modifier.width(12.dp))
        Column(modifier = Modifier.weight(1f).animateContentSize()) {
            Row(verticalAlignment = Alignment.CenterVertically) {
                Icon(
                    iconForType(entry.mainType),
                    contentDescription = null,
                    modifier = Modifier.size(13.dp),
                    tint = colorForType(entry.mainType),
                )
                Spacer(Modifier.width(4.dp))
                Text(
                    buildAnnotatedString {
                        withStyle(SpanStyle(fontWeight = FontWeight.Bold)) { append(entry.who) }
                        withStyle(SpanStyle(color = MaterialTheme.colorScheme.onSurfaceVariant)) {
                            append(" ${entry.action}")
                        }
                    },
                    style = MaterialTheme.typography.bodySmall,
                    lineHeight = 18.sp,
                    maxLines = 2,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            AvatarStack(entry.avatars, Modifier.padding(vertical = 4.dp))
            newest.subjectText?.takeIf { it.isNotBlank() }?.let {
                Text(
                    it,
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.primary,
                    maxLines = if (expanded) Int.MAX_VALUE else 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
            if (expanded) {
                Column(Modifier.padding(top = 4.dp)) {
                    entry.members.forEach { member -> PersonLine(member) { onOpenPerson(member) } }
                }
            }
            // Its own wide target: expanding never opens the post.
            Row(
                Modifier
                    .fillMaxWidth()
                    .heightIn(min = 48.dp)
                    .clickable(
                        onClickLabel = if (expanded) "Show less" else "See all ${entry.members.size}",
                        onClick = onToggleMore,
                    ),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    if (expanded) "show less" else "see all ${entry.members.size}",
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
            }
        }
    }
}

/** The app a notification came from: its icon, or a colored letter. */
@Composable
fun AppIcon(notification: CourierNotification) {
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
}

/** Up to five avatars, overlapping, then "+N". */
@Composable
private fun AvatarStack(urls: List<String>, modifier: Modifier = Modifier) {
    if (urls.isEmpty()) return
    val shown = 5
    Row(modifier, verticalAlignment = Alignment.CenterVertically) {
        Row(horizontalArrangement = Arrangement.spacedBy((-7).dp)) {
            urls.take(shown).forEach { url ->
                AsyncImage(
                    model = url,
                    contentDescription = null,
                    contentScale = ContentScale.Crop,
                    modifier = Modifier
                        .size(22.dp)
                        .clip(CircleShape)
                        .border(1.5.dp, MaterialTheme.colorScheme.surface, CircleShape)
                        .background(MaterialTheme.colorScheme.surfaceVariant),
                )
            }
        }
        if (urls.size > shown) {
            Spacer(Modifier.width(6.dp))
            Text(
                "+${urls.size - shown}",
                style = MaterialTheme.typography.labelSmall,
                fontWeight = FontWeight.SemiBold,
                color = MaterialTheme.colorScheme.onSurfaceVariant,
            )
        }
    }
}

/** One person in an open group: who, and what they did. */
@Composable
private fun PersonLine(notification: CourierNotification, onOpen: () -> Unit) {
    Row(
        Modifier
            .fillMaxWidth()
            .heightIn(min = 48.dp)
            .clickable(onClick = onOpen),
        verticalAlignment = Alignment.CenterVertically,
    ) {
        AsyncImage(
            model = notification.fromAvatar,
            contentDescription = null,
            contentScale = ContentScale.Crop,
            modifier = Modifier
                .size(28.dp)
                .clip(CircleShape)
                .background(MaterialTheme.colorScheme.surfaceVariant),
        )
        Spacer(Modifier.width(8.dp))
        Column(Modifier.weight(1f)) {
            Text(
                notification.displayName,
                style = MaterialTheme.typography.bodySmall,
                fontWeight = FontWeight.SemiBold,
                maxLines = 1,
                overflow = TextOverflow.Ellipsis,
            )
            notification.fromHandle?.takeIf { it.isNotEmpty() }?.let {
                Text(
                    "@$it",
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    maxLines = 1,
                    overflow = TextOverflow.Ellipsis,
                )
            }
        }
        Icon(
            iconForType(notification.type),
            contentDescription = notification.type?.name?.lowercase(),
            modifier = Modifier.size(14.dp),
            tint = colorForType(notification.type),
        )
    }
}

package social.courier.app.ui.common

import android.provider.Settings
import androidx.compose.foundation.Canvas
import androidx.compose.foundation.background
import androidx.compose.foundation.border
import androidx.compose.foundation.layout.Box
import androidx.compose.foundation.layout.fillMaxSize
import androidx.compose.foundation.layout.offset
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.CalendarMonth
import androidx.compose.material.icons.filled.Favorite
import androidx.compose.material.icons.filled.Reply
import androidx.compose.material.icons.filled.SentimentSatisfied
import androidx.compose.material.icons.filled.Star
import androidx.compose.material.icons.filled.ThumbUp
import androidx.compose.material3.Icon
import androidx.compose.material3.MaterialTheme
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.collectAsState
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableLongStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.runtime.withFrameNanos
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.scale
import androidx.compose.ui.geometry.Offset
import androidx.compose.ui.graphics.Color
import androidx.compose.ui.graphics.StrokeCap
import androidx.compose.ui.graphics.vector.ImageVector
import androidx.compose.ui.platform.LocalContext
import androidx.compose.ui.semantics.contentDescription
import androidx.compose.ui.semantics.semantics
import androidx.compose.ui.unit.IntOffset
import androidx.compose.ui.unit.dp
import androidx.compose.ui.zIndex
import kotlin.math.cos
import kotlin.math.roundToInt
import kotlin.math.sin
import kotlin.math.sqrt

/**
 * The loading state, after the app icon: notification icons on the corners of
 * an icosahedron that turns on all three axes around the active account's
 * avatar (or around nothing without one). Far icons shrink, fade and pass
 * behind the avatar. Holds still when system animations are off. Fills the
 * space it's given. Matches the iOS OrbitLoader.
 */
@Composable
fun OrbitLoader(did: String?, label: String = "Loading", modifier: Modifier = Modifier) {
    val context = LocalContext.current
    val animate = remember {
        Settings.Global.getFloat(context.contentResolver, Settings.Global.ANIMATOR_DURATION_SCALE, 1f) > 0f
    }
    var nanos by remember { mutableLongStateOf(0L) }
    if (animate) {
        LaunchedEffect(Unit) {
            val start = withFrameNanos { it }
            while (true) withFrameNanos { nanos = it - start }
        }
    }
    val t = if (animate) nanos / 1e9 + 0.8 else 0.8
    val points = remember(t) { VERTICES.map { rotate(it, t) } }
    val radiusDp = 78f
    val camera = 3.2
    val background = MaterialTheme.colorScheme.background

    Box(
        modifier.fillMaxSize().semantics { contentDescription = label },
        contentAlignment = Alignment.Center,
    ) {
        Canvas(Modifier.size((radiusDp * 2 + 60).dp).zIndex(-10f)) {
            val c = Offset(size.width / 2, size.height / 2)
            val r = radiusDp.dp.toPx()
            fun proj(p: Vec): Offset {
                val s = camera / (camera - p.z)
                return Offset(c.x + (p.x * r * s).toFloat(), c.y + (p.y * r * s).toFloat())
            }
            for ((a, b) in EDGES) {
                val depth = (points[a].z + points[b].z) / 2
                drawLine(
                    EDGE.copy(alpha = (0.25 + 0.35 * (depth + 1) / 2).toFloat()),
                    proj(points[a]), proj(points[b]),
                    strokeWidth = 2.5.dp.toPx(), cap = StrokeCap.Round,
                )
            }
        }

        // Only a real avatar sits in the middle; without one the icons
        // turn around nothing.
        val avatars by ProfileStore.avatars.collectAsState()
        if (did != null && avatars[did] != null) {
            AccountAvatar(
                did = did,
                size = 64.dp,
                modifier = Modifier
                    .zIndex(0f)
                    .border(2.dp, EDGE, CircleShape),
            )
        }

        points.forEachIndexed { i, p ->
            val s = (camera / (camera - p.z)).toFloat()
            val near = ((p.z + 1) / 2).toFloat()
            val (icon, color) = ICONS[i % ICONS.size]
            val shade = color.copy(alpha = 0.5f + 0.5f * near)
            Box(
                Modifier
                    .zIndex(p.z.toFloat())
                    .offset {
                        IntOffset(
                            (p.x * radiusDp.dp.toPx() * s).roundToInt(),
                            (p.y * radiusDp.dp.toPx() * s).roundToInt(),
                        )
                    }
                    .scale(s)
                    .size(30.dp)
                    .background(background, CircleShape)
                    .border(2.dp, shade, CircleShape),
                contentAlignment = Alignment.Center,
            ) {
                Icon(icon, contentDescription = null, tint = shade, modifier = Modifier.size(16.dp))
            }
        }
    }
}

private data class Vec(val x: Double, val y: Double, val z: Double)

/** Different, unrelated rates about X, Y and Z: never one plane of motion. */
private fun rotate(v: Vec, t: Double): Vec {
    val ax = t * 0.37; val ay = t * 0.53; val az = t * 0.19
    var p = Vec(v.x, v.y * cos(ax) - v.z * sin(ax), v.y * sin(ax) + v.z * cos(ax))
    p = Vec(p.x * cos(ay) + p.z * sin(ay), p.y, -p.x * sin(ay) + p.z * cos(ay))
    return Vec(p.x * cos(az) - p.y * sin(az), p.x * sin(az) + p.y * cos(az), p.z)
}

private val VERTICES: List<Vec> = run {
    val phi = (1 + sqrt(5.0)) / 2
    listOf(
        Vec(0.0, 1.0, phi), Vec(0.0, -1.0, phi), Vec(0.0, 1.0, -phi), Vec(0.0, -1.0, -phi),
        Vec(1.0, phi, 0.0), Vec(-1.0, phi, 0.0), Vec(1.0, -phi, 0.0), Vec(-1.0, -phi, 0.0),
        Vec(phi, 0.0, 1.0), Vec(-phi, 0.0, 1.0), Vec(phi, 0.0, -1.0), Vec(-phi, 0.0, -1.0),
    ).map { val n = sqrt(it.x * it.x + it.y * it.y + it.z * it.z); Vec(it.x / n, it.y / n, it.z / n) }
}

/** The 30 edges: neighbouring corners (dot product ≈ 0.447). */
private val EDGES: List<Pair<Int, Int>> = buildList {
    for (i in VERTICES.indices) for (j in i + 1 until VERTICES.size) {
        val a = VERTICES[i]; val b = VERTICES[j]
        if (a.x * b.x + a.y * b.y + a.z * b.z > 0.4) add(i to j)
    }
}

// Colours from the app icon, as on iOS.
private val EDGE = Color(0xFF3D1A80)
private val ICONS: List<Pair<ImageVector, Color>> = listOf(
    Icons.Default.Favorite to Color(0xFFEB5757),
    Icons.Default.ThumbUp to Color(0xFF66D4C7),
    Icons.Default.Star to Color(0xFFEDC740),
    Icons.Default.Reply to Color(0xFF59A8E6),
    Icons.Default.SentimentSatisfied to Color(0xFFE0A359),
    Icons.Default.CalendarMonth to Color(0xFF6B8CFF),
)

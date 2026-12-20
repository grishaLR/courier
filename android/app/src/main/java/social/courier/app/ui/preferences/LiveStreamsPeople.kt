package social.courier.app.ui.preferences

import androidx.compose.foundation.ExperimentalFoundationApi
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Row
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.layout.size
import androidx.compose.foundation.relocation.BringIntoViewRequester
import androidx.compose.foundation.relocation.bringIntoViewRequester
import androidx.compose.foundation.text.KeyboardActions
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.material.icons.Icons
import androidx.compose.material.icons.filled.Close
import androidx.compose.material.icons.filled.KeyboardArrowDown
import androidx.compose.material.icons.filled.KeyboardArrowUp
import androidx.compose.material3.CircularProgressIndicator
import androidx.compose.material3.Icon
import androidx.compose.material3.IconButton
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.Text
import androidx.compose.runtime.Composable
import androidx.compose.runtime.LaunchedEffect
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.setValue
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.text.input.ImeAction
import androidx.compose.ui.text.input.KeyboardCapitalization
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.CancellationException
import kotlinx.coroutines.CoroutineScope
import kotlinx.coroutines.delay
import kotlinx.coroutines.launch
import retrofit2.HttpException
import social.courier.app.api.AddLivePersonRequest
import social.courier.app.api.ApiClient
import social.courier.app.model.LivePerson
import social.courier.app.model.LiveSettings
import social.courier.app.service.ActorSearchResult
import social.courier.app.service.fetchProfiles
import social.courier.app.service.searchActorsTypeahead
import social.courier.app.ui.common.ActorRow

/** Whose live streams notify you: the saved value and its label. */
internal val LIVE_LEVELS = listOf("off" to "Off", "mutuals" to "Mutuals", "follows" to "People you follow")

/**
 * Preferences' Live Streams section, below its level: who asked for no
 * notifications, a field to add people, and the people added. [update]
 * changes the settings as they are when it runs, so a slow answer can't
 * undo a later change. [requests] runs what's sent to the server: it
 * outlives this section, so closing it or scrolling it away doesn't stop
 * an add or a removal halfway.
 */
@OptIn(ExperimentalFoundationApi::class)
@Composable
fun LiveStreamsPeople(
    settings: LiveSettings,
    me: String?,
    bearer: () -> String,
    requests: CoroutineScope,
    update: ((LiveSettings) -> LiveSettings) -> Unit,
) {
    var query by remember { mutableStateOf("") }
    var matches by remember { mutableStateOf(listOf<ActorSearchResult>()) }
    var adding by remember { mutableStateOf(false) }
    var problem by remember { mutableStateOf<String?>(null) }
    var showingQuiet by remember { mutableStateOf(false) }
    // Who the DIDs are, as far as they've loaded.
    var profiles by remember { mutableStateOf(mapOf<String, ActorSearchResult>()) }
    val fieldAndMatches = remember { BringIntoViewRequester() }

    fun actor(did: String) = profiles[did] ?: ActorSearchResult(did = did, handle = did)

    val shown = settings.people.map { it.did } + settings.quietFollows
    LaunchedEffect(shown) {
        val missing = shown.filter { it !in profiles }
        if (missing.isNotEmpty()) profiles = profiles + fetchProfiles(missing)
    }

    // Debounced typeahead, as at sign-in.
    LaunchedEffect(query) {
        val typed = query.trim()
        if (typed.length < 2 || typed.startsWith("did:")) {
            matches = emptyList()
            return@LaunchedEffect
        }
        problem = null
        delay(250)
        matches = searchActorsTypeahead(typed)
    }

    fun add(who: String, known: ActorSearchResult?) {
        if (adding || who.isEmpty()) return
        adding = true
        problem = null
        requests.launch {
            val result = runCatching { ApiClient.api.addLivePerson(bearer(), AddLivePersonRequest(who)) }
            adding = false
            result.onSuccess { person ->
                if (known?.did == person.did) profiles = profiles + (person.did to known)
                update { s -> s.copy(people = listOf(person) + s.people.filter { it.did != person.did }) }
                query = ""
                matches = emptyList()
            }.onFailure {
                if (it is CancellationException) return@onFailure
                problem = when ((it as? HttpException)?.code()) {
                    404 -> "Couldn't find that account. Check the handle."
                    400 -> "That account can't be added."
                    409 -> "You've added as many people as you can. Remove someone first."
                    else -> "Couldn't add them. Check your connection."
                }
            }
        }
    }

    fun remove(person: LivePerson) {
        problem = null
        requests.launch {
            runCatching { ApiClient.api.removeLivePerson(bearer(), person.did) }
                .onSuccess { update { s -> s.copy(people = s.people.filter { it.did != person.did }) } }
                .onFailure { if (it !is CancellationException) problem = "Couldn't remove them. Check your connection." }
        }
    }

    Column(modifier = Modifier.fillMaxWidth()) {
        if (settings.quietFollows.isNotEmpty()) {
            val n = settings.quietFollows.size
            val who = when {
                settings.level == "mutuals" -> if (n == 1) "1 mutual" else "$n mutuals"
                n == 1 -> "1 person you follow"
                else -> "$n people you follow"
            }
            Row(
                modifier = Modifier.fillMaxWidth().clickable { showingQuiet = !showingQuiet }
                    .padding(horizontal = 16.dp, vertical = 10.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Text(
                    "$who asked for no notifications",
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.weight(1f),
                )
                Icon(
                    if (showingQuiet) Icons.Default.KeyboardArrowUp else Icons.Default.KeyboardArrowDown,
                    contentDescription = if (showingQuiet) "Hide" else "Show",
                    tint = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
            if (showingQuiet) {
                settings.quietFollows.forEach {
                    ActorRow(actor(it), Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 6.dp))
                }
            }
        }

        val added = settings.people.map { it.did }.toSet()
        val listed = matches.filter { it.did !in added && it.did != me }
        // The keyboard leaves room for the field alone: bring its matches
        // into view with it.
        LaunchedEffect(listed) {
            if (listed.isNotEmpty()) fieldAndMatches.bringIntoView()
        }
        Column(Modifier.fillMaxWidth().bringIntoViewRequester(fieldAndMatches)) {
            // Enter adds a handle typed in full, for when the matches don't
            // list it or couldn't load.
            OutlinedTextField(
                value = query,
                onValueChange = { query = it },
                label = { Text("Add someone by handle") },
                singleLine = true,
                enabled = !adding,
                keyboardOptions = KeyboardOptions(
                    capitalization = KeyboardCapitalization.None, autoCorrectEnabled = false, imeAction = ImeAction.Done,
                ),
                keyboardActions = KeyboardActions(onDone = {
                    val typed = query.trim().removePrefix("@")
                    add(typed, matches.firstOrNull { it.handle.equals(typed, ignoreCase = true) })
                }),
                trailingIcon = if (adding) {
                    { CircularProgressIndicator(Modifier.size(18.dp), strokeWidth = 2.dp) }
                } else null,
                modifier = Modifier.fillMaxWidth().padding(horizontal = 16.dp, vertical = 8.dp),
            )
            listed.forEach { match ->
                ActorRow(
                    match,
                    Modifier.fillMaxWidth()
                        .clickable(enabled = !adding, onClickLabel = "Add") { add(match.did, match) }
                        .padding(horizontal = 16.dp, vertical = 10.dp),
                )
            }
        }
        problem?.let {
            Text(
                it,
                style = MaterialTheme.typography.bodySmall,
                color = MaterialTheme.colorScheme.error,
                modifier = Modifier.padding(horizontal = 16.dp, vertical = 4.dp),
            )
        }

        settings.people.forEach { person ->
            Row(
                modifier = Modifier.fillMaxWidth().padding(start = 16.dp, end = 4.dp, top = 4.dp, bottom = 4.dp),
                verticalAlignment = Alignment.CenterVertically,
            ) {
                Column(Modifier.weight(1f)) {
                    ActorRow(actor(person.did))
                    if (person.pushOff) {
                        Text(
                            "Asked for no notifications on their latest stream, so we won't send you any.",
                            style = MaterialTheme.typography.bodySmall,
                            color = MaterialTheme.colorScheme.onSurfaceVariant,
                            modifier = Modifier.padding(top = 4.dp),
                        )
                    }
                }
                IconButton(onClick = { remove(person) }) {
                    Icon(
                        Icons.Default.Close,
                        contentDescription = "Remove @${actor(person.did).handle}",
                        tint = MaterialTheme.colorScheme.onSurfaceVariant,
                    )
                }
            }
        }
    }
}

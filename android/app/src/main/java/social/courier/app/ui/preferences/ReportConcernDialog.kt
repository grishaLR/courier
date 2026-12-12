package social.courier.app.ui.preferences

import androidx.compose.foundation.layout.Column
import androidx.compose.foundation.layout.Spacer
import androidx.compose.foundation.layout.fillMaxWidth
import androidx.compose.foundation.layout.height
import androidx.compose.foundation.layout.padding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.selection.selectable
import androidx.compose.foundation.text.KeyboardOptions
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.AlertDialog
import androidx.compose.material3.MaterialTheme
import androidx.compose.material3.OutlinedTextField
import androidx.compose.material3.RadioButton
import androidx.compose.material3.Text
import androidx.compose.material3.TextButton
import androidx.compose.runtime.Composable
import androidx.compose.runtime.getValue
import androidx.compose.runtime.mutableStateOf
import androidx.compose.runtime.remember
import androidx.compose.runtime.rememberCoroutineScope
import androidx.compose.runtime.setValue
import androidx.compose.foundation.layout.Row
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.semantics.Role
import androidx.compose.ui.text.input.KeyboardType
import androidx.compose.ui.unit.dp
import kotlinx.coroutines.launch
import retrofit2.HttpException

private val categories = listOf(
    "child_safety" to "Child safety",
    "abuse" to "Abuse or harassment",
    "spam" to "Spam",
    "bug" to "Something isn't working",
    "other" to "Something else",
)

/**
 * "Report a concern": sends a report to Courier without leaving the app
 * (Google Play's child safety standards ask for this). The report reaches the
 * people who run Courier at once.
 */
@Composable
fun ReportConcernDialog(
    send: suspend (category: String, subject: String, text: String) -> Unit,
    onDismiss: () -> Unit,
) {
    // Empty until chosen: a missed default would send a bug report as a
    // child safety one, the reports that most need to be right.
    var category by remember { mutableStateOf("") }
    var subject by remember { mutableStateOf("") }
    var text by remember { mutableStateOf("") }
    var sending by remember { mutableStateOf(false) }
    var sent by remember { mutableStateOf(false) }
    var error by remember { mutableStateOf<String?>(null) }
    val scope = rememberCoroutineScope()

    if (sent) {
        AlertDialog(
            onDismissRequest = onDismiss,
            title = { Text("Report sent") },
            text = { Text("Thank you. The people who run Courier have it now and will look at it as soon as they can.") },
            confirmButton = { TextButton(onClick = onDismiss) { Text("Done") } },
        )
        return
    }

    val canSend = !sending && category.isNotEmpty() && (subject.isNotBlank() || text.isNotBlank())
    AlertDialog(
        onDismissRequest = { if (!sending) onDismiss() },
        title = { Text("Report a concern") },
        text = {
            Column(Modifier.verticalScroll(rememberScrollState())) {
                Text("What is it about?", style = MaterialTheme.typography.labelLarge)
                categories.forEach { (id, label) ->
                    Row(
                        Modifier
                            .fillMaxWidth()
                            .selectable(selected = category == id, role = Role.RadioButton) { category = id },
                        verticalAlignment = Alignment.CenterVertically,
                    ) {
                        RadioButton(selected = category == id, onClick = null)
                        Text(label, modifier = Modifier.padding(start = 8.dp, top = 8.dp, bottom = 8.dp))
                    }
                }
                Spacer(Modifier.height(8.dp))
                OutlinedTextField(
                    value = subject,
                    onValueChange = { subject = it.take(500) },
                    label = { Text("Link to the post or account (optional)") },
                    singleLine = true,
                    keyboardOptions = KeyboardOptions(keyboardType = KeyboardType.Uri),
                    modifier = Modifier.fillMaxWidth(),
                )
                Spacer(Modifier.height(8.dp))
                OutlinedTextField(
                    value = text,
                    onValueChange = { text = it.take(2000) },
                    label = { Text("What's wrong?") },
                    minLines = 3,
                    maxLines = 8,
                    modifier = Modifier.fillMaxWidth(),
                )
                Text(
                    if (category == "child_safety") {
                        "Don't include the material itself, only a link to it. Please also report it in the app where it was posted. If a child is in danger, contact your local emergency services."
                    } else {
                        "Your report goes to the people who run Courier, with your account so they can follow up."
                    },
                    style = MaterialTheme.typography.bodySmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    modifier = Modifier.padding(top = 8.dp),
                )
                error?.let {
                    Text(it, color = MaterialTheme.colorScheme.error, modifier = Modifier.padding(top = 8.dp))
                }
            }
        },
        confirmButton = {
            TextButton(enabled = canSend, onClick = {
                sending = true
                error = null
                scope.launch {
                    runCatching { send(category, subject.trim(), text.trim()) }
                        .onSuccess { sent = true }
                        .onFailure { e ->
                            error = when ((e as? HttpException)?.code()) {
                                429 -> "You've sent a lot of reports in the last hour. Please try again later."
                                401 -> "Your session has expired. Sign out and sign in again, then send your report."
                                else -> "Your report wasn't sent. Check your connection and try again."
                            }
                        }
                    sending = false
                }
            }) { Text(if (sending) "Sending…" else "Send") }
        },
        dismissButton = { TextButton(enabled = !sending, onClick = onDismiss) { Text("Cancel") } },
    )
}

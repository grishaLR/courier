package social.courier.app.ui.onboarding

import android.content.Intent
import android.net.Uri
import android.os.Bundle
import androidx.activity.ComponentActivity
import androidx.activity.compose.BackHandler
import androidx.activity.compose.setContent
import androidx.browser.customtabs.CustomTabsIntent
import androidx.compose.foundation.Image
import androidx.compose.foundation.clickable
import androidx.compose.foundation.layout.*
import androidx.compose.foundation.layout.ExperimentalLayoutApi
import androidx.compose.foundation.layout.WindowInsets
import androidx.compose.foundation.layout.isImeVisible
import androidx.compose.foundation.layout.safeDrawingPadding
import androidx.compose.foundation.rememberScrollState
import androidx.compose.foundation.shape.CircleShape
import androidx.compose.foundation.shape.RoundedCornerShape
import androidx.compose.foundation.verticalScroll
import androidx.compose.material3.*
import androidx.compose.runtime.*
import androidx.compose.ui.Alignment
import androidx.compose.ui.Modifier
import androidx.compose.ui.draw.clip
import androidx.compose.ui.focus.onFocusChanged
import androidx.compose.ui.layout.ContentScale
import androidx.compose.ui.platform.LocalFocusManager
import androidx.compose.ui.res.painterResource
import androidx.compose.ui.text.TextRange
import androidx.compose.ui.text.input.TextFieldValue
import androidx.compose.ui.text.style.TextAlign
import androidx.compose.ui.unit.dp
import social.courier.app.BuildConfig
import social.courier.app.service.PushTransport
import social.courier.app.R
import coil.compose.AsyncImage
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import androidx.lifecycle.lifecycleScope
import kotlinx.coroutines.launch
import social.courier.app.CourierApplication
import social.courier.app.service.ActorSearchResult
import social.courier.app.service.searchActorsTypeahead
import social.courier.app.ui.inbox.MainActivity
import social.courier.app.ui.theme.CourierTheme

class OnboardingActivity : ComponentActivity() {
    private val authManager get() = (application as CourierApplication).authManager
    private val _oauthRedirect = MutableStateFlow<String?>(null)
    // Made once: built inside setContent, each recomposition made a new one.
    private val oauthRedirect = _oauthRedirect.asStateFlow()

    override fun onCreate(savedInstanceState: Bundle?) {
        super.onCreate(savedInstanceState)

        // Signed in already: go to the inbox, unless adding another account
        // (asked for, or its sign-in redirect is arriving).
        val adding = intent?.getBooleanExtra(EXTRA_ADD_ACCOUNT, false) == true ||
            intent?.data?.let(::isSignInCallback) == true
        if (authManager.isAuthenticated && !adding) {
            openMain(intent?.data)
            return
        }
        // A sign-out that couldn't reach the server: try again now.
        lifecycleScope.launch { PushTransport.retryPendingRelease(applicationContext) }

        intent?.data?.toString()?.takeIf { it.startsWith("social.courier:") }?.let {
            _oauthRedirect.value = it
        }

        setContent {
            CourierTheme((application as CourierApplication).themeManager) {
                // The theme's own background: without it the screen draws
                // on the (light) window, and in dark mode its text, field
                // and error came out pale on light grey.
                Surface(modifier = Modifier.fillMaxSize(), color = MaterialTheme.colorScheme.background) {
                    OnboardingScreen(
                        oauthRedirect = oauthRedirect,
                        onSignIn = {
                            // CLEAR_TOP recreates an inbox already open underneath
                            // (adding an account), so it shows the new account.
                            startActivity(
                                Intent(this, MainActivity::class.java)
                                    .addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP)
                            )
                            finish()
                        }
                    )
                }
            }
        }
    }

    /**
     * Signed-in users go straight to the main screen. A "connect an app"
     * result (social.courier:/connect/callback) is passed along, since this
     * activity owns the social.courier scheme.
     */
    private fun openMain(data: Uri?) {
        val main = Intent(this, MainActivity::class.java)
        if (data != null && MainActivity.isConnectCallback(data)) {
            main.data = data
            main.addFlags(Intent.FLAG_ACTIVITY_CLEAR_TOP or Intent.FLAG_ACTIVITY_SINGLE_TOP)
        }
        startActivity(main)
        finish()
    }

    companion object {
        /** Start the sign-in screen to add another account while signed in. */
        const val EXTRA_ADD_ACCOUNT = "add_account"

        fun isSignInCallback(uri: Uri): Boolean =
            uri.scheme == "social.courier" && uri.path == "/auth/callback"
    }

    override fun onNewIntent(intent: Intent) {
        super.onNewIntent(intent)
        val data = intent.data
        if (authManager.isAuthenticated && (data == null || !isSignInCallback(data))) {
            openMain(data)
            return
        }
        intent.data?.toString()?.takeIf { it.startsWith("social.courier:") }?.let {
            _oauthRedirect.value = it
        }
    }

    @OptIn(ExperimentalLayoutApi::class)
    @Composable
    fun OnboardingScreen(oauthRedirect: StateFlow<String?>, onSignIn: () -> Unit) {
        var handleValue by remember { mutableStateOf(TextFieldValue("")) }
        var isLoading by remember { mutableStateOf(false) }
        var errorMessage by remember { mutableStateOf<String?>(null) }
        var suggestions by remember { mutableStateOf(listOf<ActorSearchResult>()) }
        var showSuggestions by remember { mutableStateOf(false) }
        // Typing a handle: the logo and name step aside, the field goes to
        // the top, and matches list under it, above the keyboard.
        var typing by remember { mutableStateOf(false) }
        val focusManager = LocalFocusManager.current
        BackHandler(enabled = typing) { focusManager.clearFocus() }
        // Back first closes the keyboard, without reaching BackHandler: let
        // that end typing too, so one press brings the logo back.
        val keyboardOpen = WindowInsets.isImeVisible
        var keyboardWasOpen by remember { mutableStateOf(false) }
        LaunchedEffect(keyboardOpen) {
            if (keyboardWasOpen && !keyboardOpen) focusManager.clearFocus()
            keyboardWasOpen = keyboardOpen
        }
        val scope = rememberCoroutineScope()
        val redirectUri by oauthRedirect.collectAsState()

        val handle = handleValue.text

        // Debounced typeahead
        LaunchedEffect(handle) {
            if (handle.length >= 2) {
                delay(250)
                suggestions = searchActorsTypeahead(handle)
                // Not for the handle just picked: only it would match.
                showSuggestions = suggestions.isNotEmpty() &&
                    !(suggestions.size == 1 && suggestions[0].handle == handle.trim().removePrefix("@"))
            } else {
                suggestions = emptyList()
                showSuggestions = false
            }
        }

        // Complete OAuth when redirect arrives
        LaunchedEffect(redirectUri) {
            val uri = redirectUri ?: return@LaunchedEffect
            isLoading = true
            errorMessage = null
            try {
                val pushTarget = PushTransport.currentTarget(applicationContext)
                authManager.completeLogin(uri, pushTarget = pushTarget)
                onSignIn()
            } catch (e: Exception) {
                errorMessage = e.message ?: "Sign in failed"
                isLoading = false
            }
        }

        Column(
            modifier = Modifier
                .fillMaxSize()
                .safeDrawingPadding()
                .padding(horizontal = 32.dp, vertical = if (typing) 16.dp else 32.dp),
            horizontalAlignment = Alignment.CenterHorizontally,
            verticalArrangement = if (typing) Arrangement.Top else Arrangement.Center,
        ) {
            if (!typing) {
                Spacer(Modifier.weight(1f))

                Image(
                    painter = painterResource(R.mipmap.ic_launcher),
                    contentDescription = null,
                    modifier = Modifier.size(96.dp),
                )
                Spacer(Modifier.height(16.dp))
                Text("Courier", style = MaterialTheme.typography.headlineLarge)
                Text(
                    "universal notifications connecting the atmosphere to you",
                    style = MaterialTheme.typography.bodyMedium,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                    textAlign = TextAlign.Center,
                    modifier = Modifier.padding(horizontal = 32.dp),
                )

                Spacer(Modifier.weight(1f))
            }

            // Input + inline suggestions (avoids ExposedDropdownMenuBox jitter/two-tap issues).
            // The list takes what room is left and scrolls.
            Column(modifier = Modifier.fillMaxWidth().weight(1f, fill = false)) {
                OutlinedTextField(
                    value = handleValue,
                    onValueChange = {
                        handleValue = it
                        showSuggestions = false
                    },
                    label = { Text("atmosphere account") },
                    modifier = Modifier
                        .fillMaxWidth()
                        .onFocusChanged { typing = it.isFocused },
                    singleLine = true,
                    enabled = !isLoading,
                    colors = OutlinedTextFieldDefaults.colors(
                        focusedTextColor = MaterialTheme.colorScheme.onBackground,
                        unfocusedTextColor = MaterialTheme.colorScheme.onBackground,
                        disabledTextColor = MaterialTheme.colorScheme.onBackground,
                        focusedLabelColor = MaterialTheme.colorScheme.primary,
                        unfocusedLabelColor = MaterialTheme.colorScheme.onSurfaceVariant,
                    ),
                )

                // Only while typing: otherwise the logo takes the room back.
                if (typing && showSuggestions && suggestions.isNotEmpty() && !isLoading) {
                    Card(
                        modifier = Modifier.fillMaxWidth().verticalScroll(rememberScrollState()),
                        shape = RoundedCornerShape(bottomStart = 8.dp, bottomEnd = 8.dp),
                        elevation = CardDefaults.cardElevation(4.dp),
                    ) {
                        suggestions.forEach { actor ->
                            Row(
                                modifier = Modifier
                                    .fillMaxWidth()
                                    .clickable {
                                        val h = actor.handle
                                        handleValue = TextFieldValue(h, selection = TextRange(h.length))
                                        showSuggestions = false
                                    }
                                    .padding(horizontal = 16.dp, vertical = 10.dp),
                                verticalAlignment = Alignment.CenterVertically,
                            ) {
                                AsyncImage(
                                    model = actor.avatar,
                                    contentDescription = null,
                                    modifier = Modifier.size(32.dp).clip(CircleShape),
                                    contentScale = ContentScale.Crop,
                                )
                                Spacer(Modifier.width(10.dp))
                                Column {
                                    actor.displayName?.let {
                                        Text(it, style = MaterialTheme.typography.bodyMedium)
                                    }
                                    Text(
                                        "@${actor.handle}",
                                        style = MaterialTheme.typography.bodySmall,
                                        color = MaterialTheme.colorScheme.onSurfaceVariant,
                                    )
                                }
                            }
                        }
                    }
                }
            }

            errorMessage?.let {
                Spacer(Modifier.height(8.dp))
                Text(it, color = MaterialTheme.colorScheme.error, style = MaterialTheme.typography.bodySmall)
            }

            Spacer(Modifier.height(16.dp))

            Button(
                onClick = {
                    scope.launch {
                        isLoading = true
                        showSuggestions = false
                        errorMessage = null
                        try {
                            val authUrl = authManager.beginLogin(handle.trim())
                            val tab = CustomTabsIntent.Builder().build()
                            tab.launchUrl(this@OnboardingActivity, Uri.parse(authUrl))
                        } catch (e: Exception) {
                            errorMessage = e.message ?: "Could not start sign in"
                        } finally {
                            isLoading = false
                        }
                    }
                },
                modifier = Modifier.fillMaxWidth(),
                enabled = handle.isNotBlank() && !isLoading,
            ) {
                if (isLoading) {
                    CircularProgressIndicator(modifier = Modifier.size(20.dp), strokeWidth = 2.dp)
                } else {
                    Text("Sign in")
                }
            }

            if (!typing) {
                Spacer(Modifier.weight(1f))

                Text(
                    "v${BuildConfig.VERSION_NAME} (${BuildConfig.VERSION_CODE})",
                    style = MaterialTheme.typography.labelSmall,
                    color = MaterialTheme.colorScheme.onSurfaceVariant,
                )
            }
        }
    }
}

import SwiftUI

struct OnboardingView: View {
    @EnvironmentObject var authManager: AuthManager
    @EnvironmentObject var pushManager: PushManager

    /// Shown from the account menu to sign in to another account.
    var addingAccount = false
    /// Called after a successful sign-in, or Cancel (closes the sheet).
    var onSignedIn: (() -> Void)? = nil

    @State private var handleInput = ""
    @State private var suggestions: [ActorResult] = []
    @State private var isLoading = false
    @State private var isSearching = false
    @State private var errorMessage: String?
    @State private var searchTask: Task<Void, Never>?
    /// Typing a handle: the logo and name step aside, so the field and its
    /// matches sit at the top, above the keyboard.
    @FocusState private var typing: Bool

    var body: some View {
        NavigationStack {
            ScrollView {
            VStack(spacing: 24) {
                if !typing {
                    Color.clear.frame(height: 40)

                    // Logo
                    VStack(spacing: 12) {
                        // The app icon, shaped like one.
                        Image("Logo")
                            .resizable()
                            .scaledToFit()
                            .frame(width: 168, height: 168)
                            .clipShape(RoundedRectangle(cornerRadius: 38, style: .continuous))
                            .shadow(color: .black.opacity(0.18), radius: 14, y: 6)
                            .accessibilityHidden(true)

                        Text("Courier")
                            .font(.largeTitle.bold())

                        Text("Push notifications for Open Social")
                            .font(.subheadline)
                            .foregroundStyle(.secondary)
                    }
                } else {
                    Color.clear.frame(height: 8)
                }

                // Handle input with typeahead
                VStack(spacing: 0) {
                    TextField("handle.bsky.social or DID", text: $handleInput)
                        .textFieldStyle(.roundedBorder)
                        .textContentType(.username)
                        .autocorrectionDisabled()
                        .textInputAutocapitalization(.never)
                        .focused($typing)
                        .padding(.horizontal)
                        .onChange(of: handleInput) { _, query in
                            searchTask?.cancel()
                            let trimmed = query.trimmingCharacters(in: .whitespaces)
                            if trimmed.count < 2 || trimmed.starts(with: "did:") {
                                suggestions = []
                                return
                            }
                            searchTask = Task {
                                try? await Task.sleep(for: .milliseconds(250))
                                if !Task.isCancelled {
                                    await searchActors(query: trimmed)
                                }
                            }
                        }

                    // Suggestions dropdown
                    // Only while typing: otherwise the logo takes the room back.
                    if typing && !suggestions.isEmpty {
                        VStack(spacing: 0) {
                            ForEach(suggestions) { actor in
                                Button {
                                    handleInput = actor.handle
                                    suggestions = []
                                } label: {
                                    ActorRow(actor: actor)
                                    .padding(.horizontal, 12)
                                    .padding(.vertical, 8)
                                    .contentShape(Rectangle())
                                }
                                .buttonStyle(.plain)
                                if actor.id != suggestions.last?.id {
                                    Divider().padding(.leading, 54)
                                }
                            }
                        }
                        .background(.ultraThinMaterial)
                        .clipShape(RoundedRectangle(cornerRadius: 10))
                        .padding(.horizontal)
                        .padding(.top, 4)
                    }

                    if let errorMessage {
                        Text(errorMessage)
                            .font(.caption)
                            .foregroundStyle(.red)
                            .padding(.top, 8)
                    }

                    Button {
                        Task { await signIn() }
                    } label: {
                        if isLoading {
                            ProgressView()
                                .frame(maxWidth: .infinity)
                        } else {
                            Text(addingAccount ? "Add Account" : "Login")
                                .frame(maxWidth: .infinity)
                        }
                    }
                    .buttonStyle(.borderedProminent)
                    .controlSize(.large)
                    .disabled(handleInput.isEmpty || isLoading)
                    .padding(.horizontal)
                    .padding(.top, 16)
                }
            }
            }
            .animation(.easeInOut(duration: 0.25), value: typing)
            .scrollDismissesKeyboard(.interactively)
            .background(Color("BackgroundColor").ignoresSafeArea())
            .toolbar {
                if addingAccount {
                    ToolbarItem(placement: .cancellationAction) {
                        Button("Cancel") { onSignedIn?() }
                    }
                }
            }
        }
    }

    private func searchActors(query: String) async {
        let actors = (try? await ActorSearch.typeahead(query)) ?? []
        if !Task.isCancelled {
            // Not for the handle just picked: only it would match.
            suggestions = actors.count == 1 && actors[0].handle == ActorSearch.handle(from: query) ? [] : actors
        }
    }

    private func signIn() async {
        isLoading = true
        errorMessage = nil
        suggestions = []

        await pushManager.requestPermission()

        do {
            try await authManager.authenticate(handleOrDID: handleInput.trimmingCharacters(in: .whitespaces))
            onSignedIn?()
        } catch {
            errorMessage = error.localizedDescription
        }

        isLoading = false
    }
}

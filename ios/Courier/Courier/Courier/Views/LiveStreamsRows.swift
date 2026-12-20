import SwiftUI

/// The rows of Preferences' Live Streams section: whose streams notify
/// you, and the people added by hand.
struct LiveStreamsRows: View {
    @Binding var settings: LiveSettings
    /// Your own DID: you can't add yourself.
    let me: String?

    @State private var query = ""
    @State private var matches: [ActorResult] = []
    @State private var searchTask: Task<Void, Never>?
    @State private var adding = false
    @State private var problem: String?
    @State private var showingQuiet = false
    /// Who the DIDs are, as far as they've loaded.
    @State private var profiles: [String: ActorResult] = [:]

    var body: some View {
        Picker("People who go live", selection: Binding(
            get: { settings.level },
            set: { setLevel($0) }
        )) {
            Text("Off").tag("off")
            Text("Mutuals").tag("mutuals")
            Text("People you follow").tag("follows")
        }
        .pickerStyle(.menu)
        .task(id: settings.people.map(\.did) + settings.quietFollows) { await loadProfiles() }

        if !settings.quietFollows.isEmpty {
            DisclosureGroup(isExpanded: $showingQuiet) {
                ForEach(settings.quietFollows, id: \.self) { did in
                    ActorRow(actor: actor(did))
                }
            } label: {
                Text(quietTitle)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
        }

        HStack {
            TextField("Add someone by handle", text: $query)
                .autocorrectionDisabled()
                .textInputAutocapitalization(.never)
                .submitLabel(.done)
                .onSubmit { addTyped() }
                .onChange(of: query) { _, typed in search(typed) }
                .disabled(adding)
            if adding { ProgressView().controlSize(.small) }
        }

        ForEach(matches) { match in
            Button {
                Task { await add(match.did, known: match) }
            } label: {
                ActorRow(actor: match).contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .disabled(adding)
            .accessibilityHint("Notifies you when they go live")
        }

        if let problem {
            Text(problem)
                .font(.footnote)
                .foregroundStyle(.red)
        }

        ForEach(settings.people) { person in
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    ActorRow(actor: actor(person.did))
                    if person.pushOff {
                        Text("Asked for no notifications on their latest stream, so we won't send you any.")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
                Button {
                    Task { await remove(person) }
                } label: {
                    Image(systemName: "xmark.circle.fill")
                        .foregroundStyle(.tertiary)
                }
                .buttonStyle(.borderless)
                .accessibilityLabel("Remove @\(actor(person.did).handle)")
            }
        }
    }

    private var quietTitle: String {
        let n = settings.quietFollows.count
        let who = settings.level == "mutuals"
            ? (n == 1 ? "1 mutual" : "\(n) mutuals")
            : (n == 1 ? "1 person you follow" : "\(n) people you follow")
        return "\(who) asked for no notifications"
    }

    /// The account, or its DID while its profile isn't known.
    private func actor(_ did: String) -> ActorResult {
        profiles[did] ?? ActorResult(did: did, handle: did, displayName: nil, avatar: nil)
    }

    private func loadProfiles() async {
        let missing = (settings.people.map(\.did) + settings.quietFollows).filter { profiles[$0] == nil }
        guard !missing.isEmpty else { return }
        let found = await ActorSearch.profiles(dids: missing)
        profiles.merge(found) { _, new in new }
    }

    private func search(_ typed: String) {
        searchTask?.cancel()
        let trimmed = typed.trimmingCharacters(in: .whitespaces)
        if !trimmed.isEmpty { problem = nil }
        if trimmed.count < 2 || trimmed.hasPrefix("did:") {
            matches = []
            return
        }
        searchTask = Task {
            try? await Task.sleep(for: .milliseconds(250))
            if Task.isCancelled { return }
            let found = (try? await ActorSearch.typeahead(trimmed)) ?? []
            if Task.isCancelled { return }
            let added = Set(settings.people.map(\.did))
            matches = found.filter { !added.contains($0.did) && $0.did != me }
        }
    }

    /// Return pressed: a handle typed in full, for when the matches don't
    /// list it or couldn't load.
    private func addTyped() {
        let typed = ActorSearch.handle(from: query.trimmingCharacters(in: .whitespaces))
        guard !typed.isEmpty else { return }
        Task { await add(typed, known: matches.first { $0.handle == typed.lowercased() }) }
    }

    private func add(_ actor: String, known: ActorResult?) async {
        guard !adding else { return }
        adding = true
        defer { adding = false }
        problem = nil
        do {
            let person = try await APIClient.shared.addLivePerson(actor)
            if let known, known.did == person.did { profiles[person.did] = known }
            settings.people.removeAll { $0.did == person.did }
            settings.people.insert(person, at: 0)
            searchTask?.cancel()
            query = ""
            matches = []
        } catch APIError.httpError(404) {
            problem = "Couldn't find that account. Check the handle."
        } catch APIError.httpError(400) {
            problem = "That account can't be added."
        } catch APIError.httpError(409) {
            problem = "You've added as many people as you can. Remove someone first."
        } catch {
            problem = "Couldn't add them. Check your connection."
        }
    }

    private func remove(_ person: LiveSettings.Person) async {
        problem = nil
        do {
            try await APIClient.shared.removeLivePerson(person.did)
            settings.people.removeAll { $0.did == person.did }
        } catch {
            problem = "Couldn't remove them. Check your connection."
        }
    }

    private func setLevel(_ level: String) {
        let before = settings.level
        guard level != before else { return }
        settings.level = level
        settings.quietFollows = []
        problem = nil
        Task {
            do {
                try await APIClient.shared.setLiveLevel(level)
            } catch {
                // Not saved: show what is, unless a later change replaced it.
                if settings.level == level {
                    settings.level = before
                    problem = "Couldn't save. Check your connection."
                }
            }
            // Who asked for no notifications depends on the level.
            if let fresh = try? await APIClient.shared.getLiveSettings(), fresh.level == settings.level {
                settings.quietFollows = fresh.quietFollows
            }
        }
    }
}

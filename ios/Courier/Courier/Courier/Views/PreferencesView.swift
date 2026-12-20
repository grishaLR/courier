import SwiftUI
import AuthenticationServices

struct AppInfo: Codable, Identifiable {
    let collectionPrefix: String
    let appName: String
    let appUrl: String
    let category: String
    let description: String?
    let faviconUrl: String?
    let alternativeFor: String?
    /// Off until switched on (statuses from everyone you follow).
    var defaultOff: Bool? = nil

    var id: String { collectionPrefix + appUrl }
}

struct AppGroup: Codable, Identifiable {
    let category: String
    let apps: [AppInfo]

    var id: String { category }
}

struct UserAppsResponse: Codable {
    let yourApps: [AppGroup]
    let discoverApps: [AppGroup]
}

/// Apps outside the catalog that have notified you (GET /catalog/user/other-apps).
struct OtherAppsResponse: Codable {
    /// The switch for them all, as saved (on when never set).
    let enabled: Bool
    /// Its key in the per-app settings.
    let key: String
    let apps: [OtherApp]
}

struct OtherApp: Codable, Identifiable {
    /// The app's name for now: its collections' first two parts (com.example).
    let namespace: String
    let lastSeen: Int64
    let enabled: Bool
    var id: String { namespace }
}

enum AppTheme: String, CaseIterable {
    case system, light, dark

    var label: String {
        switch self {
        case .system: return "System"
        case .light: return "Light"
        case .dark: return "Dark"
        }
    }

    var colorScheme: ColorScheme? {
        switch self {
        case .system: return nil
        case .light: return .light
        case .dark: return .dark
        }
    }
}

/// The sections of Preferences. Only one is open at a time.
enum PrefSection: Hashable {
    case appearance, notificationTypes, bluesky, live, devices, connectedApps, blogs, threads, yourApps, discover, otherApps
}

struct PreferencesView: View {
    @EnvironmentObject var authManager: AuthManager
    @EnvironmentObject var statusMonitor: StatusMonitor
    @State private var showStatus = false
    @AppStorage("appTheme") private var appTheme: AppTheme = .system

    @State private var yourApps: [AppGroup] = []
    @State private var discoverApps: [AppGroup] = []
    @State private var appPrefs: [String: Bool] = [:]
    @State private var typePrefs = Preferences.default
    /// What loaded from the server. Nothing is saved before its load
    /// worked: saving the defaults shown meanwhile would overwrite what
    /// the person chose.
    @State private var typePrefsLoaded = false
    @State private var appPrefsLoaded = false
    /// Each kind of Bluesky notification's setting: "all", "follows" or
    /// "off". Nil until loaded (the section isn't shown before).
    @State private var blueskyPrefs: [String: String]?
    /// Whose live streams notify you. Nil until loaded, as above.
    @State private var liveSettings: LiveSettings?
    @State private var savingLiveLevel = false
    @State private var liveProblem: String?
    @State private var otherApps: OtherAppsResponse?
    @State private var openSection: PrefSection?
    @State private var userAppPrefixes: Set<String> = []
    @State private var preferredApps: [String: String] = [:] // prefix → appURL
    @State private var pickerPrefix: String?
    private let sharedLexicons: Set<String> = ["app.bsky", "community.lexicon.calendar"]
    @State private var blogSubs: [APIClient.BlogSub] = []
    @State private var isRefreshingBlogs = false
    @ObservedObject private var threadFollows = ThreadFollows.shared
    @State private var isLoading = true
    @State private var isSaving = false
    @State private var saved = false
    @State private var threadMessage: String?
    @State private var devices: [DeviceInfo] = []
    @State private var maxDevices = 10
    /// Devices a test is being sent to, or being removed.
    @State private var deviceBusy: Set<String> = []
    @State private var deviceMessage: String?
    @State private var removing: DeviceInfo?
    @State private var saveTask: Task<Void, Never>?
    @State private var connectable: [APIClient.ConnectableApp] = []
    @State private var connectingApp: String?
    @State private var connectError: String?
    @State private var confirmingDelete = false
    @State private var reporting = false
    @State private var deletingData = false
    @State private var deleteError: String?

    private let card = Color("CardColor")

    var body: some View {
        NavigationStack {
            Group {
                if isLoading {
                    OrbitLoader(avatarURL: authManager.activeAccount?.avatarURL,
                                label: "Loading preferences")
                } else {
                    List {
                        accountCard
                        statusRow

                        Section {
                            sectionHeader(.appearance, title: "Appearance", icon: "paintbrush.fill", tint: .indigo)
                            if openSection == .appearance {
                                Picker("Theme", selection: $appTheme) {
                                    ForEach(AppTheme.allCases, id: \.self) { theme in
                                        Text(theme.label).tag(theme)
                                    }
                                }
                                .pickerStyle(.segmented)
                            }
                        }
                        .listRowBackground(card)

                        Section {
                            sectionHeader(.notificationTypes, title: "Notification Types", icon: "bell.badge.fill", tint: .pink)
                            if openSection == .notificationTypes {
                                // Not until they've loaded: a change then couldn't be saved.
                                Group {
                                    Toggle("Likes", isOn: $typePrefs.likes)
                                    Toggle("Replies", isOn: $typePrefs.replies)
                                    Toggle("Reposts", isOn: $typePrefs.reposts)
                                    Toggle("Follows", isOn: $typePrefs.follows)
                                    Toggle("Mentions", isOn: $typePrefs.mentions)
                                    Toggle("Quotes", isOn: $typePrefs.quotes)
                                    Toggle("Other", isOn: $typePrefs.generic)
                                }
                                .disabled(!typePrefsLoaded)
                                if blueskyPrefs != nil {
                                    Text("Bluesky has its own settings, under Bluesky.")
                                        .font(.footnote)
                                        .foregroundStyle(.secondary)
                                }
                                if !typePrefsLoaded {
                                    Text("Couldn't load your settings. Close Preferences and try again.")
                                        .font(.footnote)
                                        .foregroundStyle(.secondary)
                                }
                            }
                        }
                        .tint(Color.accentColor)
                        .listRowBackground(card)

                        if let blueskyPrefs {
                            blueskySection(blueskyPrefs)
                        }

                        if let liveSettings {
                            liveSection(liveSettings)
                        }

                        Section {
                            sectionHeader(.devices, title: "Your Devices", icon: "iphone.gen3", tint: .blue,
                                          count: devices.count)
                            if openSection == .devices {
                                ForEach(devices) { device in
                                    deviceRow(device)
                                }
                            }
                        } footer: {
                            if openSection == .devices {
                                Text("Notifications go to every device you're signed in on, up to \(maxDevices). Removing one signs it out.")
                            }
                        }
                        .listRowBackground(card)

                        // Keep the section when loading failed, so the error (and,
                        // once fixed, Disconnect) can still be reached.
                        if !connectable.isEmpty || connectError != nil {
                            Section {
                                sectionHeader(.connectedApps, title: "Connected Apps", icon: "link", tint: .teal,
                                              count: connectable.filter(\.connected).count)
                                if openSection == .connectedApps {
                                    Text("These apps keep their data private, so Courier can only show their notifications if you connect them. Courier gets permission to receive notifications only, not to read your messages.")
                                        .font(.footnote)
                                        .foregroundStyle(.secondary)
                                    ForEach(connectable) { app in
                                        connectableRow(app)
                                    }
                                    if let connectError {
                                        Text(connectError)
                                            .font(.footnote)
                                            .foregroundStyle(.red)
                                    }
                                }
                            }
                            .listRowBackground(card)
                        }

                        Section {
                            sectionHeader(.blogs, title: "Blog Subscriptions", icon: "doc.text.fill", tint: .orange,
                                          count: blogSubs.count)
                            if openSection == .blogs {
                                if blogSubs.isEmpty {
                                    Text("No blog subscriptions found")
                                        .font(.footnote)
                                        .foregroundStyle(.secondary)
                                }
                                ForEach(blogSubs.indices, id: \.self) { index in
                                    blogRow(index)
                                }
                                Button {
                                    Task { await refreshBlogs() }
                                } label: {
                                    HStack(spacing: 6) {
                                        if isRefreshingBlogs {
                                            ProgressView().controlSize(.small)
                                        } else {
                                            Image(systemName: "arrow.clockwise")
                                        }
                                        Text(blogSubs.isEmpty ? "Discover Subscriptions" : "Refresh")
                                    }
                                    .font(.subheadline)
                                    .foregroundStyle(Color.accentColor)
                                }
                                .disabled(isRefreshingBlogs)
                            }
                        }
                        .listRowBackground(card)

                        Section {
                            sectionHeader(.threads, title: "Threads You Follow", icon: "bubble.left.and.bubble.right.fill",
                                          tint: .teal, count: threadFollows.follows.count)
                            if openSection == .threads {
                                if threadFollows.follows.isEmpty {
                                    Text("Follow a Bluesky conversation from your inbox: swipe right or press and hold a reply, mention or quote. Replies under it will notify you.")
                                        .font(.footnote)
                                        .foregroundStyle(.secondary)
                                }
                                ForEach(threadFollows.follows) { follow in
                                    threadRow(follow)
                                }
                            }
                        } footer: {
                            if openSection == .threads {
                                Text("\(threadFollows.follows.count) of \(threadFollows.max). A thread with no new replies under your post for 14 days is unfollowed on its own. Swipe left to silence one.")
                            }
                        }
                        .listRowBackground(card)

                        if !yourApps.isEmpty {
                            Section {
                                sectionHeader(.yourApps, title: "Apps You're On", icon: "square.grid.2x2.fill", tint: .blue,
                                              count: yourApps.flatMap(\.apps).count)
                                if openSection == .yourApps {
                                    ForEach(yourApps) { group in
                                        categoryLabel(group)
                                        ForEach(group.apps) { app in
                                            yourAppRow(app)
                                        }
                                    }
                                }
                            } footer: {
                                if openSection == .yourApps {
                                    Text("Swipe left on an app to remove it.")
                                }
                            }
                            .listRowBackground(card)
                        }

                        if !discoverApps.isEmpty {
                            Section {
                                sectionHeader(.discover, title: "Apps You Could Be On", icon: "sparkles", tint: .green,
                                              count: discoverApps.flatMap(\.apps).count)
                                if openSection == .discover {
                                    ForEach(discoverApps) { group in
                                        categoryLabel(group)
                                        ForEach(group.apps) { app in
                                            discoverAppRow(app)
                                        }
                                    }
                                }
                            }
                            .listRowBackground(card)
                        }

                        if let otherApps {
                            otherAppsSection(otherApps)
                        }

                        reportSection
                        deleteDataSection
                    }
                    .listStyle(.insetGrouped)
                    .listSectionSpacing(14)
                }
            }
            .scrollContentBackground(.hidden)
            .background(Color("BackgroundColor"))
            .sheet(isPresented: $reporting) {
                ReportConcernView()
            }
            .sheet(isPresented: $showStatus) {
                StatusView()
            }
            .navigationTitle("Preferences")
            .alert("Your Devices", isPresented: Binding(
                get: { deviceMessage != nil },
                set: { if !$0 { deviceMessage = nil } }
            )) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(deviceMessage ?? "")
            }
            .confirmationDialog(
                "Remove \(removing?.displayName ?? "this device")?",
                isPresented: Binding(get: { removing != nil }, set: { if !$0 { removing = nil } }),
                titleVisibility: .visible,
                presenting: removing
            ) { device in
                // The device comes from the dialog: removing may be
                // cleared as it closes, before this runs.
                Button("Remove", role: .destructive) {
                    Task { await remove(device) }
                }
            } message: { _ in
                Text("It stops getting notifications and is signed out of this account.")
            }
            .confirmationDialog(
                "Delete your Courier data?",
                isPresented: $confirmingDelete,
                titleVisibility: .visible
            ) {
                Button("Delete My Data", role: .destructive) {
                    Task { await deleteData() }
                }
            } message: {
                Text("Your inbox, settings, apps, followed threads and devices are deleted from Courier's servers, and \(authManager.handle.map { "@" + $0 } ?? "this account") is signed out on every device. Your ATProto account and posts aren't touched. You can sign in again any time to start fresh.")
            }
            .alert("Couldn't delete your data", isPresented: Binding(
                get: { deleteError != nil },
                set: { if !$0 { deleteError = nil } }
            )) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(deleteError ?? "")
            }
            .alert("Threads", isPresented: Binding(
                get: { threadMessage != nil },
                set: { if !$0 { threadMessage = nil } }
            )) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(threadMessage ?? "")
            }
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) {
                    AccountMenu()
                }
            }
            .onChange(of: typePrefs) { _, _ in
                saveTask?.cancel()
                saveTask = Task { await save() }
            }
            .onChange(of: appPrefs) { _, _ in
                saveTask?.cancel()
                saveTask = Task { await save() }
            }
            .sheet(isPresented: Binding(
                get: { pickerPrefix != nil },
                set: { if !$0 { pickerPrefix = nil } }
            )) {
                if let prefix = pickerPrefix {
                    PreferredAppSheet(
                        collectionPrefix: prefix,
                        currentAppURL: preferredApps[prefix],
                        did: authManager.did ?? ""
                    ) { selectedApp in
                        // Save preferred app
                        preferredApps[prefix] = selectedApp.appUrl
                        Task {
                            guard let did = authManager.did else { return }
                            try? await APIClient.shared.setPreferredApps(did: did, prefs: preferredApps)
                        }
                    }
                }
            }
            .task {
                await loadData()
            }
        }
    }

    /// Which account these settings belong to.
    /// Opens the service status screen, with its test notification.
    private var statusRow: some View {
        Section {
            Button {
                showStatus = true
            } label: {
                HStack(spacing: 12) {
                    Image(systemName: "waveform.path.ecg")
                        .font(.system(size: 14, weight: .semibold))
                        .foregroundStyle(.white)
                        .frame(width: 28, height: 28)
                        .background(RoundedRectangle(cornerRadius: 7).fill(Color.teal))
                    VStack(alignment: .leading, spacing: 1) {
                        Text("Service status").foregroundStyle(.primary)
                        Text(statusSummary).font(.footnote).foregroundStyle(.secondary)
                    }
                    Spacer()
                    Circle().fill(statusColor).frame(width: 9, height: 9)
                    Image(systemName: "chevron.right")
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(.tertiary)
                }
            }
            .accessibilityHint("Shows whether Courier's services are working, and sends a test notification")
        }
        .listRowBackground(card)
    }

    private var statusSummary: String {
        if statusMonitor.unreachable { return "Can't reach Courier" }
        switch statusMonitor.status?.state {
        case "ok": return "Everything's working · send a test"
        case "down": return "Notifications are delayed"
        case "degraded": return statusMonitor.status?.hasBanner == true ? "Notifications may be late" : "Partly working"
        default: return "Checking…"
        }
    }

    private var statusColor: Color {
        if statusMonitor.unreachable { return .orange }
        switch statusMonitor.status?.state {
        case "ok": return .green
        case "down": return .red
        case "degraded": return .orange
        default: return .secondary
        }
    }

    private var accountCard: some View {
        Section {
            HStack(spacing: 12) {
                AccountAvatar(account: authManager.activeAccount, size: 44)
                VStack(alignment: .leading, spacing: 2) {
                    Text("@\(authManager.handle ?? "")")
                        .font(.headline)
                        .lineLimit(1)
                    Text(authManager.accounts.count > 1
                         ? "Settings for this account. Switch accounts at the top right."
                         : "Settings for this account")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
            .padding(.vertical, 2)
            .accessibilityElement(children: .combine)
            .accessibilityLabel("Editing preferences for @\(authManager.handle ?? "")")
        }
        .listRowBackground(card)
    }

    /// Reporting a concern without leaving the app: Google Play's child
    /// safety standards ask for this.
    private var reportSection: some View {
        Section {
            Button {
                reporting = true
            } label: {
                Label("Report a Concern", systemImage: "exclamationmark.bubble")
            }
            .foregroundStyle(.primary)
        } footer: {
            Text("Tell the people who run Courier about abuse, a child safety concern or a problem with the app.")
        }
        .listRowBackground(card)
    }

    /// Deleting everything Courier keeps, from every device: the App Store
    /// and Google Play ask for this in the app itself.
    private var deleteDataSection: some View {
        Section {
            Button(role: .destructive) {
                confirmingDelete = true
            } label: {
                HStack {
                    Label("Delete My Courier Data", systemImage: "trash")
                    Spacer()
                    if deletingData { ProgressView() }
                }
            }
            .disabled(deletingData)
        } footer: {
            Text("Deletes your inbox, settings and devices from Courier's servers and signs you out everywhere. Your ATProto account isn't affected.")
        }
        .listRowBackground(card)
    }

    private func deleteData() async {
        deletingData = true
        defer { deletingData = false }
        do {
            try await authManager.deleteAccountData()
        } catch APIError.httpError(401) {
            // Also what a retry gets when the delete went through but its
            // answer was lost: the delete ends the session. Either way,
            // signing in again shows which it was.
            deleteError = "Your session has ended, so Courier can't confirm the delete. Sign out and sign in again: if your inbox and settings are still there, delete your data again."
        } catch {
            deleteError = "Your data is still there. Check your connection and try again."
        }
    }

    /// The tappable first row of a section. Opening one section closes the
    /// one that was open.
    private func sectionHeader(_ section: PrefSection, title: String, icon: String, tint: Color, count: Int = 0) -> some View {
        let isOpen = openSection == section
        return Button {
            withAnimation(.snappy(duration: 0.25)) {
                openSection = isOpen ? nil : section
            }
        } label: {
            HStack(spacing: 12) {
                Image(systemName: icon)
                    .font(.system(size: 14, weight: .semibold))
                    .foregroundStyle(.white)
                    .frame(width: 30, height: 30)
                    .background(tint.gradient, in: RoundedRectangle(cornerRadius: 7))
                Text(title)
                    .font(.body.weight(.semibold))
                    .foregroundStyle(.primary)
                Spacer()
                if count > 0 {
                    Text("\(count)")
                        .font(.subheadline)
                        .foregroundStyle(.secondary)
                        .monospacedDigit()
                }
                Image(systemName: "chevron.right")
                    .font(.footnote.weight(.semibold))
                    .foregroundStyle(.tertiary)
                    .rotationEffect(.degrees(isOpen ? 90 : 0))
            }
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .accessibilityAddTraits(.isHeader)
        .accessibilityValue(isOpen ? "Expanded" : "Collapsed")
    }

    /// A category name above its apps inside an open section.
    private func categoryLabel(_ group: AppGroup) -> some View {
        Text(group.category.uppercased())
            .font(.caption.weight(.semibold))
            .foregroundStyle(.secondary)
            .tracking(0.5)
            .padding(.top, 6)
            .listRowSeparator(.hidden, edges: .bottom)
            .accessibilityAddTraits(.isHeader)
    }

    private func yourAppRow(_ app: AppInfo) -> some View {
        HStack(spacing: 12) {
            AppLabelView(
                app: app,
                hasAlternatives: sharedLexicons.contains(app.collectionPrefix) || sharedLexicons.contains(app.alternativeFor ?? ""),
                onPickAlternative: { pickerPrefix = app.alternativeFor ?? app.collectionPrefix }
            )
            Spacer(minLength: 8)
            Toggle("Notifications from \(app.appName)", isOn: Binding(
                get: { appPrefs[app.collectionPrefix] ?? !(app.defaultOff ?? false) },
                set: { appPrefs[app.collectionPrefix] = $0 }
            ))
            .labelsHidden()
            .tint(Color.accentColor)
        }
        .swipeActions(edge: .trailing, allowsFullSwipe: false) {
            Button("Remove", role: .destructive) {
                Task { await unpinApp(app) }
            }
        }
        .contextMenu {
            Button("Remove from My Apps", systemImage: "minus.circle", role: .destructive) {
                Task { await unpinApp(app) }
            }
        }
    }

    /// The kinds of Bluesky notification, as Bluesky's own settings have
    /// them, each from everyone, only people you follow, or no one.
    private static let blueskyKinds: [(key: String, title: String)] = [
        ("like", "Likes"), ("likeViaRepost", "Likes on your reposts"),
        ("repost", "Reposts"), ("repostViaRepost", "Reposts of your reposts"),
        ("follow", "Follows"), ("reply", "Replies"), ("mention", "Mentions"), ("quote", "Quotes"),
    ]

    private func blueskySection(_ prefs: [String: String]) -> some View {
        Section {
            sectionHeader(.bluesky, title: "Bluesky", icon: "bubble.left.fill", tint: .blue)
            if openSection == .bluesky {
                // The kinds the server gives: likes and reposts of your
                // reposts only once Bluesky is connected.
                ForEach(Self.blueskyKinds.filter { prefs[$0.key] != nil }, id: \.key) { kind in
                    Picker(kind.title, selection: Binding(
                        get: { prefs[kind.key] ?? "all" },
                        set: { level in setBluesky(kind.key, to: level) }
                    )) {
                        Text("Everyone").tag("all")
                        Text("People you follow").tag("follows")
                        Text("Off").tag("off")
                    }
                    .pickerStyle(.menu)
                }
            }
        } footer: {
            if openSection == .bluesky {
                Text("Who each kind of Bluesky notification comes from. Off stops its pushes and keeps it out of your inbox.")
            }
        }
        .tint(Color.accentColor)
        .listRowBackground(card)
    }

    private func liveSection(_ settings: LiveSettings) -> some View {
        Section {
            sectionHeader(.live, title: "Live Streams", icon: "dot.radiowaves.left.and.right", tint: .red,
                          count: settings.people.count)
            if openSection == .live {
                LiveStreamsRows(
                    settings: Binding(get: { liveSettings ?? settings }, set: { liveSettings = $0 }),
                    me: authManager.did,
                    levelProblem: liveProblem,
                    onPickLevel: setLiveLevel
                )
            }
        } footer: {
            if openSection == .live {
                Text("Tells you when someone goes live on Stream.place. People you add notify you whatever you pick above. Streamers can ask for no notifications, and Courier respects that.")
            }
        }
        .tint(Color.accentColor)
        .listRowBackground(card)
    }

    /// Shows the level picked and saves it. One save runs at a time, and it
    /// goes on until what's shown is what's saved, so quick changes can't
    /// land out of order. Here, not in the rows: closing the section
    /// mid-save mustn't start a second one.
    private func setLiveLevel(_ level: String) {
        guard let before = liveSettings?.level, level != before else { return }
        liveSettings?.level = level
        liveSettings?.quietFollows = []
        liveProblem = nil
        guard !savingLiveLevel else { return }
        savingLiveLevel = true
        // This account's, whichever is active by the time it's sent.
        let token = authManager.sessionToken
        Task {
            defer { savingLiveLevel = false }
            var saved = before
            while let sending = liveSettings?.level {
                var failed = false
                do {
                    try await APIClient.shared.setLiveLevel(sending, sessionToken: token)
                    saved = sending
                } catch {
                    failed = true
                }
                // What the server has, failed or not (its answer may be
                // what was lost); and who asked for no notifications
                // depends on the level.
                let fresh = try? await APIClient.shared.getLiveSettings(sessionToken: token)
                if liveSettings?.level != sending { continue } // changed meanwhile
                let level = fresh?.level ?? saved
                liveSettings?.level = level
                if let fresh { liveSettings?.quietFollows = fresh.quietFollows }
                if failed && level != sending { liveProblem = "Couldn't save. Check your connection." }
                return
            }
        }
    }

    private func setBluesky(_ kind: String, to level: String) {
        let before = blueskyPrefs?[kind]
        blueskyPrefs?[kind] = level
        Task {
            do {
                try await APIClient.shared.setBlueskyPreference(kind, to: level)
            } catch {
                // Not saved: show what is, unless a later change replaced it.
                if blueskyPrefs?[kind] == level {
                    blueskyPrefs?[kind] = before
                }
            }
        }
    }

    /// Apps outside the catalog: one switch for them all, then each one
    /// that has notified you. Their switches are saved with the rest.
    private func otherAppsSection(_ other: OtherAppsResponse) -> some View {
        let allOn = Binding(
            get: { appPrefs[other.key] ?? other.enabled },
            set: { appPrefs[other.key] = $0 }
        )
        return Section {
            sectionHeader(.otherApps, title: "Other Apps", icon: "questionmark.app.fill", tint: .gray,
                          count: other.apps.count)
            if openSection == .otherApps {
                Toggle(isOn: allOn) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text("Apps not in Courier's list")
                        Text("The apps above keep their own switches.")
                            .font(.footnote)
                            .foregroundStyle(.secondary)
                    }
                }
                .tint(Color.accentColor)
                ForEach(other.apps) { app in
                    HStack(spacing: 12) {
                        VStack(alignment: .leading, spacing: 2) {
                            Text(app.namespace)
                                .font(.body.monospaced())
                            Text("Last notified you \(Date(timeIntervalSince1970: TimeInterval(app.lastSeen)).formatted(.relative(presentation: .named)))")
                                .font(.footnote)
                                .foregroundStyle(.secondary)
                        }
                        Spacer(minLength: 8)
                        Toggle("Notifications from \(app.namespace)", isOn: Binding(
                            get: { appPrefs[app.namespace] ?? allOn.wrappedValue },
                            set: { appPrefs[app.namespace] = $0 }
                        ))
                        .labelsHidden()
                        .tint(Color.accentColor)
                    }
                }
            }
        } footer: {
            if openSection == .otherApps {
                Text(other.apps.isEmpty
                     ? "Apps outside Courier's list show here once they notify you, each with its own switch."
                     : "Each app's own switch wins over the one for them all.")
            }
        }
        .listRowBackground(card)
    }

    private func discoverAppRow(_ app: AppInfo) -> some View {
        HStack(spacing: 12) {
            AppLabelView(app: app)
            Spacer(minLength: 8)
            Button("Add") {
                Task { await pinApp(app) }
            }
            .buttonStyle(.bordered)
            .buttonBorderShape(.capsule)
            .controlSize(.small)
            .tint(Color.accentColor)
            .accessibilityLabel("Add \(app.appName)")
        }
    }

    private func deviceRow(_ device: DeviceInfo) -> some View {
        HStack(spacing: 12) {
            Image(systemName: device.symbol)
                .font(.title3)
                .foregroundStyle(.secondary)
                .frame(width: 28)
            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Text(device.displayName)
                        .font(.body)
                        .lineLimit(1)
                    if device.current {
                        Text("This device")
                            .font(.caption2.weight(.semibold))
                            .foregroundStyle(Color.accentColor)
                    }
                }
                Text(device.canPush
                     ? "Active \(device.lastSeenDate.formatted(.relative(presentation: .named)))"
                     : "Notifications off")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
            Spacer()
            if deviceBusy.contains(device.id) {
                ProgressView().controlSize(.small)
            } else if device.canPush {
                Button("Test") { Task { await test(device) } }
                    .font(.footnote.weight(.semibold))
                    .buttonStyle(.borderless)
            }
        }
        .swipeActions(edge: .trailing, allowsFullSwipe: false) {
            if !device.current {
                Button("Remove", role: .destructive) { removing = device }
            }
        }
        .contextMenu {
            if device.canPush {
                Button("Send Test Notification", systemImage: "bell") { Task { await test(device) } }
            }
            if !device.current {
                Button("Remove", systemImage: "trash", role: .destructive) { removing = device }
            }
        }
    }

    private func loadDevices() async {
        if let list = try? await APIClient.shared.listDevices() {
            devices = list.devices
            maxDevices = list.max
        }
    }

    private func test(_ device: DeviceInfo) async {
        deviceBusy.insert(device.id)
        defer { deviceBusy.remove(device.id) }
        do {
            let result = try await APIClient.shared.sendTestPush(deviceID: device.current ? nil : device.id)
            deviceMessage = result.sent
                ? "Sent to \(device.current ? "this device" : device.displayName). It should arrive in a few seconds."
                : (result.error ?? "It couldn't be sent.")
        } catch {
            deviceMessage = "Couldn't reach Courier to send it. Check your connection and try again."
        }
    }

    private func remove(_ device: DeviceInfo) async {
        deviceBusy.insert(device.id)
        defer { deviceBusy.remove(device.id) }
        do {
            try await APIClient.shared.removeDevice(id: device.id)
            devices.removeAll { $0.id == device.id }
        } catch APIError.httpError(404) {
            devices.removeAll { $0.id == device.id }
        } catch {
            deviceMessage = "Couldn't remove it. Try again."
        }
    }

    private func threadRow(_ follow: ThreadFollow) -> some View {
        Button {
            DeepLinkHandler.open(atURI: follow.root)
        } label: {
            VStack(alignment: .leading, spacing: 2) {
                Text(follow.title.flatMap { $0.isEmpty ? nil : $0 } ?? "A thread on Bluesky")
                    .font(.body)
                    .foregroundStyle(.primary)
                    .lineLimit(2)
                if let date = follow.lastActivityDate {
                    Text("Last reply \(date.formatted(.relative(presentation: .named)))")
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                }
            }
        }
        .buttonStyle(.plain)
        .swipeActions(edge: .trailing, allowsFullSwipe: true) {
            Button("Silence", role: .destructive) {
                Task { threadMessage = await threadFollows.silence(root: follow.root) }
            }
        }
        .contextMenu {
            Button("Silence thread", systemImage: "bell.slash", role: .destructive) {
                Task { threadMessage = await threadFollows.silence(root: follow.root) }
            }
        }
    }

    private func blogRow(_ index: Int) -> some View {
        HStack(spacing: 12) {
            blogIcon(blogSubs[index])
                .frame(width: 32, height: 32)
                .clipShape(RoundedRectangle(cornerRadius: 7))
            VStack(alignment: .leading, spacing: 2) {
                Button {
                    if let webUrl = blogSubs[index].webUrl, let url = URL(string: webUrl) {
                        UIApplication.shared.open(url)
                    }
                } label: {
                    Text(blogSubs[index].blogName.isEmpty ? "Untitled Blog" : blogSubs[index].blogName)
                        .font(.body)
                        .foregroundStyle(.primary)
                        .lineLimit(1)
                }
                .buttonStyle(.plain)
                Text(blogSubs[index].platform.capitalized)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
            Spacer(minLength: 8)
            Toggle("Notifications from \(blogSubs[index].blogName)", isOn: Binding(
                get: { blogSubs[index].enabled },
                set: { enabled in
                    blogSubs[index].enabled = enabled
                    let sub = blogSubs[index]
                    Task {
                        try? await APIClient.shared.setBlogPref(publicationUri: sub.publicationUri, enabled: sub.enabled)
                    }
                }
            ))
            .labelsHidden()
            .tint(Color.accentColor)
        }
    }

    @ViewBuilder
    private func blogIcon(_ sub: APIClient.BlogSub) -> some View {
        if let iconUrl = sub.iconUrl, !iconUrl.isEmpty,
           let url = URL(string: iconUrl) {
            AsyncImage(url: url) { image in
                image.resizable().scaledToFill()
            } placeholder: {
                platformIcon(sub.platform)
            }
        } else {
            platformIcon(sub.platform)
        }
    }

    @ViewBuilder
    private func platformIcon(_ platform: String) -> some View {
        let (icon, color): (String, Color) = switch platform {
        case "leaflet": ("leaf.fill", .green)
        case "standard": ("doc.text.fill", .blue)
        case "whitewind": ("wind", .cyan)
        case "pckt": ("bookmark.fill", .orange)
        default: ("doc.text.fill", .gray)
        }
        RoundedRectangle(cornerRadius: 6)
            .fill(color.opacity(0.15))
            .overlay {
                Image(systemName: icon)
                    .font(.system(size: 14))
                    .foregroundStyle(color)
            }
    }

    private func refreshBlogs() async {
        isRefreshingBlogs = true
        do {
            blogSubs = try await APIClient.shared.refreshBlogSubs()
        } catch {}
        isRefreshingBlogs = false
    }

    @ViewBuilder
    private func connectableRow(_ app: APIClient.ConnectableApp) -> some View {
        HStack(spacing: 12) {
            Group {
                if let icon = app.faviconUrl, let url = URL(string: icon) {
                    AsyncImage(url: url) { image in
                        image.resizable().scaledToFill()
                    } placeholder: {
                        RoundedRectangle(cornerRadius: 6).fill(Color.gray.opacity(0.15))
                    }
                } else {
                    RoundedRectangle(cornerRadius: 6).fill(Color.gray.opacity(0.15))
                }
            }
            .frame(width: 32, height: 32)
            .clipShape(RoundedRectangle(cornerRadius: 7))

            VStack(alignment: .leading, spacing: 2) {
                Text(app.appName)
                Text(app.connected ? "Connected" : "Not connected")
                    .font(.footnote)
                    .foregroundStyle(.secondary)
            }
            Spacer()
            if connectingApp == app.app {
                ProgressView()
            } else if app.connected {
                Button("Disconnect", role: .destructive) {
                    Task { await disconnect(app) }
                }
                .buttonStyle(.borderless)
            } else {
                Button("Connect") {
                    Task { await connect(app) }
                }
                .buttonStyle(.borderedProminent)
                .controlSize(.small)
            }
        }
    }

    private func connect(_ app: APIClient.ConnectableApp) async {
        connectingApp = app.app
        connectError = nil
        defer { connectingApp = nil }
        do {
            switch try await OAuthService.shared.connectApp(app.app) {
            case .connected:
                break
            case .failed(let message):
                connectError = message
            }
        } catch {
            // Closing the sign-in sheet is not an error worth showing.
            if (error as? ASWebAuthenticationSessionError)?.code != .canceledLogin {
                connectError = Self.isUnauthorized(error) ? Self.sessionExpired : "Couldn't connect \(app.appName)."
            }
        }
        await reloadConnections()
    }

    private func disconnect(_ app: APIClient.ConnectableApp) async {
        connectingApp = app.app
        connectError = nil
        defer { connectingApp = nil }
        do {
            try await APIClient.shared.disconnect(app: app.app)
        } catch {
            connectError = Self.isUnauthorized(error) ? Self.sessionExpired : "Couldn't disconnect \(app.appName)."
        }
        await reloadConnections()
    }

    private static let sessionExpired = "Your session has expired. Sign out and sign in again."

    private static func isUnauthorized(_ error: Error) -> Bool {
        if case .httpError(401) = error as? APIError { return true }
        return false
    }

    /// Reloads the connectable apps, keeping the current list if that fails.
    private func reloadConnections() async {
        do {
            connectable = try await APIClient.shared.listConnections()
        } catch {
            if Self.isUnauthorized(error) {
                connectError = Self.sessionExpired
                openSection = .connectedApps
            } else if connectable.isEmpty {
                connectError = "Couldn't load connected apps."
            }
        }
    }

    private func pinApp(_ app: AppInfo) async {
        guard let did = authManager.did else { return }

        // Call API
        do {
            var req = try await APIClient.shared.makeRequest("/catalog/user/pin", method: "POST")
            req.addValue(did, forHTTPHeaderField: "X-DID")
            req.httpBody = try JSONEncoder().encode(["collectionPrefix": app.collectionPrefix])
            let (_, _) = try await URLSession.shared.data(for: req)
        } catch {
        }

        // Update local state
        appPrefs[app.collectionPrefix] = true

        for i in discoverApps.indices {
            discoverApps[i] = AppGroup(
                category: discoverApps[i].category,
                apps: discoverApps[i].apps.filter { $0.collectionPrefix != app.collectionPrefix }
            )
        }
        discoverApps.removeAll { $0.apps.isEmpty }

        if let idx = yourApps.firstIndex(where: { $0.category == app.category }) {
            var apps = yourApps[idx].apps
            apps.append(app)
            yourApps[idx] = AppGroup(category: app.category, apps: apps)
        } else {
            yourApps.append(AppGroup(category: app.category, apps: [app]))
        }
    }

    private func unpinApp(_ app: AppInfo) async {
        guard let did = authManager.did else { return }

        // Call API
        do {
            var req = try await APIClient.shared.makeRequest("/catalog/user/pin", method: "DELETE")
            req.addValue(did, forHTTPHeaderField: "X-DID")
            req.httpBody = try JSONEncoder().encode(["collectionPrefix": app.collectionPrefix])
            let (_, _) = try await URLSession.shared.data(for: req)
        } catch {
        }

        // Update local state
        appPrefs[app.collectionPrefix] = false

        for i in yourApps.indices {
            yourApps[i] = AppGroup(
                category: yourApps[i].category,
                apps: yourApps[i].apps.filter { $0.collectionPrefix != app.collectionPrefix }
            )
        }
        yourApps.removeAll { $0.apps.isEmpty }

        if let idx = discoverApps.firstIndex(where: { $0.category == app.category }) {
            var apps = discoverApps[idx].apps
            apps.append(app)
            discoverApps[idx] = AppGroup(category: app.category, apps: apps)
        } else {
            discoverApps.append(AppGroup(category: app.category, apps: [app]))
        }
    }

    private func loadData() async {
        guard let did = authManager.did else { return }
        isLoading = true
        // The notification types as saved (not the defaults).
        if let saved: Preferences = try? await APIClient.shared.get("/preferences") {
            typePrefs = saved
            typePrefsLoaded = true
        }
        blueskyPrefs = try? await APIClient.shared.get("/preferences/bluesky")
        liveSettings = try? await APIClient.shared.getLiveSettings()
        do {
            let response: UserAppsResponse = try await APIClient.shared.get("/catalog/user?actor=\(did)")
            yourApps = response.yourApps
            discoverApps = response.discoverApps

            // Track which prefixes are the user's apps
            userAppPrefixes = Set(yourApps.flatMap { $0.apps.map(\.collectionPrefix) })

            let prefs: [String: Bool] = try await APIClient.shared.get("/catalog/user/prefs?did=\(did)")
            appPrefs = prefs
            appPrefsLoaded = true
            otherApps = try? await APIClient.shared.get("/catalog/user/other-apps")

            preferredApps = try await APIClient.shared.getPreferredApps(did: did)

            // Discover apps default to off (only if not already in saved prefs)
            for group in discoverApps {
                for app in group.apps {
                    if appPrefs[app.collectionPrefix] == nil {
                        appPrefs[app.collectionPrefix] = false
                    }
                }
            }

            // Apps that push to Courier (e.g. Colibri)
            await reloadConnections()

            // Load blog subscriptions
            blogSubs = (try? await APIClient.shared.getBlogSubs()) ?? []
            await threadFollows.load()
        } catch {
        }
        // Outside the catalog's do: its failure doesn't hide the devices.
        await loadDevices()
        isLoading = false
    }

    private func save() async {
        guard let did = authManager.did else { return }
        isSaving = true
        saved = false
        do {
            // Save type preferences
            if typePrefsLoaded {
                try await APIClient.shared.updatePreferences(did: did, preferences: typePrefs)
                // Bluesky's follow these until one of its own is saved.
                if let bluesky: [String: String] = try? await APIClient.shared.get("/preferences/bluesky") {
                    blueskyPrefs = bluesky
                }
            }

            // Save app preferences
            guard appPrefsLoaded else { isSaving = false; return }
            var req = try await APIClient.shared.makeRequest("/catalog/user/prefs", method: "PUT")
            req.addValue(did, forHTTPHeaderField: "X-DID")
            req.httpBody = try JSONEncoder().encode(appPrefs)
            let (_, _) = try await URLSession.shared.data(for: req)

            saved = true
            try? await Task.sleep(for: .seconds(2))
            saved = false
        } catch {
        }
        isSaving = false
    }
}

/// An app's icon, name and description. Tapping the name opens the app.
struct AppLabelView: View {
    let app: AppInfo
    var hasAlternatives: Bool = false
    var onPickAlternative: (() -> Void)? = nil

    var body: some View {
        HStack(spacing: 12) {
            if let faviconUrl = app.faviconUrl, !faviconUrl.isEmpty,
               let url = URL(string: faviconUrl) {
                AsyncImage(url: url) { image in
                    image.resizable().scaledToFit()
                } placeholder: {
                    appInitial
                }
                .frame(width: 32, height: 32)
                .clipShape(RoundedRectangle(cornerRadius: 7))
            } else {
                appInitial
            }

            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 6) {
                    Button {
                        if let url = URL(string: app.appUrl) {
                            UIApplication.shared.open(url)
                        }
                    } label: {
                        Text(app.appName)
                            .font(.body)
                            .foregroundStyle(.primary)
                            .lineLimit(1)
                    }
                    .buttonStyle(.plain)
                    if hasAlternatives {
                        Button {
                            onPickAlternative?()
                        } label: {
                            Image(systemName: "arrow.triangle.2.circlepath")
                                .font(.caption.weight(.semibold))
                                .foregroundStyle(Color.accentColor)
                        }
                        .buttonStyle(.plain)
                        .accessibilityLabel("Choose which app opens \(app.appName) notifications")
                    }
                }
                if let desc = app.description, !desc.isEmpty {
                    Text(desc)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
        }
    }

    private var appInitial: some View {
        RoundedRectangle(cornerRadius: 7)
            .fill(.quaternary)
            .frame(width: 32, height: 32)
            .overlay {
                Text(String(app.appName.prefix(1)).uppercased())
                    .font(.subheadline.bold())
                    .foregroundStyle(.secondary)
            }
    }
}

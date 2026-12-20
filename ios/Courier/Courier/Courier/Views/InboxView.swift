import SwiftUI

struct InboxView: View {
    @EnvironmentObject var authManager: AuthManager
    @EnvironmentObject var statusMonitor: StatusMonitor
    @State private var showStatus = false
    @StateObject private var stream = NotificationStream()

    @State private var notifications: [CourierNotification] = []
    @State private var isLoading = false
    @State private var suggestionCollection: String?
    @State private var showClearConfirm = false
    @State private var selectedFilter: String? = nil // nil = "All"
    @State private var loadingDetails: Set<String> = [] // URIs being filled in
    @State private var detailsUnavailable: Set<String> = [] // tried; still missing
    @State private var detailsBusy: Set<String> = [] // hit Courier's rate limit
    @State private var catchupWindow: CatchupWindow?
    @State private var checkingCatchup = false
    @State private var catchupNote: String?
    @State private var showAllNotices = false
    @State private var expandedRows: Set<String> = [] // notification ids
    @State private var rowDetails: [String: NotificationDetails] = [:] // by uri
    @State private var loadingMore: Set<String> = [] // uris
    @State private var refetchDetails: Set<String> = [] // uris whose fetch partly failed
    @State private var loadingAllDetails = false
    @ObservedObject private var threadFollows = ThreadFollows.shared
    @State private var threadMessage: String?

    /// Unique app names from current notifications for filter tabs
    private var appFilters: [String] {
        let names = Set(notifications.compactMap { $0.appName })
        return names.sorted()
    }

    private var filteredNotifications: [CourierNotification] {
        guard let filter = selectedFilter else { return notifications }
        return notifications.filter { $0.appName == filter }
    }

    /// The rows: likes and the like on one post, or follows in one app,
    /// grouped (see InboxGrouping).
    private var entries: [InboxEntry] { InboxGrouping.group(filteredNotifications) }

    @ViewBuilder
    private func row(_ entry: InboxEntry) -> some View {
        if entry.isGroup {
            GroupedNotificationRow(
                entry: entry,
                expanded: expandedRows.contains(entry.id),
                onToggleMore: {
                    withAnimation(.easeInOut(duration: 0.2)) {
                        if expandedRows.contains(entry.id) { expandedRows.remove(entry.id) } else { expandedRows.insert(entry.id) }
                    }
                },
                onOpenPerson: openPerson
            )
        } else {
            let notif = entry.newest
            NotificationRow(
                notification: notif,
                loadingDetails: loadingDetails.contains(notif.uri),
                detailsUnavailable: detailsUnavailable.contains(notif.uri),
                detailsBusy: detailsBusy.contains(notif.uri),
                onLoadDetails: { Task { await loadDetails(notif) } },
                expanded: expandedRows.contains(notif.id),
                details: rowDetails[notif.uri],
                loadingMore: loadingMore.contains(notif.uri),
                onToggleMore: { Task { await toggleMore(notif) } },
                onOpenMedia: { open(notif) },
                threadFollowed: threadFollows.isFollowed(notif),
                threadBusy: threadFollows.isBusy(notif),
                onToggleThread: { Task { threadMessage = await threadFollows.toggle(notif) } }
            )
        }
    }

    var body: some View {
        NavigationStack {
            VStack(spacing: 0) {
                noticeArea

                // Filter bar
                if !notifications.isEmpty && !appFilters.isEmpty {
                    ScrollView(.horizontal, showsIndicators: false) {
                        HStack(spacing: 8) {
                            FilterChip(label: "All", isSelected: selectedFilter == nil) {
                                selectedFilter = nil
                            }
                            ForEach(appFilters, id: \.self) { app in
                                FilterChip(label: app, isSelected: selectedFilter == app) {
                                    selectedFilter = app
                                }
                            }
                        }
                        .padding(.horizontal)
                        .padding(.vertical, 8)
                    }
                    Divider()
                }

                // Content
                Group {
                    if isLoading && notifications.isEmpty {
                        OrbitLoader(avatarURL: authManager.activeAccount?.avatarURL,
                                    label: "Loading notifications")
                    } else if notifications.isEmpty {
                        ContentUnavailableView(
                            "No Notifications",
                            systemImage: "bell.slash",
                            description: Text("Notifications will appear here when someone interacts with your posts.")
                        )
                    } else if filteredNotifications.isEmpty {
                        ContentUnavailableView(
                            "No \(selectedFilter ?? "") Notifications",
                            systemImage: "bell.slash",
                            description: Text("No notifications from this app yet.")
                        )
                    } else {
                        List {
                            ForEach(entries) { entry in
                                row(entry)
                                    .onTapGesture { open(entry.newest) }
                                    .listRowBackground(Color("BackgroundColor"))
                                    .swipeActions(edge: .leading, allowsFullSwipe: true) {
                                        threadAction(entry.newest)
                                    }
                                    .contextMenu {
                                        threadAction(entry.newest)
                                    }
                            }
                            .onDelete { indexSet in
                                // A grouped row goes with everything in it.
                                let all = entries
                                let toDelete = indexSet.flatMap { all[$0].members }
                                let ids = Set(toDelete.map(\.id))
                                notifications.removeAll { ids.contains($0.id) }
                                Task {
                                    for notif in toDelete {
                                        try? await APIClient.shared.deleteNotification(uri: notif.uri)
                                    }
                                    await NotificationCache.shared.save(notifications)
                                }
                            }
                        }
                        .listStyle(.plain)
                        .scrollContentBackground(.hidden)
                        .refreshable {
                            await loadNotifications()
                        }
                    }
                }
            }
            .background(Color("BackgroundColor"))
            .navigationTitle("Inbox")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .navigationBarLeading) {
                    if !notifications.isEmpty {
                        Button {
                            showClearConfirm = true
                        } label: {
                            Image(systemName: "trash")
                        }
                    }
                }
                ToolbarItem(placement: .navigationBarTrailing) {
                    AccountMenu()
                }
            }
            .sheet(isPresented: $showStatus) {
                StatusView()
            }
            .alert("Threads", isPresented: Binding(
                get: { threadMessage != nil },
                set: { if !$0 { threadMessage = nil } }
            )) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(threadMessage ?? "")
            }
            .alert("Clear Notifications", isPresented: $showClearConfirm) {
                Button("Clear All", role: .destructive) {
                    Task {
                        await NotificationCache.shared.clear()
                        try? await APIClient.shared.clearNotifications()
                        notifications = []
                    }
                }
                Button("Cancel", role: .cancel) {}
            } message: {
                Text("This will remove all notifications from this device.")
            }
            .task {
                let cached = await NotificationCache.shared.load()
                if !cached.isEmpty {
                    notifications = cached
                }
                await loadNotifications()
                if let did = authManager.did {
                    stream.connect(did: did)
                }
            }
            .onDisappear {
                stream.disconnect()
            }
            // Folded again once there's one notice, so the next pair
            // doesn't arrive already open.
            .onChange(of: notices.count) { _, count in
                if count < 2 { showAllNotices = false }
            }
            .onChange(of: stream.latestNotification) { _, notif in
                if let notif {
                    notifications.insert(notif, at: 0)
                    if notifications.count > 100 {
                        notifications = Array(notifications.prefix(100))
                    }
                    Task { await NotificationCache.shared.save(notifications) }
                }
            }
            .sheet(isPresented: Binding(
                get: { suggestionCollection != nil },
                set: { if !$0 { suggestionCollection = nil } }
            )) {
                if let collection = suggestionCollection {
                    AppSuggestionSheet(collection: collection)
                }
            }
        }
    }

    // MARK: See more

    /// Opens what the notification is about, in its app.
    private func open(_ notif: CourierNotification) {
        if let deepLink = notif.deepLink, let url = URL(string: deepLink) {
            UIApplication.shared.open(url)
        } else {
            let linkURI = notif.subjectUri ?? notif.uri
            DeepLinkHandler.open(atURI: linkURI)
        }
        if notif.type == .generic && notif.appName == nil {
            suggestionCollection = notif.collection
        }
    }

    /// Opens someone in a grouped row: their profile. A follow's own link
    /// is already the follower; Bluesky people open on Bluesky; elsewhere,
    /// what they did, in its app.
    private func openPerson(_ notif: CourierNotification) {
        if notif.type == .follow || notif.type == .subscription || !notif.collection.hasPrefix("app.bsky.") {
            open(notif)
            return
        }
        let who = notif.fromHandle.flatMap { $0.isEmpty ? nil : $0 } ?? notif.fromDid
        if let url = URL(string: "https://bsky.app/profile/\(who)") {
            UIApplication.shared.open(url)
        }
    }

    /// Expands or collapses a row, fetching its details the first time.
    /// A failed fetch isn't kept, so the next expand tries again.
    private func toggleMore(_ notif: CourierNotification) async {
        if expandedRows.contains(notif.id) {
            withAnimation(.easeInOut(duration: 0.2)) { _ = expandedRows.remove(notif.id) }
            return
        }
        withAnimation(.easeInOut(duration: 0.2)) { _ = expandedRows.insert(notif.id) }
        guard rowDetails[notif.uri] == nil || refetchDetails.contains(notif.uri),
              !loadingMore.contains(notif.uri) else { return }
        loadingMore.insert(notif.uri)
        defer { loadingMore.remove(notif.uri) }
        do {
            let details = try await APIClient.shared.notificationDetails(uri: notif.uri)
            let missing = details.theirs?.missing == true || details.subject?.missing == true
            withAnimation(.easeInOut(duration: 0.2)) { rowDetails[notif.uri] = details }
            if missing { refetchDetails.insert(notif.uri) } else { refetchDetails.remove(notif.uri) }
        } catch APIError.httpError(404) {
            // An older server, or a notification it no longer keeps: show
            // the row's own text in full.
            rowDetails[notif.uri] = NotificationDetails()
            refetchDetails.remove(notif.uri)
        } catch {
            print("details error: \(error)")
            if rowDetails[notif.uri] == nil { rowDetails[notif.uri] = NotificationDetails() }
            refetchDetails.insert(notif.uri)
        }
    }

    // MARK: Notices

    /// What may need the user's attention above the inbox, most important
    /// first: an outage, then missed activity, then rows missing details.
    private var notices: [InboxNotice] {
        var out: [InboxNotice] = []
        if let banner = statusMonitor.bannerText { out.append(.outage(banner)) }
        if let window = catchupWindow { out.append(.missed(window)) }
        let missing = incompleteToLoad.count
        if missing >= 2 { out.append(.incomplete(missing)) }
        return out
    }

    /// Rows still missing details that a retry might fill in.
    private var incompleteToLoad: [CourierNotification] {
        notifications.filter { $0.isIncomplete && !detailsUnavailable.contains($0.uri) }
    }

    /// One notice at a time: the most important shows, the rest fold into
    /// "+N more" rather than stacking down the screen.
    @ViewBuilder
    private var noticeArea: some View {
        let all = notices
        if let first = all.first {
            VStack(spacing: 0) {
                noticeView(first)
                if all.count > 1 {
                    if showAllNotices {
                        ForEach(all.dropFirst()) { notice in
                            Divider()
                            noticeView(notice)
                        }
                    }
                    Button {
                        withAnimation(.easeInOut(duration: 0.2)) { showAllNotices.toggle() }
                    } label: {
                        HStack(spacing: 4) {
                            Text(showAllNotices ? "Show fewer" : "+\(all.count - 1) more")
                            Image(systemName: showAllNotices ? "chevron.up" : "chevron.down")
                        }
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(Color("SecondaryText"))
                        .frame(maxWidth: .infinity, alignment: .leading)
                        .padding(.horizontal, 14)
                        .padding(.vertical, 6)
                    }
                    .buttonStyle(.plain)
                }
                Divider()
            }
        }
    }

    @ViewBuilder
    private func noticeView(_ notice: InboxNotice) -> some View {
        switch notice {
        case .outage(let text):
            OutageBanner(text: text) { showStatus = true }
        case .missed(let window):
            MissedActivityBanner(
                window: window,
                checking: checkingCatchup,
                note: catchupNote,
                onCheck: { Task { await runCatchup() } },
                onDismiss: {
                    if let did = authManager.did { CatchupDismissals.dismiss(window.id, did: did) }
                    catchupWindow = nil
                    catchupNote = nil
                }
            )
        case .incomplete(let count):
            MissingDetailsBanner(count: count, loading: loadingAllDetails) {
                Task { await loadAllDetails() }
            }
        }
    }

    /// Fills in every row missing details, one at a time.
    private func loadAllDetails() async {
        guard !loadingAllDetails else { return }
        loadingAllDetails = true
        defer { loadingAllDetails = false }
        // One request for all of them, so it doesn't use up the rate limit.
        let uris = incompleteToLoad.prefix(30).map(\.uri)
        guard !uris.isEmpty else { return }
        loadingDetails.formUnion(uris)
        defer { loadingDetails.subtract(uris) }
        do {
            let batch = try await APIClient.shared.hydrateNotifications(uris: uris)
            let byURI = Dictionary(batch.notifications.map { ($0.uri, $0) }, uniquingKeysWith: { a, _ in a })
            let untried = Set(batch.notReached ?? [])
            for uri in uris {
                if untried.contains(uri) {
                    // Out of time before it was tried: still offered.
                } else if let n = byURI[uri] {
                    if let i = notifications.firstIndex(where: { $0.uri == uri }) { notifications[i] = n }
                    if n.isIncomplete { detailsUnavailable.insert(uri) } else { detailsUnavailable.remove(uri) }
                } else if let i = notifications.firstIndex(where: { $0.uri == uri }) {
                    // The server no longer has it: stop offering.
                    notifications[i].incomplete = nil
                    detailsUnavailable.remove(uri)
                }
                detailsBusy.remove(uri)
            }
            await NotificationCache.shared.save(notifications)
        } catch APIError.httpError(429) {
            detailsBusy.formUnion(uris)
        } catch {
            print("loadAllDetails error: \(error)")
            detailsUnavailable.formUnion(uris)
        }
    }

    /// Asks the server to fill in what a down service left out, and shows
    /// the result.
    private func loadDetails(_ notif: CourierNotification) async {
        guard !loadingDetails.contains(notif.uri) else { return }
        loadingDetails.insert(notif.uri)
        defer { loadingDetails.remove(notif.uri) }
        do {
            let filled = try await APIClient.shared.hydrateNotification(uri: notif.uri)
            if let i = notifications.firstIndex(where: { $0.uri == notif.uri }) {
                notifications[i] = filled
                await NotificationCache.shared.save(notifications)
            }
            detailsBusy.remove(notif.uri)
            // The service is still down: say so, or the tap looks ignored.
            if filled.isIncomplete {
                detailsUnavailable.insert(notif.uri)
            } else {
                detailsUnavailable.remove(notif.uri)
            }
        } catch APIError.httpError(404) {
            // The server no longer has it (it keeps 50; this cache keeps
            // 100): nothing can fill it in, so stop offering.
            if let i = notifications.firstIndex(where: { $0.uri == notif.uri }) {
                notifications[i].incomplete = nil
                await NotificationCache.shared.save(notifications)
            }
            detailsUnavailable.remove(notif.uri)
        } catch APIError.httpError(429) {
            // Courier's own limit, not the service: worth a retry soon.
            detailsBusy.insert(notif.uri)
        } catch {
            print("loadDetails error: \(error)")
            detailsUnavailable.insert(notif.uri)
        }
    }

    /// Shows a banner for a recent stretch Courier wasn't listening.
    private func loadCatchup() async {
        guard let did = authManager.did,
              let res = try? await APIClient.shared.getCatchup() else { return }
        let window = CatchupDismissals.toShow(res.windows, did: did)
        // A note belongs to the window it was about, as it was then.
        if window != catchupWindow { catchupNote = nil }
        catchupWindow = window
    }

    /// "Check for missed activity": runs catch-up now and shows the result.
    private func runCatchup() async {
        guard let did = authManager.did, let shown = catchupWindow else { return }
        checkingCatchup = true
        defer { checkingCatchup = false }
        do {
            var res = try await APIClient.shared.runCatchup()
            // The server checks in the background: wait for it, up to about
            // as long as it allows itself. (Older servers answer when done.)
            let giveUp = Date().addingTimeInterval(150)
            while res.checking == true && Date() < giveUp {
                try await Task.sleep(for: .seconds(3))
                res = try await APIClient.shared.getCatchup()
            }
            let window = res.windows.first { $0.id == shown.id } ?? shown
            catchupWindow = window
            if !window.done {
                catchupNote = "Couldn't check right now. Try again later."
            } else if window.found == 0 {
                catchupNote = "Nothing was missed."
                CatchupDismissals.dismiss(window.id, did: did)
            } else {
                catchupNote = nil
                await loadNotifications()
            }
        } catch {
            catchupNote = "Couldn't check right now. Try again later."
        }
    }

    /// Follow or Silence for a row in a Bluesky conversation.
    @ViewBuilder private func threadAction(_ notif: CourierNotification) -> some View {
        if let followed = threadFollows.isFollowed(notif) {
            Button {
                Task { threadMessage = await threadFollows.toggle(notif) }
            } label: {
                Label(followed ? "Silence thread" : "Follow thread",
                      systemImage: followed ? "bell.slash" : "bubble.left.and.bubble.right")
            }
            .tint(followed ? .gray : .accentColor)
        }
    }

    private func loadNotifications() async {
        guard let did = authManager.did else { return }
        Task { await loadCatchup() }
        Task { await threadFollows.load() }
        isLoading = true
        do {
            let fetched = try await APIClient.shared.getNotifications(did: did)
            let merged = await NotificationCache.shared.merge(existing: notifications, incoming: fetched)
            notifications = merged
            await NotificationCache.shared.save(merged)
        } catch {
            print("loadNotifications error: \(error)")
        }
        isLoading = false
    }
}

// MARK: - Filter Chip

struct FilterChip: View {
    let label: String
    let isSelected: Bool
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Text(label)
                .font(.subheadline)
                .fontWeight(isSelected ? .semibold : .regular)
                .padding(.horizontal, 14)
                .padding(.vertical, 6)
                .background(isSelected ? Color.accentColor : Color("SecondaryText").opacity(0.15))
                .foregroundStyle(isSelected ? .white : Color("SecondaryText"))
                .clipShape(Capsule())
        }
    }
}

// MARK: - Notification Row

struct NotificationRow: View {
    let notification: CourierNotification
    var loadingDetails = false
    var detailsUnavailable = false
    var detailsBusy = false
    var onLoadDetails: () -> Void = {}
    var expanded = false
    var details: NotificationDetails? = nil
    var loadingMore = false
    var onToggleMore: () -> Void = {}
    var onOpenMedia: () -> Void = {}
    /// nil: not a Bluesky conversation. Otherwise whether its thread is followed.
    var threadFollowed: Bool? = nil
    var threadBusy = false
    var onToggleThread: () -> Void = {}

    /// Follows have nothing more to show.
    private var canExpand: Bool { notification.type != .follow }
    /// The details have come for an open row.
    private var showingDetails: Bool { expanded && details != nil }

    /// The side the preview line stands for: their words, or else what
    /// they reacted to (yours); the context line stands for yours under theirs.
    private var primary: DetailSide? { details?.theirs ?? details?.subject }
    private var secondary: DetailSide? { details?.theirs != nil ? details?.subject : nil }
    private var bothHaveMedia: Bool {
        !(primary?.items.isEmpty ?? true) && !(secondary?.items.isEmpty ?? true)
    }

    /// The preview line: in full from the details once they've come.
    private var previewText: String? {
        if showingDetails, let text = primary?.text, !text.isEmpty { return text }
        if let text = notification.subjectText, !text.isEmpty { return text }
        return nil
    }

    private var contextLine: String? {
        if showingDetails, let text = secondary?.text, !text.isEmpty { return text }
        if let text = notification.contextText, !text.isEmpty { return text }
        return nil
    }

    private var thumbURL: URL? { notification.image.flatMap(URL.init(string:)) }
    /// Room kept beside the lines for the thumbnail, open or not.
    private var thumbInset: CGFloat { thumbURL == nil ? 0 : 56 }

    var body: some View {
        HStack(alignment: .top, spacing: 12) {
            AppIcon(notification: notification)

            VStack(alignment: .leading, spacing: 3) {
                (
                    Text(Image(systemName: notification.type.iconName)).foregroundColor(notification.type.color).font(.caption) +
                    Text(" ") +
                    Text(notification.displayName).bold() +
                    Text(" " + notification.actionText).foregroundColor(.secondary)
                )
                    .font(.subheadline)
                    .lineLimit(2)
                    .padding(.trailing, thumbInset)

                // The row's own lines stay put when it opens: they only run
                // past one line, and what's new appears under each.
                if let text = previewText {
                    Text(text)
                        .font(.caption)
                        .foregroundStyle(Color("SecondaryText"))
                        .lineLimit(expanded ? nil : 1)
                        .fixedSize(horizontal: false, vertical: expanded)
                        .padding(.trailing, thumbInset)
                }
                if showingDetails, let primary {
                    SideMedia(side: primary, label: bothHaveMedia ? "Theirs" : nil,
                              picture: notification.image, onOpen: onOpenMedia)
                        .padding(.top, 4)
                        .transition(.opacity)
                }

                // What their words answered, marked as such (as in the push).
                if let context = contextLine {
                    Text("↳ " + context)
                        .font(.caption2)
                        .foregroundStyle(Color("SecondaryText").opacity(0.8))
                        .lineLimit(expanded ? nil : 1)
                        .fixedSize(horizontal: false, vertical: expanded)
                        .padding(.trailing, thumbInset)
                }

                if showingDetails, let details {
                    if let secondary {
                        SideMedia(side: secondary, label: bothHaveMedia ? "Yours" : nil,
                                  picture: notification.image, onOpen: onOpenMedia)
                            .padding(.top, 4)
                            .transition(.opacity)
                    }
                    if let profile = details.profile {
                        ProfileDetails(profile: profile)
                            .padding(.top, 4)
                            .transition(.opacity)
                    }
                    if details.theirs?.missing == true || details.subject?.missing == true {
                        Text("Some of this couldn't load. Try again later.")
                            .font(.caption2)
                            .foregroundStyle(Color("SecondaryText"))
                    }

                    if let followed = threadFollowed {
                        Button(action: onToggleThread) {
                            HStack(spacing: 4) {
                                if threadBusy {
                                    ProgressView().controlSize(.mini)
                                } else {
                                    Image(systemName: followed ? "bell.slash" : "bubble.left.and.bubble.right")
                                }
                                Text(followed ? "Silence thread" : "Follow thread")
                            }
                        }
                        .font(.caption.weight(.semibold))
                        .buttonStyle(.borderless) // its own tap, not the row's
                        .disabled(threadBusy)
                    }
                }

                // A service was down when this arrived: offer to fetch
                // what's missing (the server also retries on its own).
                if notification.missed == true {
                    Label("While Courier wasn't listening", systemImage: "clock.arrow.circlepath")
                        .font(.caption2)
                        .foregroundStyle(Color("SecondaryText"))
                }

                if notification.isIncomplete {
                    Button(action: onLoadDetails) {
                        if loadingDetails {
                            HStack(spacing: 4) {
                                ProgressView().controlSize(.mini)
                                Text("Loading details…")
                            }
                        } else {
                            Text("Load details")
                        }
                    }
                    .font(.caption.weight(.semibold))
                    .buttonStyle(.borderless) // its own tap, not the row's
                    .disabled(loadingDetails)

                    if detailsBusy && !loadingDetails {
                        Text("Too many requests. Try again in a minute.")
                            .font(.caption2)
                            .foregroundStyle(Color("SecondaryText"))
                    } else if detailsUnavailable && !loadingDetails {
                        Text("Still unavailable. Try again later.")
                            .font(.caption2)
                            .foregroundStyle(Color("SecondaryText"))
                    }
                }

                // Its own wide, tall target: expanding never opens the post.
                if canExpand {
                    Button(action: onToggleMore) {
                        HStack(spacing: 4) {
                            Text(expanded ? "show less" : "see more")
                            Image(systemName: expanded ? "chevron.up" : "chevron.down")
                                .font(.caption2.weight(.semibold))
                            if loadingMore {
                                ProgressView().controlSize(.mini).padding(.leading, 4)
                            }
                        }
                        .font(.caption.weight(.semibold))
                        .foregroundStyle(Color.accentColor)
                        .frame(maxWidth: .infinity, minHeight: 44, alignment: .leading)
                        .contentShape(Rectangle())
                    }
                    .buttonStyle(.borderless)
                    // A 44pt target that takes ~26pt of the row: tight rows,
                    // easy to hit.
                    .padding(.vertical, -9)
                    .accessibilityLabel(expanded ? "Show less" : "See more")
                }
            }

            .frame(maxWidth: .infinity, alignment: .leading)
        }
        // A picture standing for it (a status's bufo), over the space the
        // lines beside it leave in both states, so opening the row (which
        // fades it, for the sticker below) rewraps nothing.
        .overlay(alignment: .topTrailing) {
            if let url = thumbURL {
                AnimatedImage(url: url, size: 48)
                    .frame(width: 48, height: 48)
                    .clipShape(RoundedRectangle(cornerRadius: 8))
                    .opacity(showingDetails ? 0 : 1)
                    .accessibilityHidden(true)
                    // Taps go to the row and its buttons beneath, shown or not.
                    .allowsHitTesting(false)
            }
        }
        // At least as tall as the thumbnail, as when it was its own column.
        .frame(minHeight: thumbURL == nil ? 0 : 48, alignment: .top)
        .padding(.vertical, 2)
    }
}

// MARK: - Shared row parts

/// The app a notification came from: its icon, or a colored letter.
struct AppIcon: View {
    let notification: CourierNotification

    var body: some View {
        if let favicon = notification.appFavicon,
           !favicon.isEmpty,
           let url = URL(string: favicon) {
            AsyncImage(url: url) { image in
                image.resizable().scaledToFit()
            } placeholder: {
                Image(systemName: "app.fill")
                    .resizable()
                    .foregroundStyle(.secondary)
            }
            .frame(width: 40, height: 40)
            .clipShape(RoundedRectangle(cornerRadius: 8))
        } else {
            ZStack {
                RoundedRectangle(cornerRadius: 8)
                    .fill(monogramColor)
                Text(appInitial)
                    .font(.headline.bold())
                    .foregroundStyle(.white)
            }
            .frame(width: 40, height: 40)
        }
    }

    private var appInitial: String {
        String((notification.appName ?? notification.collectionShortName).prefix(1)).uppercased()
    }

    private var monogramColor: Color {
        let colors: [Color] = [.purple, .green, .blue, .orange, .pink, .teal, .indigo, .mint, .cyan, .brown]
        let name = notification.appName ?? notification.collection
        let hash = name.unicodeScalars.reduce(0) { $0 &+ Int($1.value) }
        return colors[abs(hash) % colors.count]
    }
}

extension NotificationType {
    var color: Color {
        switch self {
        case .like: return .pink
        case .favorite: return .yellow
        case .reply: return .blue
        case .comment: return .blue
        case .repost: return .green
        case .follow: return .purple
        case .mention: return .orange
        case .quote: return .indigo
        case .star: return .yellow
        case .issue: return .green
        case .pullRequest: return .purple
        case .rsvp: return .teal
        case .subscription: return .mint
        case .reaction: return .orange
        case .play: return .cyan
        case .recommend: return .green
        case .vote: return .indigo
        case .invite: return .pink
        case .blogPost: return .blue
        case .thread: return .teal
        case .status: return .orange
        case .live: return .red
        case .generic: return .gray
        case .unknown: return .gray
        }
    }
}

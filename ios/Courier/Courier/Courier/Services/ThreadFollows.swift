import Foundation

/// The threads this account follows, shared by the inbox and Preferences.
@MainActor
final class ThreadFollows: ObservableObject {
    static let shared = ThreadFollows()

    @Published private(set) var follows: [ThreadFollow] = []
    @Published private(set) var max = 50
    /// Threads being followed or silenced, by thread key (see `key(for:)`).
    @Published private(set) var busy: Set<String> = []
    private(set) var loaded = false
    /// Bumped on account switch: a request from the old account that ends
    /// afterwards must not write its follows here.
    private var generation = 0

    /// Fetches the list. Returns whether it loaded.
    @discardableResult
    func load() async -> Bool {
        let gen = generation
        guard let list = try? await APIClient.shared.listThreads(), gen == generation else { return false }
        follows = list.threads
        max = list.max
        loaded = true
        return true
    }

    /// A thread silenced elsewhere (a notification's Mute thread).
    func silenced(root: String) {
        follows.removeAll { $0.root == root }
    }

    /// Switching or signing out of an account.
    func clear() {
        generation += 1
        follows = []
        busy = []
        loaded = false
    }

    /// The post a row follows from: for a reply to you, your post (the
    /// conversation under it); for a mention, quote or reply in a thread
    /// you follow, their post. Only Bluesky posts; nil where following
    /// makes no sense.
    static func anchor(for n: CourierNotification) -> String? {
        guard n.collection == "app.bsky.feed.post" else { return nil }
        switch n.type {
        case .reply: return n.subjectUri
        case .mention, .quote, .thread: return n.uri
        default: return nil
        }
    }

    /// The followed thread a row belongs to, when that's known.
    private func follow(for n: CourierNotification) -> ThreadFollow? {
        if let root = n.threadRoot { return follows.first { $0.root == root } }
        guard let anchor = Self.anchor(for: n) else { return nil }
        return follows.first { $0.root == anchor || $0.anchors.contains(anchor) }
    }

    /// One key per thread where it's known, so two rows in one thread
    /// can't change it at the same time.
    private func key(for n: CourierNotification) -> String? {
        n.threadRoot ?? follow(for: n)?.root ?? Self.anchor(for: n)
    }

    func isBusy(_ n: CourierNotification) -> Bool {
        key(for: n).map(busy.contains) ?? false
    }

    /// nil: the row can't be followed. Otherwise whether it is.
    func isFollowed(_ n: CourierNotification) -> Bool? {
        guard Self.anchor(for: n) != nil else { return nil }
        // Before the list loads, a thread row is followed: it came from one.
        if !loaded { return n.type == .thread }
        return follow(for: n) != nil
    }

    /// Follows or silences the row's thread. Returns a message to show
    /// when it didn't work.
    func toggle(_ n: CourierNotification) async -> String? {
        guard let anchor = Self.anchor(for: n), let startKey = key(for: n), !busy.contains(startKey) else { return nil }
        let gen = generation
        busy.insert(startKey)
        defer { if gen == generation { busy.remove(startKey) } }
        // Acting on a guess would follow twice or silence nothing: get the
        // list first.
        if !loaded {
            guard await load() else { return "Couldn't reach Courier. Try again." }
        }
        guard gen == generation, let followed = isFollowed(n) else { return nil }
        do {
            if followed {
                // Any post in the thread does; the root when it's known.
                let target = n.threadRoot ?? follow(for: n)?.root ?? anchor
                let root = try await APIClient.shared.silenceThread(uri: target)
                guard gen == generation else { return nil }
                follows.removeAll { $0.root == root }
            } else {
                let f = try await APIClient.shared.followThread(uri: anchor)
                guard gen == generation else { return nil }
                follows.removeAll { $0.root == f.root }
                follows.insert(f, at: 0)
            }
            return nil
        } catch APIError.httpError(409) {
            return followed ? "Couldn't change that. Try again."
                : "You follow \(max) threads, the most allowed. Silence one in Preferences first."
        } catch APIError.httpError(404) {
            return "That post is gone."
        } catch {
            return "Couldn't change that. Try again."
        }
    }

    /// Silences a thread from the Preferences list. Returns a message to
    /// show when it didn't work.
    func silence(root: String) async -> String? {
        guard !busy.contains(root) else { return nil }
        let gen = generation
        busy.insert(root)
        defer { if gen == generation { busy.remove(root) } }
        do {
            _ = try await APIClient.shared.silenceThread(uri: root)
            guard gen == generation else { return nil }
            follows.removeAll { $0.root == root }
            return nil
        } catch {
            return "Couldn't silence that thread. Try again."
        }
    }
}

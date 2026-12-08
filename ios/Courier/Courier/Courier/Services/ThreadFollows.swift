import Foundation

/// The threads this account follows, shared by the inbox and Preferences.
@MainActor
final class ThreadFollows: ObservableObject {
    static let shared = ThreadFollows()

    @Published private(set) var follows: [ThreadFollow] = []
    @Published private(set) var max = 50
    /// Rows being followed or silenced, by notification id.
    @Published private(set) var busy: Set<String> = []

    func load() async {
        guard let list = try? await APIClient.shared.listThreads() else { return }
        follows = list.threads
        max = list.max
        loaded = true
    }

    /// Switching or signing out of an account.
    func clear() {
        follows = []
        loaded = false
    }

    private(set) var loaded = false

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
        guard let anchor = Self.anchor(for: n), let followed = isFollowed(n), !busy.contains(n.id) else { return nil }
        busy.insert(n.id)
        defer { busy.remove(n.id) }
        do {
            if followed {
                // Any post in the thread does; the root when it's known.
                let target = n.threadRoot ?? follow(for: n)?.root ?? anchor
                let root = try await APIClient.shared.silenceThread(uri: target)
                follows.removeAll { $0.root == root }
            } else {
                let f = try await APIClient.shared.followThread(uri: anchor)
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

    /// Silences a thread from the Preferences list.
    func silence(root: String) async {
        if (try? await APIClient.shared.silenceThread(uri: root)) != nil {
            follows.removeAll { $0.root == root }
        }
    }
}

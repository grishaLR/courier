import Foundation

/// One row of the inbox: a notification on its own, or several that say the
/// same kind of thing ("Alice and 2 others liked your post · 1 repost").
///
/// The rule matches the server's push batching (cmd/server batchKey): likes,
/// favorites, reposts, stars and reactions on one post go together, and
/// follows (or subscriptions) per app. A group ends where 30 minutes pass
/// between one of its notifications and the next, as a batch resets.
struct InboxEntry: Identifiable, Equatable {
    /// Newest first; never empty.
    let members: [CourierNotification]

    var newest: CourierNotification { members[0] }
    var isGroup: Bool { members.count > 1 }

    /// Stable while the group grows: its oldest notification's id.
    var id: String { isGroup ? "group|" + members[members.count - 1].id : newest.id }

    /// The kind the row speaks of: the newest notification's.
    var mainType: NotificationType { newest.type }

    /// Everyone who did the main kind, newest first, each once.
    var people: [CourierNotification] {
        var seen = Set<String>()
        return members.filter { $0.type == mainType && seen.insert($0.fromDid).inserted }
    }

    /// "Alice", "Alice and 1 other", "Alice and 2 others".
    var who: String {
        let others = people.count - 1
        switch others {
        case ..<1: return newest.displayName
        case 1: return "\(newest.displayName) and 1 other"
        default: return "\(newest.displayName) and \(others) others"
        }
    }

    /// "liked your post", then the other kinds' counts: "· 1 repost".
    var action: String {
        var parts = [newest.actionText]
        for type in InboxGrouping.countedTypes where type != mainType {
            let n = members.filter { $0.type == type }.count
            guard n > 0, let noun = InboxGrouping.nouns[type] else { continue }
            parts.append(n == 1 ? "1 \(noun.one)" : "\(n) \(noun.many)")
        }
        return parts.joined(separator: " · ")
    }

    /// The list "see all" opens: each person once per kind, newest first
    /// (a like undone and done again is one line).
    var lines: [CourierNotification] {
        var seen = Set<String>()
        return members.filter { seen.insert($0.fromDid + "|" + $0.type.rawValue).inserted }
    }

    /// Avatars to stack on the row: one per person, newest first.
    var avatars: [URL] {
        var seen = Set<String>()
        return members.compactMap { m -> URL? in
            guard seen.insert(m.fromDid).inserted,
                  let s = m.fromAvatar, !s.isEmpty else { return nil }
            return URL(string: s)
        }
    }
}

enum InboxGrouping {
    /// How long a group waits for its next notification before it ends.
    static let gap: TimeInterval = 30 * 60

    /// Kinds counted beside the main one, in this order.
    static let countedTypes: [NotificationType] = [.like, .favorite, .repost, .star, .reaction]

    static let nouns: [NotificationType: (one: String, many: String)] = [
        .like: ("like", "likes"),
        .favorite: ("favorite", "favorites"),
        .repost: ("repost", "reposts"),
        .star: ("star", "stars"),
        .reaction: ("reaction", "reactions"),
    ]

    /// What a notification groups under; nil when it stands alone. One
    /// missing details stays alone, to keep its "Load details".
    static func key(_ n: CourierNotification) -> String? {
        guard !n.isIncomplete else { return nil }
        switch n.type {
        case .like, .favorite, .repost, .star, .reaction:
            guard let subject = n.subjectUri, !subject.isEmpty, n.threadRoot == nil else { return nil }
            return "subject|" + subject
        case .follow, .subscription:
            return "\(n.type.rawValue)|\(n.collection)"
        default:
            return nil
        }
    }

    /// Groups a newest-first list. A group sits where its newest
    /// notification was.
    static func group(_ notifications: [CourierNotification]) -> [InboxEntry] {
        var rows: [[CourierNotification]] = []
        var open: [String: Int] = [:] // key → index in rows
        for n in notifications {
            guard let key = key(n) else {
                rows.append([n])
                continue
            }
            if let i = open[key], let last = rows[i].last,
               let a = date(last.createdAt), let b = date(n.createdAt), a.timeIntervalSince(b) <= gap {
                rows[i].append(n)
            } else {
                open[key] = rows.count
                rows.append([n])
            }
        }
        return rows.map(InboxEntry.init(members:))
    }

    private static let withFraction: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
    private static let plain = ISO8601DateFormatter()

    static func date(_ s: String) -> Date? {
        withFraction.date(from: s) ?? plain.date(from: s)
    }
}

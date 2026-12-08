import Foundation

/// A thread someone follows: replies under its anchors (the posts they
/// followed from) notify them. From GET /threads and POST /threads/follow.
struct ThreadFollow: Codable, Identifiable, Equatable {
    let root: String
    var anchors: [String]
    var how: String
    var title: String? = nil
    var followedAt: String
    var lastActivity: String

    var id: String { root }

    /// When the last reply in their branch came (or the follow).
    var lastActivityDate: Date? {
        ISO8601DateFormatter().date(from: lastActivity)
            ?? { let f = ISO8601DateFormatter(); f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]; return f.date(from: lastActivity) }()
    }
}

struct ThreadList: Codable {
    let threads: [ThreadFollow]
    let max: Int
}

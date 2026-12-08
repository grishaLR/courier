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
        Self.plain.date(from: lastActivity) ?? Self.fractional.date(from: lastActivity)
    }

    // Made once: Preferences reads every row's date on each render.
    private static let plain = ISO8601DateFormatter()
    private static let fractional: ISO8601DateFormatter = {
        let f = ISO8601DateFormatter()
        f.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        return f
    }()
}

struct ThreadList: Codable {
    let threads: [ThreadFollow]
    let max: Int
}

import Foundation

/// What "see more" shows for a notification: their record (the reply,
/// comment or quote) and the subject (what they reacted to), each with its
/// full text and media; for a follow, who followed. From POST
/// /notifications/details (the app) or /notifications/details/link (the
/// notification content extension, which shares this file).
struct NotificationDetails: Codable, Equatable {
    var theirs: DetailSide? = nil
    var subject: DetailSide? = nil
    var profile: ProfileCard? = nil

    var isEmpty: Bool { theirs == nil && subject == nil && profile == nil }

    /// Anything to show: a profile, or a side with words or media (a side
    /// that only failed to load has neither).
    var hasContent: Bool {
        profile != nil || [theirs, subject].contains { side in
            guard let side else { return false }
            return !(side.text ?? "").isEmpty || !side.items.isEmpty
        }
    }
}

/// Who followed (or subscribed).
struct ProfileCard: Codable, Equatable {
    let did: String
    var handle: String? = nil
    var displayName: String? = nil
    var avatar: String? = nil
    var description: String? = nil
    /// The account is labelled adult or graphic: its avatar stays hidden.
    var sensitive: Bool? = nil

    var name: String {
        if let displayName, !displayName.isEmpty { return displayName }
        if let handle, !handle.isEmpty { return handle }
        return did
    }
    var avatarURL: URL? { avatar.flatMap(URL.init(string:)) }
}

struct DetailSide: Codable, Equatable {
    let uri: String
    var text: String? = nil
    var media: [MediaItem]? = nil
    /// How many there are; `media` holds the first few.
    var mediaCount: Int? = nil
    /// A fetch failed on the server: worth trying again later.
    var missing: Bool? = nil
    /// Labelled adult or graphic (or not checked): its media stays hidden
    /// until tapped.
    var sensitive: Bool? = nil

    var items: [MediaItem] { media ?? [] }
    /// Shown beyond the tiles ("+N").
    var more: Int { max(0, (mediaCount ?? items.count) - items.count) }
}

struct MediaItem: Codable, Equatable, Identifiable {
    let kind: String // "image" or "video"
    var thumb: String? = nil
    var full: String? = nil
    var alt: String? = nil
    var aspectRatio: AspectRatio? = nil

    var id: String { (full ?? thumb ?? "") + kind + (alt ?? "") }
    var isVideo: Bool { kind == "video" }

    struct AspectRatio: Codable, Equatable {
        let width: Int
        let height: Int
        var value: CGFloat { height > 0 ? CGFloat(width) / CGFloat(height) : 1 }
    }
}

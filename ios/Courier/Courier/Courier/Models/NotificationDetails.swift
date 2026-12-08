import Foundation

/// What "see more" shows for a notification: their record (the reply,
/// comment or quote) and the subject (what they reacted to), each with its
/// full text and media. From POST /notifications/details.
struct NotificationDetails: Codable, Equatable {
    var theirs: DetailSide? = nil
    var subject: DetailSide? = nil

    var isEmpty: Bool { theirs == nil && subject == nil }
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

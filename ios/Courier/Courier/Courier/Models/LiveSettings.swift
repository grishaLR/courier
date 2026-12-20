import Foundation

/// Who you hear about when they go live on Stream.place.
struct LiveSettings: Codable {
    /// "off", "mutuals" or "follows".
    var level: String
    /// People added by hand: they notify you whatever the level.
    var people: [Person]
    /// People the level covers who asked for no notifications on their
    /// latest stream.
    var quietFollows: [String]

    struct Person: Codable, Identifiable {
        let did: String
        /// They asked for no notifications on their latest stream, so
        /// theirs send none.
        let pushOff: Bool

        var id: String { did }
    }
}

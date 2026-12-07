import Foundation

/// What the server's /status says: each connection and service Courier
/// relies on, and, when delivery is affected, one sentence to show.
struct ServiceStatus: Decodable, Equatable {
    struct Component: Decodable, Identifiable, Equatable {
        let id: String
        let name: String
        /// What it does for you, in plain words.
        let role: String
        /// "ok", "degraded" or "down".
        let state: String
        let detail: String?
        let since: Date?
    }

    let state: String
    /// Set only when notifications may be delayed.
    let banner: String?
    let since: Date?
    let components: [Component]
    let checkedAt: Date?

    var hasBanner: Bool { !(banner ?? "").isEmpty }

    /// Go writes RFC 3339 times with or without fractional seconds.
    static let decoder: JSONDecoder = {
        let d = JSONDecoder()
        let fractional = ISO8601DateFormatter()
        fractional.formatOptions = [.withInternetDateTime, .withFractionalSeconds]
        let plain = ISO8601DateFormatter()
        d.dateDecodingStrategy = .custom { decoder in
            let s = try decoder.singleValueContainer().decode(String.self)
            if let date = fractional.date(from: s) ?? plain.date(from: s) { return date }
            throw DecodingError.dataCorrupted(.init(codingPath: decoder.codingPath, debugDescription: "bad date \(s)"))
        }
        return d
    }()
}

/// The answer to a test push.
struct TestPushResult: Decodable {
    let sent: Bool
    let error: String?
    let status: ServiceStatus?
}
